# Changelog

## 1.3.1 — 2026-11-23

- **Memory no longer drops facts when the update answer is too long.** The update step lists
  only the changes (ADD / UPDATE / DELETE) instead of every related stored entry; with many
  similar entries the old full list overran the answer limit, and the batch was skipped. Memory
  calls may now answer up to 8000 tokens (was 2000); an answer cut at the limit is not asked again
  (it would be cut again), and when the update answer stays unusable the new facts are stored
  unmerged instead of being lost.
- **The chat model no longer saves facts on its own.** The `memory-save_fact` tool and the memory
  block say to use it only when the user asks to remember something: everything else is
  remembered automatically, and saving it as well stored the same fact twice.
- **Expert prompts.** `general` keeps events and decisions rather than feelings about them (that
  is `psychology`'s part); `psychology` treats the same state on the same day told again as
  already stored; every update prompt says to leave unchanged entries out. Experts whose prompts
  were never edited get the new texts on start; edited prompts are left alone.

## 1.3.0 — 2026-11-23

- **Tool filter per MCP server.** The server's dialog has *Fetch tools*: a table of the server's
  tools with a tick each, a rough size in tokens and the description, and a running total of what
  the ticked tools add to every message. Unticked tools are hidden from every key and cannot be
  called; tools the server adds later are on. The list shows how many tools a server has off.
- **Memory recall embeds a message once.** A chat with several experts made one query embedding
  per expert, one after another (about a second each before the model started); now one embedding
  serves every expert, logged as one `recall` call with all the searched experts. No embedding at
  all when no expert has a fact left to search (empty memory, or every fact already in the block as
  core or recent).

## 1.2.4 — 2026-11-23

- Pages no longer repeat their name as a heading (the navigation shows where you are); Access
  drops its intro and has the Open WebUI experts help at the bottom.
- Costs: long names in the summaries are cut with the full name on hover; tiny amounts keep two
  significant digits instead of showing $0.000000.

## 1.2.3 — 2026-11-23

- Memory → Settings: space between the save bar and *Changes made by the model*; with no changes
  the section shows one line instead of an empty table.

## 1.2.2 — 2026-11-23

- The tooltip of the memory on/off switch is shown whole (it clashed with the switch's own drawing).

## 1.2.1 — 2026-11-23

- The *Copy* button of a new API key works over plain HTTP (e.g. a VPN address), where browsers
  offer no clipboard API.

## 1.2.0 — 2026-11-23

- **Logs and Costs pages.** Every model call — clients' chats and embeddings and every memory call
  (recall, extraction, update, fact embeddings, re-embed, import, checks) — is recorded in a new
  `logs.db` with time, API key, chat, experts, model, tokens, cost and duration; memory calls are
  charged to the key and chat of their messages. *Costs* sums them by key, expert, model role
  (main / embedding / extraction) and model, above a flat list. *Logs* (the journal, off by
  default) also keeps what was sent and received for 7 days (configurable): input on the left,
  response on the right, details on hover, filter by chat. Images are replaced by a mark, texts
  capped at 2 MB, streams reassembled. Streamed chats now ask the provider for usage
  (`stream_options.include_usage`) unless the client set it.

- **Built-in admin MCP server** (`admin`, ticked per API key, off by default): a model can show the
  memory settings and experts, list the models memory may use, change the memory settings (not the
  zero-data-retention policy; new models are checked before they are saved), switch memory on or
  off, and create or edit experts. No deleting, no keys, providers or MCP servers. Every change is
  logged with the state before and after; *Memory → Settings → Changes made by the model* lists
  them with Revert. External MCP servers can no longer be named `admin`.

- **Facts are addressable in the chat**: the memory block names the expert of each section (name
  and description) and shows every fact with its short id, e.g. `- [2026-11-23] The user … (3f2a9c1b)`.
  It ends with how to fix notes: with the memory tools when the key has them, otherwise by saying
  it in the chat (memory updates itself) or in *Memory → Facts*.
- New MCP tool `memory-update_fact` replaces a fact's text as given (new vector, history kept); all
  fact tools accept the short id. Facts can also be edited by hand on the fact page; the facts list
  shows the short id.

- **Ready to use on a fresh install**: memory starts with three experts with full prompts —
  `general`, `psychology` (moods and their causes, stress, sleep, what helps; dated states kept as
  history) and `finance` (income, expenses, debts, savings, goals; never card or account numbers) —
  and the default models `qwen/qwen3-235b-a22b-2507` / `openai/text-embedding-3-small`. Saving the
  first provider that serves them switches memory on by itself (once; any manual memory setup
  cancels it). An expert can be marked "Tick for new API keys" (on a fresh install: `general`).
- The extraction input starts with the date the messages were written, so "yesterday" or "next
  May" become dates in the facts.

- **Banks are now experts, everywhere**: a memory expert is a helper with its own memory and
  prompts (general facts, mental health, the car…); its extraction prompt decides what of a message
  matters for its role. Renamed throughout: UI (*Memory → Experts*, `/ui/memory/experts`), the
  `X-Memory-Expert` header, the MCP tools' `expert` argument, `import-memsvc --expert`, and the
  database (`memory_experts`, column `expert`). Older data dirs are converted at start.
- **An API key ticks several experts**: each ticked expert learns from the key's chats and adds its
  facts to them (a section per expert in the system prompt). `X-Memory-Expert` takes a
  comma-separated list. The memory MCP tools work on all of the key's experts, name the expert of
  each fact and take an optional `expert` (`save_fact` needs it when there are several).
- **Removed: an expert reading other experts** ("Also search" / `read_banks`); choose the experts
  per key instead. Existing read lists are dropped at upgrade.
- Overview draws the memory block once (one link in from the Chat API, one from the MCP gateway, one out to the outgoing API) with every expert as its own block under it, with its fact count.
- **Overview is a live map of the service**: API keys on the left, providers and MCP servers on the
  right, ProxyLLM in a frame between them with three parts — the LLM proxy (Chat API → model filter →
  outgoing API), the built-in memory (fed from the Chat API, adding the remembered facts to each chat
  on its way out, and offered as tools through the gateway) and the MCP gateway — joined by the
  paths requests take. Each block is green
  (works), red (fails) or grey (not set up or disabled). Providers are checked live (OpenRouter
  with `GET /key`, so a bad key shows; others with `GET /models`) and MCP servers are connected to,
  8 s per check, in parallel; "Check again" repeats it. Hovering a block highlights its path
  (a key follows only its own requests); a click shows its details and a link to its settings.
  Below the map a list of what needs attention, in setup order.

## 1.1.0

- **Several entries of one service**: a provider row is one endpoint with one key, and the same
  service (e.g. OpenRouter) can be added again with another key. Memory → Settings picks, for the
  extraction and the embedding model separately, which provider entry's key the calls use (any entry
  with the same base URL); replaces the single "API key" field of memory settings.
- **Memory is "on" only when it works**: turning it on calls both models once and stays off if one
  fails; saving settings while on checks again and turns memory off on failure.
- **New admin UI**: tabs Overview, Providers, Models, MCP servers, Memory, Access (API keys and UI
  users on one page), each with its count (providers, enabled models, servers, facts, keys + users); one row
  per provider, server, key and user with icon buttons (tooltips on hover); adding and editing in
  dialogs (the add-provider dialog shows the fields of the chosen type); secrets shown as
  beginning…end; every message is a toast at the top right instead of a banner.
- OpenAI-compatible providers also fetch the separate embedding model list when the server has one
  (an entry with OpenRouter's URL gets its embedding models; Ollama's 404 is ignored).
- **Models page**: type and input/output modalities (from OpenRouter's metadata) are shown; every
  column sorts and filters (numbers take `>=128k`, `<1`, `32k-200k`, `free`); the switch and
  "Enable/Disable shown" save without reloading.
- **Memory settings**: for each model the provider entry (whose key is used) comes first, then a
  dropdown of the models it can call. **Min relevance** moved from the banks to the embedding model's
  settings (it depends on the model); the value of bank `general` is taken over. The query
  instruction is explained: used only to embed search queries, empty by default.
- **Memory tabs**: Facts (with "Add fact" for any bank), Banks, Settings (switch and status on top,
  then the models, keys and numbers).
- MCP servers: "Test" answers with a toast (10 s limit); a token can be removed. A new API key is
  shown in a dialog with a Copy button.
- Fixed: the login page showed the `admin` / `admin` hint after the default password was changed;
  "Also search" of a bank was empty instead of "no other banks".

## 1.0.2

- `proxyllm reembed`: recompute every fact's vector with the current embedding model from the
  command line (same as Re-embed all in the UI).

## 1.0.1

- Memory search: a failed or slow query embedding (first attempt limited to 7 s) is retried once,
  so a chat still gets its memory when the provider hiccups.

## 1.0.0

- Several providers: OpenRouter and any OpenAI-compatible server (Ollama, LM Studio, vLLM, OpenAI…).
  Models of all enabled providers in one `/v1/models`; a provider's model prefix keeps names apart.
- Model filter: models are fetched when a provider is saved; enable or disable one by one, all, or
  the ones a search shows. Disabled models are hidden and refused (403).
- Memory rewritten in Go inside ProxyLLM (was the Python service memory-svc with mem0 and Qdrant):
  `memory.db` next to `proxyllm.db`, banks with editable prompts, recent facts, read-only access to
  other banks, re-embedding after an embedding model change, built-in MCP server `memory`.
  Memory is optional and off until enabled.
- The memory bank is chosen by the API key (or the `X-Memory-Bank` header), not by the model name.
- English UI with a setup overview.
- Configuration: only `PROXYLLM_LISTEN` and `PROXYLLM_DATA_DIR`; everything else in the UI.
- `proxyllm import-memsvc` copies facts from memory-svc.
- Removed: model aliases, the `openrouter/` and `<bank>/` model name prefixes, memory-svc client,
  first-start seeding from the environment.

Upgrading from 0.x: the OpenRouter key becomes the provider `openrouter` (models fetched at start,
all enabled), the models of the `memory-extract` / `memory-embed` aliases become the memory models
(memory stays off until enabled). Clients must use plain model names (`deepseek/…`, not
`openrouter/deepseek/…` or `mem/deepseek/…`).

## 0.2.0

- Memory pages backed by memory-svc's admin API; `admin` / `admin` with a forced password change.

## 0.1.0

- First version: OpenRouter proxy, memory hook to memory-svc, MCP gateway, API keys, admin UI.
