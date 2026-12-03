// Package mcpgw is the MCP gateway: it connects to the upstream MCP servers
// from the store and exposes their tools as "<server>-<tool>" on one
// streamable-HTTP endpoint, showing each API key only the servers it may use.
//
//	/mcp           every enabled server the key may use
//	/mcp/<server>  one server (a separate toggle in Open WebUI)
//
// With memory switched on, a key that has a memory expert and the "memory"
// mark also gets the built-in server "memory": tools over the key's experts.
package mcpgw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"proxyllm/internal/auth"
	"proxyllm/internal/logs"
	"proxyllm/internal/memory"
	"proxyllm/internal/store"
)

// Sep joins server and tool names.
const Sep = "-"

const (
	toolsTTL       = 5 * time.Minute
	connectTimeout = 15 * time.Second
	callTimeout    = 5 * time.Minute
)

// Gateway aggregates upstream MCP servers.
type Gateway struct {
	store   *store.Store
	memory  *memory.Memory // nil: no built-in memory server
	log     *slog.Logger
	version string
	handler http.Handler

	mu        sync.Mutex
	upstreams map[int64]*upstream
}

// New returns a gateway over the MCP servers in st.
func New(st *store.Store, mem *memory.Memory, log *slog.Logger, version string) *Gateway {
	g := &Gateway{store: st, memory: mem, log: log, version: version, upstreams: map[int64]*upstream{}}
	g.handler = mcp.NewStreamableHTTPHandler(g.serverFor, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
	})
	return g
}

type scopeKey struct{}

// ServeHTTP serves /mcp and /mcp/<server>. The API key must already be in the
// request context (auth middleware).
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key, ok := auth.KeyFrom(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	name := strings.Trim(strings.TrimPrefix(r.URL.Path, "/mcp"), "/")
	if (name == store.ReservedServerName && len(g.memoryExperts(r.Context(), key)) > 0) || (name == store.AdminServerName && g.adminFor(key)) {
		r = r.WithContext(context.WithValue(r.Context(), scopeKey{}, name))
	} else if name != "" {
		servers, err := g.allowed(r.Context(), key)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		found := false
		for _, s := range servers {
			if s.Name == name {
				found = true
				break
			}
		}
		if !found {
			http.Error(w, "MCP server not allowed for this key", http.StatusForbidden)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), scopeKey{}, name))
	}
	g.handler.ServeHTTP(w, r)
}

// memoryExperts returns the experts the built-in memory server works on for
// key, or none when the key does not get that server.
func (g *Gateway) memoryExperts(ctx context.Context, key store.APIKey) []string {
	if g.memory == nil || !key.MemoryTools || !g.memory.Enabled(ctx) {
		return nil
	}
	var out []string
	for _, name := range key.MemoryExperts {
		if g.memory.ExpertExists(ctx, name) {
			out = append(out, name)
		}
	}
	return out
}

// adminFor reports whether key gets the built-in admin server.
func (g *Gateway) adminFor(key store.APIKey) bool {
	return g.memory != nil && key.AdminTools
}

// adminDeps gives the admin tools what they read from the settings store:
// the models memory may use, the API keys of each expert, the providers.
func (g *Gateway) adminDeps() memory.AdminDeps {
	return memory.AdminDeps{
		Models: func(ctx context.Context) ([]memory.AdminModel, error) {
			ms, err := g.store.Models(ctx, store.ModelFilter{})
			if err != nil {
				return nil, err
			}
			var out []memory.AdminModel
			for _, m := range ms {
				if m.Available && m.ProviderOn {
					out = append(out, memory.AdminModel{ID: m.ExposedID, Kind: m.Kind, Provider: m.Provider, Context: m.ContextLength})
				}
			}
			return out, nil
		},
		KeysOf: func(ctx context.Context) (map[string][]string, error) {
			keys, err := g.store.APIKeys(ctx)
			if err != nil {
				return nil, err
			}
			out := map[string][]string{}
			for _, k := range keys {
				for _, e := range k.MemoryExperts {
					out[e] = append(out[e], k.Name)
				}
			}
			return out, nil
		},
		Providers: func(ctx context.Context) ([]string, error) {
			ps, err := g.store.Providers(ctx)
			if err != nil {
				return nil, err
			}
			var out []string
			for _, p := range ps {
				if p.Enabled {
					out = append(out, p.Name)
				}
			}
			return out, nil
		},
	}
}

// allowed returns the enabled servers the key may use.
func (g *Gateway) allowed(ctx context.Context, key store.APIKey) ([]store.MCPServer, error) {
	all, err := g.store.MCPServers(ctx)
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, s := range all {
		if s.Enabled && slices.Contains(key.Servers, s.ID) {
			out = append(out, s)
		}
	}
	return out, nil
}

// serverFor builds the MCP server for one request: the tools of the servers
// in scope, each wired to its upstream.
func (g *Gateway) serverFor(r *http.Request) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "proxyllm", Version: g.version}, nil)
	key, _ := auth.KeyFrom(r.Context())
	servers, err := g.allowed(r.Context(), key)
	if err != nil {
		g.log.Error("list MCP servers", "err", err)
		return srv
	}
	scope, _ := r.Context().Value(scopeKey{}).(string)
	experts := g.memoryExperts(r.Context(), key)
	if len(experts) > 0 && (scope == "" || scope == store.ReservedServerName) {
		g.memory.AddTools(srv, experts, logs.Attr{KeyID: key.ID, KeyName: key.Name}, g.log)
	}
	admin := g.adminFor(key)
	if admin && (scope == "" || scope == store.AdminServerName) {
		g.memory.AddAdminTools(srv, key.Name, g.adminDeps(), g.log)
	}

	var wg sync.WaitGroup
	type listed struct {
		up    *upstream
		cfg   store.MCPServer // as stored now: its disabled tools are current, the cached upstream's may not be
		tools []*mcp.Tool
	}
	results := make([]listed, len(servers))
	for i, s := range servers {
		if (scope != "" && s.Name != scope) || (len(experts) > 0 && s.Name == store.ReservedServerName) || (admin && s.Name == store.AdminServerName) {
			continue // the built-in memory server shadows an old external one of that name
		}
		up := g.upstream(s)
		wg.Add(1)
		go func() {
			defer wg.Done()
			tools, err := up.listTools(r.Context())
			if err != nil {
				g.log.Warn("MCP upstream unavailable", "server", up.name(), "err", err)
				return
			}
			results[i] = listed{up: up, cfg: s, tools: tools}
		}()
	}
	wg.Wait()

	for _, res := range results {
		for _, t := range res.tools {
			if res.cfg.ToolOff(t.Name) {
				continue // switched off on the MCP servers page
			}
			addTool(srv, res.up, t, g.log)
		}
	}
	return srv
}

// addTool exposes an upstream tool under its prefixed name.
func addTool(srv *mcp.Server, up *upstream, t *mcp.Tool, log *slog.Logger) {
	if !isObjectSchema(t.InputSchema) {
		log.Warn("skip MCP tool without object input schema", "server", up.name(), "tool", t.Name)
		return
	}
	exposed := &mcp.Tool{
		Name:        up.name() + Sep + t.Name,
		Title:       t.Title,
		Description: t.Description,
		InputSchema: t.InputSchema,
		Annotations: t.Annotations,
	}
	if isObjectSchema(t.OutputSchema) {
		exposed.OutputSchema = t.OutputSchema
	}
	original := t.Name
	srv.AddTool(exposed, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args json.RawMessage
		if req.Params != nil && len(req.Params.Arguments) > 0 {
			args = req.Params.Arguments
		}
		return up.call(ctx, original, args)
	})
}

func isObjectSchema(schema any) bool {
	if schema == nil {
		return false
	}
	data, err := json.Marshal(schema)
	if err != nil {
		return false
	}
	var m map[string]any
	return json.Unmarshal(data, &m) == nil && m["type"] == "object"
}

// sessionLost reports errors meaning the upstream no longer knows our session
// (restarted) or the connection was closed, so the call never ran.
func sessionLost(err error) bool {
	return errors.Is(err, mcp.ErrConnectionClosed) || errors.Is(err, mcp.ErrSessionMissing)
}

// upstream returns the live connection holder for s, replacing it when the
// server's address or token changed.
func (g *Gateway) upstream(s store.MCPServer) *upstream {
	g.mu.Lock()
	defer g.mu.Unlock()
	up, ok := g.upstreams[s.ID]
	if ok && up.cfg.URL == s.URL && up.cfg.Token == s.Token && up.cfg.Name == s.Name {
		return up
	}
	if ok {
		up.close()
	}
	up = &upstream{cfg: s, version: g.version}
	g.upstreams[s.ID] = up
	return up
}

// Invalidate drops cached tools and connections, so the next request sees
// the store's current servers. Call it after any MCP server change.
func (g *Gateway) Invalidate() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, up := range g.upstreams {
		up.close()
		delete(g.upstreams, id)
	}
}

// Probe connects to a server and returns how many tools it offers.
func (g *Gateway) Probe(ctx context.Context, s store.MCPServer) (int, error) {
	up := &upstream{cfg: s, version: g.version}
	defer up.close()
	tools, err := up.listTools(ctx)
	return len(tools), err
}

// ToolInfo is one tool of an upstream server, for the UI's tool filter.
type ToolInfo struct {
	Name        string `json:"name"` // the upstream's name, without the server prefix
	Description string `json:"description"`
	// Tokens is a rough size of the tool in a model's prompt: its name,
	// description and input schema as a client sends them (about four
	// characters a token).
	Tokens  int  `json:"tokens"`
	Enabled bool `json:"enabled"`
}

// Tools connects to a server and lists its tools, sorted by name, each with
// whether the gateway shows it. Tools that are never shown (no object input
// schema) are left out.
func (g *Gateway) Tools(ctx context.Context, s store.MCPServer) ([]ToolInfo, error) {
	up := &upstream{cfg: s, version: g.version}
	defer up.close()
	tools, err := up.listTools(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ToolInfo, 0, len(tools))
	for _, t := range tools {
		if !isObjectSchema(t.InputSchema) {
			continue
		}
		fn, _ := json.Marshal(map[string]any{"type": "function", "function": map[string]any{
			"name": s.Name + Sep + t.Name, "description": t.Description, "parameters": t.InputSchema}})
		out = append(out, ToolInfo{Name: t.Name, Description: t.Description, Tokens: (len(fn) + 3) / 4, Enabled: !s.ToolOff(t.Name)})
	}
	slices.SortFunc(out, func(a, b ToolInfo) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// upstream is one upstream MCP server: a client session, reconnected on
// failure, and its cached tool list.
type upstream struct {
	cfg     store.MCPServer
	version string

	mu         sync.Mutex
	session    *mcp.ClientSession
	tools      []*mcp.Tool
	toolsUntil time.Time
}

func (u *upstream) name() string { return u.cfg.Name }

// bearer adds the upstream's token to every request.
type bearer struct {
	token string
	base  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	if b.token != "" {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+b.token)
	}
	return b.base.RoundTrip(r)
}

// connected returns a live session, connecting if needed. u.mu must be held.
func (u *upstream) connected(ctx context.Context) (*mcp.ClientSession, error) {
	if u.session != nil {
		return u.session, nil
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "proxyllm", Version: u.version}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             u.cfg.URL,
		HTTPClient:           &http.Client{Transport: bearer{token: u.cfg.Token, base: http.DefaultTransport}},
		DisableStandaloneSSE: true,
		MaxRetries:           1,
	}
	cctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	s, err := client.Connect(cctx, transport, nil)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	u.session = s
	return s, nil
}

// reset drops the session. u.mu must be held.
func (u *upstream) reset() {
	if u.session != nil {
		_ = u.session.Close()
		u.session = nil
	}
}

func (u *upstream) close() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.reset()
}

// listTools returns the upstream's tools, cached for toolsTTL.
func (u *upstream) listTools(ctx context.Context) ([]*mcp.Tool, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.tools != nil && time.Now().Before(u.toolsUntil) {
		return u.tools, nil
	}
	tools, err := u.fetchTools(ctx)
	if err != nil {
		// One reconnect: the upstream may have restarted and lost our session.
		u.reset()
		if tools, err = u.fetchTools(ctx); err != nil {
			u.reset()
			return nil, err
		}
	}
	u.tools, u.toolsUntil = tools, time.Now().Add(toolsTTL)
	return tools, nil
}

func (u *upstream) fetchTools(ctx context.Context) ([]*mcp.Tool, error) {
	s, err := u.connected(ctx)
	if err != nil {
		return nil, err
	}
	lctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	var all []*mcp.Tool
	params := &mcp.ListToolsParams{}
	for {
		res, err := s.ListTools(lctx, params)
		if err != nil {
			return nil, fmt.Errorf("list tools: %w", err)
		}
		all = append(all, res.Tools...)
		if res.NextCursor == "" {
			return all, nil
		}
		params = &mcp.ListToolsParams{Cursor: res.NextCursor}
	}
}

// call invokes a tool upstream, reconnecting once if the session broke.
// Tool-level failures come back as a result with IsError, not as an error.
func (u *upstream) call(ctx context.Context, tool string, args json.RawMessage) (*mcp.CallToolResult, error) {
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	params := &mcp.CallToolParams{Name: tool}
	if args != nil {
		params.Arguments = args
	}
	try := func() (*mcp.CallToolResult, error) {
		u.mu.Lock()
		s, err := u.connected(cctx)
		u.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return s.CallTool(cctx, params)
	}
	res, err := try()
	if err == nil || ctx.Err() != nil || !sessionLost(err) {
		// Retry only when the session is gone before the call reached the
		// tool: a tool call is not necessarily safe to repeat.
		return res, err
	}
	u.mu.Lock()
	u.reset()
	u.mu.Unlock()
	return try()
}
