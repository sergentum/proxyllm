# ProxyLLM

<a href="https://www.buymeacoffee.com/sergentum"><img src="https://img.buymeacoffee.com/button-api/?text=Buy%20me%20a%20coffee&emoji=&slug=sergentum&button_colour=FFDD00&font_colour=000000&font_family=Cookie&outline_colour=000000&coffee_colour=ffffff" alt="Buy me a coffee" height="40"></a>

A small self-hosted gateway that sits between your AI clients — Open WebUI,
opencode, n8n, code editors, anything that speaks the OpenAI API — and
everything they use: models, tools and a memory of you. Set each thing up once,
in one place, and every client gets it.

- **Unified model list** — all models of all your providers behind a single
  OpenAI-compatible endpoint: OpenRouter, OpenAI, Groq, and local servers such
  as Ollama, LM Studio, vLLM or llama.cpp. Switch models on and off so clients
  see only the ones you want.
- **MCP hub** — all your MCP tools (documents, accounting, home automation…)
  behind one endpoint, for all your clients. Add a server once; tick which API
  keys may use it.
- **Memory** — ProxyLLM learns lasting facts about you from your chats and
  quietly adds the relevant ones to later chats, found by meaning (vector
  search), so every client knows you without extra prompting. Clients can also
  search, save and edit facts themselves through built-in MCP tools.
- **Experts** — specialised memory banks, each serving the purpose you give it:
  general facts, psychology, finance, your car, anything you want. Each has its
  own prompts and its own facts, and each API key gets the experts you choose.
- **Private by design** — all your facts stay on your server, in a local SQLite
  file. A chat sends the model provider (OpenRouter, for example) only the few
  facts that matter for that message, never the whole memory, and memory calls
  to OpenRouter go only to zero-data-retention providers by default. Use local
  models (Ollama, LM Studio…) and nothing leaves your network at all.
- **One key per client** — clients never see your provider keys; their own keys
  are shown once and stored hashed, and costs are tracked per key and model.

One Go binary (~25 MB RAM idle), three SQLite files, an admin UI at `/ui`. No
external database, no JavaScript build.

![Without ProxyLLM every client connects to every provider with its own key](images/1a-problem-providers.svg)

![The same with MCP servers: every client adds every server with its own token](images/1b-problem-mcp.svg)

![With ProxyLLM: one endpoint in between, keys and tokens stored once](images/2-solution.svg)

![How memory reads and saves facts for one expert](images/3-memory.svg)

![Experts: separate memories with their own prompts and boundaries](images/4-experts.svg)

## Quick start

```bash
git clone https://github.com/sergentum/proxyllm.git && cd proxyllm
docker compose up -d
```

This pulls the image `ghcr.io/sergentum/proxyllm:latest` (amd64 and arm64, built by GitHub
Actions from `main`). `.env` sets the image tag and where the port is published (`127.0.0.1:4000` by
default). Data lives in the volume `proxyllm_proxyllm-data`; a host folder (`./data:/data`)
works too.

Open <http://localhost:4000/> and log in with `admin` / `admin`; you set your own
password right away. Then the Overview page walks you through:

1. **Providers** — *Add provider*: OpenRouter (paste the key) and/or an
   OpenAI-compatible server (URL, key if it needs one). Models are fetched
   immediately. Each row is one endpoint with one key; the same service can be
   added again with another key (e.g. one only for memory calls).
2. **Models** — everything starts enabled. Every column sorts and filters;
   "Disable shown" / "Enable shown" act on what the filters show.
3. **Access** — create an API key for each client and copy it (shown once); UI users are on the same page.
4. **MCP servers** *(optional)* — add your servers, then tick per API key which
   ones it may use. In a server's dialog, *Fetch tools* lets you switch single
   tools off (each costs prompt tokens in every message).
5. **Memory** *(optional)* — see below.

## Connecting clients

| | |
|---|---|
| Base URL | `http://<host>:4000/v1` |
| API key | from the Access page |
| Model names | as shown on the Models page |

Open WebUI: *Admin settings → Connections → OpenAI API → add connection* with
this URL and key. MCP tools: *Admin settings → External tools*, type
"MCP (Streamable HTTP)", URL `http://<host>:4000/mcp` (or `/mcp/<server>` for a
single server), same key.

## Providers and model names

A client calls a model by its name on the Models page: the provider's **model
prefix** plus the provider's own model id.

| Provider | Default prefix | Example name |
|---|---|---|
| OpenRouter | none | `deepseek/deepseek-v4.1-flash` |
| OpenAI-compatible | the provider's name | `ollama/llama3.2:3b` |

The prefix can be changed in the provider's settings. If two providers would
expose the same name, the second model is skipped and the refresh message tells
you to set a prefix.

Ollama on the Docker host is reachable from the container as
`http://host.docker.internal:11434/v1` (the example compose file maps
`host.docker.internal` to the host).

A disabled model is missing from `/v1/models` and requests to it get **403**;
unknown names get **404**. Models a provider stops listing are marked
unavailable. Models that appear later start disabled unless the provider is set
to "new models start enabled".

## Memory (optional)

Without memory ProxyLLM is just a proxy and MCP gateway. With memory on:

1. A chat message (sent with an API key that has memory experts) is filtered
   (too short, too long, mostly code, "ok/thanks" are skipped) and queued for
   each of the key's experts.
2. Messages of one chat are extracted in batches (4 messages or 3 minutes of
   silence; messages without a chat id and "remember …" requests at once): the
   **extraction model**, with each expert's own prompt, turns them into the
   facts that matter for that expert (often none), each fact is compared with the 5
   closest stored ones, and the model decides to add, update or delete — so
   "my cat is 8 now" updates "the cat is 7" instead of adding a second fact.
3. Every later chat of the key gets, in the system prompt, a section per
   expert, headed by the expert's name and description: the expert's chat
   prompt, its **core** facts ("remember …" or marked by hand), optionally its
   newest facts, and its facts closest to the message — each with its date and
   short id (the first 8 characters of the fact id), so the model knows which
   expert a fact comes from and can name it to the memory tools.

**What leaves your server.** Facts are stored only in `memory.db`. A chat carries
just the expert's core facts (up to 20 by default), its newest ones if you turn
that on, and the few facts closest to the message (5 by default). The memory
engine's own calls send the messages it learns from and their closest stored
facts to the extraction and embedding models. For OpenRouter models those calls
go only to zero-data-retention providers unless you switch that off; with local
models for chat, extraction and embeddings, nothing leaves your network.

**No limit on the number of facts** other than your hardware. However many facts
an expert holds, a chat still gets only the handful above, so prompts don't grow.
The search compares the message with every fact's vector, kept in RAM: about 6 KB
per fact with a 1536-dimension embedding model such as `text-embedding-3-small`,
about 16 KB with a 4096-dimension one. The 128 MB `mem_limit` in `compose.yaml`
fits roughly 10,000 facts of the smaller kind; raise it for a larger memory.

**Out of the box** a new install has three experts — `general` (lasting facts),
`psychology` (moods, stress, sleep, what helps) and `finance` (income, spending,
debts, goals) — with full prompts, and the default models
`qwen/qwen3-235b-a22b-2507` (extraction) and `openai/text-embedding-3-small`
(embeddings). Add an OpenRouter provider with your key and memory switches itself
on with them (once both answer); new API keys get `general`, the other experts are
ticked per key on the Access page. Everything can be changed.

Setup by hand: *Memory → Settings* — choose an extraction model (any chat model that can
answer in JSON) and an embedding model, from any provider; switch memory on; then
tick experts for API keys on the Access page (an expert marked "Tick for new API
keys" is ticked for keys created afterwards). Memory can be fully local (e.g.
Ollama for both models). For OpenRouter models, memory calls go only to
zero-data-retention providers by default. Memory calls use the key of the
model's provider, or of another provider entry with the same base URL (e.g. a
second OpenRouter entry with its own key, to see memory costs apart). Turning
memory on calls both models once; it stays off if either fails.

**Experts** are helpers with their own memory: one keeps general facts, another
follows your mental health, another your car. Each has its own prompts (fully
editable; the input/answer format the engine relies on is appended
automatically and shown read-only) and numbers. Its extraction prompt decides
what of a message matters for its role; when it reads, only its facts close to
the message (plus its core and newest ones, if set) are added. Every expert
ticked for a key learns from the key's chats and adds its facts to them; each
expert means one more extraction call per batch.

**Other experts for other chats in Open WebUI.** Experts follow the API key, so
model names do not change. Create a key per set of experts and an Open WebUI
connection per key (same URL), each with a **Prefix ID** (e.g. `health`); the
model picker then shows `health.deepseek/…` and Open WebUI removes the prefix
before sending. Other clients can choose the experts per request with the
`X-Memory-Expert` header (comma-separated names). For chat batching, Open WebUI must forward its chat id
(`ENABLE_FORWARD_USER_INFO_HEADERS=true`, header `X-OpenWebUI-Chat-Id`).

**MCP tools** `memory-list_facts`, `memory-search_facts`, `memory-save_fact`,
`memory-update_fact` (replace a fact's text as given), `memory-delete_fact`,
`memory-set_core` work on the key's experts and take the full or the short fact id (an optional
`expert` argument narrows them; `save_fact` needs it when the key has several);
tick "memory (built-in)" for the key.

**Admin MCP server.** Tick "admin (built-in)" for a key and a model in that
client can manage memory for you — "don't collect finance facts, only keep my
goals" — through `admin-memory_status`, `admin-list_models`, `admin-get_expert`,
`admin-create_expert`, `admin-update_expert`, `admin-update_memory_settings`,
`admin-memory_on` and `admin-memory_off`. It cannot delete experts or facts,
change the zero-data-retention policy, or touch API keys, providers and MCP
servers; models are chosen only among the providers already added. Every change
is listed under *Memory → Settings → Changes made by the model* with a Revert
button — keep an eye on it: text the model reads (a document, a web page) could
ask it to change an expert's prompt.

**Changing the embedding model** makes stored vectors unusable for search; the
memory settings show how many facts need it and a **Re-embed all** button
(or `proxyllm reembed`). Similarity scores depend on the model, so check
**min relevance** (Memory → Settings → Embeddings) afterwards: about 0.5 suits Qwen3-Embedding with a query
instruction, about 0.35 suits OpenAI `text-embedding-3-small`. The memory search
on the Facts page shows the scores.

If memory calls to OpenRouter keep failing (timeouts, 504), the model may have no
working zero-data-retention provider at the moment: pick another embedding model
or switch the privacy option off.

The process log never contains message or fact text (the call journal below can, when switched on).

## Logs and costs

Every model call is recorded in `logs.db`: the clients' chats and embeddings and the memory
engine's own calls (`recall`, `search`, `extract`, `update`, `fact-embed`, `reembed`, `import`,
`check`), each with the time, API key, chat id (Open WebUI's `X-OpenWebUI-Chat-Id`), experts,
model, tokens, cost and duration. Memory calls are charged to the key and chat of the messages
they work on; calls of ProxyLLM itself (re-embed, checks) show as `system`.

- **Costs** (always recorded): totals by API key, expert, model role (main = clients' calls,
  embedding, extraction) and model, then every call as a flat list. The cost is the provider's
  (`usage.cost` from OpenRouter) or, marked `≈`, tokens × the model's price. For streamed chats
  ProxyLLM adds `stream_options.include_usage` unless the client set it, so streams are priced
  too (the client gets the extra usage chunk the OpenAI API defines).
- **Logs** — the journal, **off by default**: switched on in the UI, it also keeps what was sent
  (after memory was added) and what came back, for a number of days (7 by default), at most 2 MB a
  side, inline images replaced by `[image, N KB]`, streams put back together, embedding vectors
  left out. Filters: chat, key, purpose, model, period, errors. **Anyone with access to the UI
  can read every conversation kept there**; *Delete all texts* removes them and keeps the costs.

## Configuration

Two environment variables; everything else is in the UI.

| Variable | Default | |
|---|---|---|
| `PROXYLLM_LISTEN` | `:4000` | listen address |
| `PROXYLLM_DATA_DIR` | `/data` | `proxyllm.db` (settings, keys, provider keys, MCP tokens), `memory.db` and `logs.db` (call costs and journal) |

Command line (inside the container: `docker compose exec -u app proxyllm /proxyllm …`; without
`-u app` the command runs as root):

| | |
|---|---|
| `proxyllm reset-admin [user]` | set a UI password back to `admin`, to be changed at the next login |
| `proxyllm import-memsvc --url URL --token TOKEN [--expert general]` | copy facts from memory-svc (the Python service of ProxyLLM 0.x) |
| `proxyllm reembed` | recompute every fact's vector with the current embedding model (same as Re-embed all) |
| `proxyllm health` | container healthcheck |
| `proxyllm version` | |

## Security

- Run it on a private network (VPN, localhost) or behind a reverse proxy with
  TLS. The UI uses a session cookie (`Secure` when served over TLS) and rejects
  cross-site form posts.
- Provider API keys and MCP tokens are stored **in plain text** in
  `proxyllm.db` (ProxyLLM must send them); client API keys and UI passwords are
  stored hashed (SHA-256, argon2id). Protect the data volume and its backups.
- Every UI user is an administrator.

## Endpoints

| Endpoint | Auth | |
|---|---|---|
| `POST /v1/chat/completions` | API key | streaming relayed chunk by chunk |
| `POST /v1/embeddings` | API key | |
| `GET /v1/models` | API key | enabled models of enabled providers, `owned_by` = provider |
| `/mcp`, `/mcp/<server>` | API key | tools as `<server>-<tool>` |
| `/ui` | UI login | admin pages |
| `GET /health` | — | liveness |

The `/v1` endpoints are also served without the prefix.

## Develop

```bash
go test -race ./...    # integration tests: fake providers, fake MCP server, real SQLite
PROXYLLM_DATA_DIR=./data go run ./cmd/proxyllm
```

`docker build .` builds the image with BuildKit; `docker buildx build --platform
linux/amd64,linux/arm64 .` builds it for both architectures. To run your own build, tag it and
point `image:` in `compose.yaml` at it.

GitHub Actions (`.github/workflows/ci.yml`) runs `go vet` and the tests on every push and pull
request; pushes to `main` and `v*` tags also build the image and push `:sha-<short sha>`,
`:latest` (main) and `:<version>` (tags) to `ghcr.io`.

## Not supported

The Anthropic `/v1/messages` format.

## License

MIT, see [LICENSE](LICENSE).
