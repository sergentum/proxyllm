package ui

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"proxyllm/internal/memory"
	"proxyllm/internal/providers"
	"proxyllm/internal/store"
)

// The overview draws the whole service as a graph: clients (API keys) on the
// left, ProxyLLM's entry points, what sits inside it (the model filter and
// memory) and the upstream providers and MCP servers on the right. Each node
// has a status: ok (works), bad (fails), off (not set up or disabled), or wait
// (a live check has not answered yet).

const (
	stOK   = "ok"
	stBad  = "bad"
	stOff  = "off"
	stWait = "wait"
)

// liveTimeout bounds each live check of a provider or MCP server.
const liveTimeout = 8 * time.Second

type ovNode struct {
	ID       string   `json:"id"`
	Col      int      `json:"col"`
	Band     int      `json:"band"` // 0: LLM proxy row, 1: memory row, 2: MCP gateway row, -1: spans all (clients)
	Kind     string   `json:"kind"`
	Title    string   `json:"title"`
	Sub      string   `json:"sub"`
	Rows     []string `json:"rows"`
	Status   string   `json:"status"`
	Problems []string `json:"problems"`
	Details  []string `json:"details"`
	Link     string   `json:"link"`
	LinkText string   `json:"linkText"`
	Step     int      `json:"step"` // the order of setting things up, for the attention list
}

type ovEdge struct {
	From  string  `json:"from"`
	To    string  `json:"to"`
	Label string  `json:"label"`
	Keys  []int64 `json:"keys"` // API keys whose requests take this edge
}

type ovGraph struct {
	Nodes   []*ovNode `json:"nodes"`
	Edges   []ovEdge  `json:"edges"`
	Live    bool      `json:"live"`
	Checked string    `json:"checked"`
}

func (g *ovGraph) add(n *ovNode) *ovNode {
	g.Nodes = append(g.Nodes, n)
	return n
}

func (g *ovGraph) edge(from, to, label string, keys []int64) {
	g.Edges = append(g.Edges, ovEdge{From: from, To: to, Label: label, Keys: keys})
}

func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

// liveResults runs the live checks: every enabled provider and MCP server, in
// parallel. The maps hold "" for a check that passed, else the error.
func (u *UI) liveResults(ctx context.Context, ps []store.Provider, ss []store.MCPServer) (prov map[int64]string, srv map[int64]string) {
	prov, srv = map[int64]string{}, map[int64]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, p := range ps {
		if !p.Enabled {
			continue
		}
		wg.Add(1)
		go func(p store.Provider) {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, liveTimeout)
			defer cancel()
			msg := ""
			if err := u.providers.Ping(cctx, p); err != nil {
				msg = err.Error()
			}
			mu.Lock()
			prov[p.ID] = msg
			mu.Unlock()
		}(p)
	}
	for _, s := range ss {
		if !s.Enabled || u.hooks.Probe == nil {
			continue
		}
		wg.Add(1)
		go func(s store.MCPServer) {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, liveTimeout)
			defer cancel()
			msg := ""
			n, err := u.hooks.Probe(cctx, s)
			switch {
			case cctx.Err() != nil:
				msg = fmt.Sprintf("no answer within %d s", int(liveTimeout/time.Second))
			case err != nil:
				msg = err.Error()
				if t := providers.ErrType(err); t == "connection refused" || t == "unknown host" {
					msg = "cannot reach " + s.URL + ": " + t
				}
			default:
				msg = fmt.Sprintf("tools:%d", n)
			}
			mu.Lock()
			srv[s.ID] = msg
			mu.Unlock()
		}(s)
	}
	wg.Wait()
	return prov, srv
}

// buildGraph collects the graph. With live it also checks the providers and
// MCP servers over the network; without, their status is wait.
func (u *UI) buildGraph(ctx context.Context, live bool) (*ovGraph, error) {
	ps, err := u.store.Providers(ctx)
	if err != nil {
		return nil, err
	}
	perProv, err := u.store.CountModelsByProvider(ctx)
	if err != nil {
		return nil, err
	}
	counts, err := u.store.CountModels(ctx)
	if err != nil {
		return nil, err
	}
	keys, err := u.store.APIKeys(ctx)
	if err != nil {
		return nil, err
	}
	servers, err := u.store.MCPServers(ctx)
	if err != nil {
		return nil, err
	}
	ms, err := u.mem.Settings(ctx)
	if err != nil {
		return nil, err
	}

	var provLive, srvLive map[int64]string
	if live {
		provLive, srvLive = u.liveResults(ctx, ps, servers)
	}

	g := &ovGraph{Edges: []ovEdge{}, Live: live, Checked: time.Now().Format("15:04:05")}
	provByName := map[string]store.Provider{}
	for _, p := range ps {
		provByName[p.Name] = p
	}
	srvName := map[int64]string{}
	for _, s := range servers {
		srvName[s.ID] = s.Name
	}

	// --- clients ---
	var enabledKeys, memKeys, toolKeys, mcpKeys []int64
	serverKeys := map[int64][]int64{}
	for _, k := range keys {
		n := &ovNode{ID: fmt.Sprintf("key:%d", k.ID), Col: 0, Band: -1, Kind: "key", Title: k.Name,
			Link: "/ui/access", LinkText: "Open Access"}
		n.Details = append(n.Details, "Key "+k.Hint+"…")
		if k.LastUsed.IsZero() {
			n.Details = append(n.Details, "Never used yet")
		} else {
			n.Details = append(n.Details, "Last used "+k.LastUsed.Local().Format("2006-01-02 15:04"))
		}
		experts, mcpNames := "—", "—"
		if len(k.MemoryExperts) > 0 {
			experts = strings.Join(k.MemoryExperts, ", ")
		}
		var names []string
		for _, id := range k.Servers {
			names = append(names, srvName[id])
		}
		if k.MemoryTools {
			names = append(names, "memory")
		}
		if k.AdminTools {
			names = append(names, "admin")
		}
		if len(names) > 0 {
			mcpNames = strings.Join(names, ", ")
			n.Details = append(n.Details, "MCP: "+mcpNames)
		} else {
			n.Details = append(n.Details, "No MCP servers")
		}
		if len(k.MemoryExperts) > 0 {
			n.Details = append(n.Details, "Experts that learn from its chats and add their facts: "+experts)
		} else {
			n.Details = append(n.Details, "Memory off for this key")
		}
		// one name per line, so a key with many experts or servers stays readable
		n.Rows = []string{"experts:"}
		for _, e := range k.MemoryExperts {
			n.Rows = append(n.Rows, "  "+e)
		}
		if len(k.MemoryExperts) == 0 {
			n.Rows[0] = "experts: —"
		}
		n.Rows = append(n.Rows, "MCP:")
		for _, name := range names {
			n.Rows = append(n.Rows, "  "+name)
		}
		if len(names) == 0 {
			n.Rows[len(n.Rows)-1] = "MCP: —"
		}
		if !k.Enabled {
			n.Status = stOff
			n.Problems = append(n.Problems, "The key is disabled")
			g.add(n)
			continue
		}
		n.Status = stOK
		g.add(n)
		enabledKeys = append(enabledKeys, k.ID)
		g.edge(n.ID, "v1", "", []int64{k.ID})
		if len(k.MemoryExperts) > 0 {
			memKeys = append(memKeys, k.ID)
		}
		if k.MemoryTools {
			toolKeys = append(toolKeys, k.ID)
		}
		if len(k.Servers) > 0 || k.MemoryTools || k.AdminTools {
			mcpKeys = append(mcpKeys, k.ID)
			g.edge(n.ID, "mcp", "", []int64{k.ID})
		}
		for _, id := range k.Servers {
			serverKeys[id] = append(serverKeys[id], k.ID)
		}
	}
	if len(keys) == 0 {
		g.add(&ovNode{ID: "key:none", Col: 0, Band: -1, Kind: "key", Title: "No API keys", Sub: "clients cannot connect",
			Status: stOff, Problems: []string{"Create an API key for each client (Open WebUI, scripts…)"},
			Link: "/ui/access?open=add-key", LinkText: "Create a key"})
	}

	// The providers memory calls (through the outgoing API, like chats).
	memProv := map[string][]string{} // provider name -> what memory calls it for
	if ms.Enabled {
		via := func(v, model string) string {
			if v != "" {
				return v
			}
			if m, err := u.store.ModelByExposed(ctx, model); err == nil {
				return m.Provider
			}
			return ""
		}
		if ep := via(ms.ExtractVia, ms.ExtractModel); ep != "" {
			memProv[ep] = append(memProv[ep], "extraction")
		}
		if bp := via(ms.EmbedVia, ms.EmbedModel); bp != "" {
			memProv[bp] = append(memProv[bp], "embeddings")
		}
	}
	memUsers := append(append([]int64{}, memKeys...), toolKeys...)

	// --- upstream: providers ---
	provStatus := map[string]string{}
	var targets, targetsBad int // enabled providers that get requests, and those failing
	var outNames []string
	for _, p := range ps {
		c := perProv[p.ID]
		n := &ovNode{ID: fmt.Sprintf("prov:%d", p.ID), Col: 4, Band: 0, Kind: "provider", Title: p.Name,
			Sub:  fmt.Sprintf("%d of %d models on", c.Usable, c.Total),
			Link: "/ui/providers?open=" + fmt.Sprintf("edit-provider-%d", p.ID), LinkText: "Edit provider"}
		kind := "OpenAI-compatible"
		if p.Type == store.ProviderOpenRouter {
			kind = "OpenRouter"
		}
		n.Details = append(n.Details, kind+" · "+p.BaseURL)
		if p.APIKey != "" {
			n.Details = append(n.Details, "Key "+store.MaskSecret(p.APIKey))
		} else {
			n.Details = append(n.Details, "No key")
		}
		if !p.FetchedAt.IsZero() {
			n.Details = append(n.Details, "Models fetched "+p.FetchedAt.Local().Format("2006-01-02 15:04"))
		}
		if p.LastError != "" {
			n.Details = append(n.Details, "Last model fetch failed: "+p.LastError)
		}
		if uses := memProv[p.Name]; len(uses) > 0 {
			n.Rows = append(n.Rows, "memory: "+strings.Join(uses, " + "))
			n.Details = append(n.Details, "Memory calls it for "+strings.Join(uses, " and "))
		}
		switch {
		case !p.Enabled:
			n.Status = stOff
			n.Problems = append(n.Problems, "The provider is disabled")
		case !live:
			n.Status = stWait
		case provLive[p.ID] != "":
			n.Status = stBad
			n.Problems = append(n.Problems, provLive[p.ID])
		default:
			n.Status = stOK
			n.Details = append(n.Details, "Answered the check just now")
		}
		if p.Enabled && c.Total == 0 {
			n.Problems = append(n.Problems, "No models fetched — press Refresh on the Providers page")
		}
		provStatus[p.Name] = n.Status
		if p.Enabled {
			var label []string
			var ks []int64
			if c.Usable > 0 {
				label = append(label, plural(c.Usable, "model", "models"))
				ks = append(ks, enabledKeys...)
			}
			if uses := memProv[p.Name]; len(uses) > 0 {
				label = append(label, "memory")
				ks = append(ks, memUsers...)
			}
			if len(label) > 0 {
				targets++
				if n.Status == stBad {
					targetsBad++
				}
			}
			outNames = append(outNames, p.Name)
			g.edge("out", n.ID, "", ks)
		}
		g.add(n)
	}
	if len(ps) == 0 {
		g.add(&ovNode{ID: "prov:none", Col: 4, Band: 0, Kind: "provider", Title: "No providers", Sub: "nothing to call",
			Status: stOff, Problems: []string{"Add OpenRouter or any OpenAI-compatible server (Ollama, vLLM…)"},
			Link: "/ui/providers?open=add-provider", LinkText: "Add a provider"})
	}

	// --- upstream: MCP servers ---
	var granted, grantedBad int
	for _, s := range servers {
		n := &ovNode{ID: fmt.Sprintf("srv:%d", s.ID), Col: 4, Band: 2, Kind: "server", Title: s.Name, Sub: "MCP server",
			Link: fmt.Sprintf("/ui/servers?open=edit-server-%d", s.ID), LinkText: "Edit server"}
		n.Details = append(n.Details, s.URL)
		if s.Token != "" {
			n.Details = append(n.Details, "Token "+store.MaskSecret(s.Token))
		}
		ks := serverKeys[s.ID]
		switch {
		case !s.Enabled:
			n.Status = stOff
			n.Problems = append(n.Problems, "The server is disabled")
		case !live:
			n.Status = stWait
		case strings.HasPrefix(srvLive[s.ID], "tools:"):
			n.Status = stOK
			n.Sub = "MCP server · " + strings.TrimPrefix(srvLive[s.ID], "tools:") + " tools"
		default:
			n.Status = stBad
			n.Problems = append(n.Problems, srvLive[s.ID])
		}
		if s.Enabled {
			if len(ks) == 0 {
				n.Problems = append(n.Problems, "No API key may use it — tick it for a key on the Access page")
			} else {
				granted++
				if n.Status == stBad {
					grantedBad++
				}
				g.edge("mcp", n.ID, "", ks)
			}
		}
		g.add(n)
	}

	// --- LLM proxy: model filter ---
	mn := g.add(&ovNode{ID: "models", Col: 2, Band: 0, Kind: "models", Title: "Model filter",
		Sub:  fmt.Sprintf("%d of %d models enabled", counts.Usable, counts.Total),
		Link: "/ui/models", LinkText: "Open Models"})
	mn.Details = append(mn.Details, "Clients see and may call only the enabled models of enabled providers")
	switch {
	case counts.Total == 0:
		mn.Status = stOff
		mn.Problems = append(mn.Problems, "No models yet — add a provider and fetch its models")
	case counts.Usable == 0:
		mn.Status = stOff
		mn.Problems = append(mn.Problems, "No model is enabled")
	default:
		mn.Status = stOK
	}

	// --- memory: the engine and one block per expert ---
	memNode := g.add(&ovNode{ID: "memory", Col: 2, Band: 1, Kind: "memory", Title: "Memory",
		Link: "/ui/memory/settings", LinkText: "Open memory settings"})
	if err := u.memoryNode(ctx, memNode, ms, provByName, provStatus, live); err != nil {
		return nil, err
	}
	if ms.Enabled {
		memNode.Details = append([]string{"Runs the experts: hands every chat message of a key to each of its experts " +
			"and adds their remembered facts to the chat's system prompt — the client does nothing"}, memNode.Details...)
		if len(memKeys) == 0 {
			memNode.Problems = append(memNode.Problems, "No API key has a memory expert — chats are not remembered")
		} else {
			g.edge("v1", "memory", "recall", memKeys)
			g.edge("memory", "out", "facts → prompt", memKeys)
		}
		var mcpMem []int64
		for _, k := range keys {
			if k.Enabled && ((k.MemoryTools && len(k.MemoryExperts) > 0) || k.AdminTools) {
				mcpMem = append(mcpMem, k.ID)
			}
		}
		if len(mcpMem) > 0 {
			g.edge("mcp", "memory", "memory tools", mcpMem)
		}
	}
	experts, err := u.mem.Experts(ctx)
	if err != nil {
		return nil, err
	}
	factCounts, err := u.mem.FactCounts(ctx)
	if err != nil {
		return nil, err
	}
	for _, e := range experts {
		id := "exp:" + e.Name
		n := g.add(&ovNode{ID: id, Col: 2, Band: 1, Kind: "expert", Title: e.Name, Sub: e.Description,
			Rows: []string{plural(factCounts[e.Name], "fact", "facts")},
			Link: "/ui/memory/experts/" + e.Name, LinkText: "Edit expert"})
		n.Details = append(n.Details, plural(factCounts[e.Name], "fact", "facts"),
			fmt.Sprintf("Adds to a chat: up to %d core, %d newest and %d relevant facts", e.CoreMax, e.RecentN, e.TopK),
			fmt.Sprintf("Remembers messages of at least %d characters, by its own extraction prompt", e.MinChars))
		var names []string
		var chatKeys []int64
		for _, k := range keys {
			if !k.Enabled || !slices.Contains(k.MemoryExperts, e.Name) {
				continue
			}
			names = append(names, k.Name)
			chatKeys = append(chatKeys, k.ID)
		}
		if len(names) > 0 {
			n.Details = append(n.Details, "Used by "+strings.Join(names, ", "))
		}
		switch {
		case !ms.Enabled:
			n.Status = stOff
			n.Problems = append(n.Problems, "Memory is off")
		case len(chatKeys) == 0:
			n.Status = stOff
			n.Problems = append(n.Problems, "No API key has this expert — tick it for a key on the Access page")
		default:
			n.Status = memNode.Status
			g.edge("memory", id, "", chatKeys)
		}
	}

	// --- LLM proxy: outgoing API ---
	out := g.add(&ovNode{ID: "out", Col: 3, Band: 0, Kind: "out", Title: "Outgoing API",
		Sub: plural(len(outNames), "provider", "providers"), Link: "/ui/providers", LinkText: "Open Providers"})
	out.Details = append(out.Details, "Sends each chat — with the remembered facts already in its prompt — to the "+
		"model's provider, and memory's own extraction and embedding calls")
	if len(outNames) > 0 {
		out.Details = append(out.Details, "Providers: "+strings.Join(outNames, ", "))
	}
	g.edge("models", "out", "", enabledKeys)
	switch {
	case targets == 0:
		out.Status = stOff
		out.Problems = append(out.Problems, "No enabled provider has enabled models")
	case !live:
		out.Status = stWait
	case targetsBad == targets:
		out.Status = stBad
		out.Problems = append(out.Problems, "No provider it calls answers")
	default:
		out.Status = stOK
		if targetsBad > 0 {
			out.Details = append(out.Details, plural(targetsBad, "provider does", "providers do")+" not answer")
		}
	}

	// --- entry points ---
	v1 := g.add(&ovNode{ID: "v1", Col: 1, Band: 0, Kind: "entry", Title: "Chat API", Sub: "/v1 · chat, embeddings, models",
		Link: "/ui/models", LinkText: "Open Models"})
	v1.Details = append(v1.Details, "OpenAI-compatible: POST /v1/chat/completions, POST /v1/embeddings, GET /v1/models")
	g.edge("v1", "models", "", enabledKeys)
	switch {
	case len(enabledKeys) == 0:
		v1.Status = stOff
		v1.Problems = append(v1.Problems, "No enabled API key — no client can call it")
	case mn.Status != stOK:
		v1.Status = mn.Status
		v1.Problems = append(v1.Problems, "No model can be called")
	case out.Status == stBad:
		v1.Status = stBad
		v1.Problems = append(v1.Problems, "No provider answers")
	default:
		v1.Status = stOK
		v1.Details = append(v1.Details, plural(len(enabledKeys), "key", "keys")+" may call it")
	}

	gw := g.add(&ovNode{ID: "mcp", Col: 1, Band: 2, Kind: "entry", Title: "MCP gateway", Sub: "/mcp · tools of all servers",
		Link: "/ui/servers", LinkText: "Open MCP servers"})
	gw.Details = append(gw.Details, "Streamable HTTP: /mcp (every server the key may use) or /mcp/<server> (one server)")
	// the built-in memory and admin servers count as working tools
	memTools := ms.Enabled && len(toolKeys) > 0
	for _, k := range keys {
		memTools = memTools || (k.Enabled && k.AdminTools)
	}
	switch {
	case len(mcpKeys) == 0:
		gw.Status = stOff
		gw.Problems = append(gw.Problems, "Optional: no API key may use an MCP server — tick servers for a key on the Access page")
	case granted == 0 && !memTools:
		gw.Status = stOff
		gw.Problems = append(gw.Problems, "The servers the keys may use are disabled")
	case live && granted > 0 && grantedBad == granted && !memTools:
		gw.Status = stBad
		gw.Problems = append(gw.Problems, "None of its servers answers")
	default:
		gw.Status = stOK
		gw.Details = append(gw.Details, plural(len(mcpKeys), "key", "keys")+" may use it")
	}

	steps := map[string]int{"provider": 1, "models": 2, "key": 3, "entry": 4, "out": 4, "server": 5, "memory": 6, "expert": 7}
	for _, n := range g.Nodes {
		n.Step = steps[n.Kind]
	}
	sort.SliceStable(g.Nodes, func(i, j int) bool { return g.Nodes[i].Col < g.Nodes[j].Col })
	return g, nil
}

// memoryNode fills the memory engine's node: off, or on with its models and
// queue, red when something keeps it from working.
func (u *UI) memoryNode(ctx context.Context, n *ovNode, ms memory.Settings,
	provByName map[string]store.Provider, provStatus map[string]string, live bool) error {
	if !ms.Enabled {
		n.Status = stOff
		if fresh, _ := u.mem.Fresh(ctx); fresh {
			n.Problems = append(n.Problems, "Switches on by itself with the default models ("+ms.ExtractModel+", "+ms.EmbedModel+
				") once an OpenRouter provider is added — or choose other models in Memory → Settings")
		} else {
			n.Problems = append(n.Problems, "Optional: memory is off — the proxy can remember facts from chats and add them to later chats")
		}
		n.LinkText = "Set up memory"
		return nil
	}
	n.Rows = []string{"extract: " + shortModel(ms.ExtractModel), "embed: " + shortModel(ms.EmbedModel)}
	n.Details = append(n.Details, "Extraction model "+ms.ExtractModel, "Embedding model "+ms.EmbedModel,
		fmt.Sprintf("Min relevance %.2f", ms.MinRelevance))
	for _, m := range []struct{ what, model, via string }{
		{"extraction", ms.ExtractModel, ms.ExtractVia}, {"embedding", ms.EmbedModel, ms.EmbedVia}} {
		rt, err := u.providers.Resolve(ctx, m.model, false)
		if err != nil {
			n.Problems = append(n.Problems, fmt.Sprintf("The %s model %s cannot be called: %v", m.what, m.model, err))
			continue
		}
		name := rt.Provider.Name
		if m.via != "" {
			name = m.via
			if _, ok := provByName[m.via]; !ok {
				n.Problems = append(n.Problems, fmt.Sprintf("The %s key %s no longer exists", m.what, m.via))
				continue
			}
		}
		if live && provStatus[name] == stBad {
			n.Problems = append(n.Problems, fmt.Sprintf("The %s model's provider %s does not answer", m.what, name))
		}
	}
	st, err := u.mem.Status(ctx)
	if err != nil {
		return err
	}
	if !st.WorkerRunning {
		n.Problems = append(n.Problems, "The background worker is not running")
	}
	retrying := st.SinglesRetrying
	queued := st.Singles
	for _, c := range st.Chats {
		queued += c.Messages
		if c.Attempts > 0 {
			retrying++
		}
	}
	if retrying > 0 {
		n.Problems = append(n.Problems, plural(retrying, "batch is", "batches are")+" being retried after failed model calls")
	}
	if st.Stale > 0 {
		n.Problems = append(n.Problems, plural(st.Stale, "fact has", "facts have")+" no vector of the current embedding model — run Re-embed all")
	}
	n.Details = append(n.Details, plural(queued, "message", "messages")+" waiting in the queue")
	if st.FormatFailures+st.TransportFailures > 0 {
		n.Details = append(n.Details, fmt.Sprintf("Since start: %d failed model calls, %d skipped batches",
			st.TransportFailures, st.FormatFailures))
	}
	if len(n.Problems) > 0 {
		n.Status = stBad
	} else if live {
		n.Status = stOK
	} else {
		n.Status = stWait
	}
	return nil
}

// shortModel drops the vendor part of a model id for the small node rows.
func shortModel(id string) string {
	if i := strings.LastIndex(id, "/"); i >= 0 {
		return id[i+1:]
	}
	return id
}

func (u *UI) overviewPage(w http.ResponseWriter, r *http.Request, user store.User) {
	g, err := u.buildGraph(r.Context(), false)
	if err != nil {
		u.fail(w, err)
		return
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	u.render(w, "overview", u.data(r, user, map[string]any{
		"Graph": g, "BaseURL": scheme + "://" + r.Host + "/v1", "MCPURL": scheme + "://" + r.Host + "/mcp",
	}))
}

// overviewStatus answers the page's live check with the graph as JSON.
func (u *UI) overviewStatus(w http.ResponseWriter, r *http.Request, _ store.User) {
	g, err := u.buildGraph(r.Context(), true)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		u.writeJSON(w, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	u.writeJSON(w, g)
}
