package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"proxyllm/internal/auth"
	"proxyllm/internal/memory"
	"proxyllm/internal/store"
)

// --- fake provider (OpenRouter-like or OpenAI-compatible) ---

type fakeReq struct {
	Path string
	Auth string
	Kind string // chat, extract, update, embed
	Body map[string]any
}

type fakeProvider struct {
	srv        *httptest.Server
	openrouter bool

	mu          sync.Mutex
	models      []string // listed on /models
	embedModels []string // /embeddings/models (OpenRouter) or also on /models
	reqs        []fakeReq
	facts       map[string][]string // user message → facts the fake extraction returns
	// hook may answer a request instead of the default behaviour.
	hook    func(kind string, body map[string]any) (status int, content string, handled bool)
	release chan struct{}
}

func newFakeProvider(t *testing.T, openrouter bool, models ...string) *fakeProvider {
	f := &fakeProvider{openrouter: openrouter, models: models, facts: map[string][]string{}, release: make(chan struct{})}
	mux := http.NewServeMux()
	list := func(ids []string) string {
		var data []map[string]any
		for _, id := range ids {
			m := map[string]any{"id": id, "name": "Model " + id, "context_length": 131072,
				"pricing": map[string]string{"prompt": "0.00000015", "completion": "0.0000006"}}
			if openrouter {
				out := "text"
				for _, e := range f.embedModels {
					if e == id {
						out = "embeddings"
					}
				}
				m["architecture"] = map[string]any{"output_modalities": []string{out}}
			}
			data = append(data, m)
		}
		b, _ := json.Marshal(map[string]any{"data": data})
		return string(b)
	}
	mux.HandleFunc("GET /models", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		ids := append([]string{}, f.models...)
		if !openrouter {
			ids = append(ids, f.embedModels...)
		}
		f.mu.Unlock()
		fmt.Fprint(w, list(ids))
	})
	if openrouter {
		mux.HandleFunc("GET /embeddings/models", func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			ids := append([]string{}, f.embedModels...)
			f.mu.Unlock()
			fmt.Fprint(w, list(ids))
		})
	}
	mux.HandleFunc("POST /chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		kind := "chat"
		if body["response_format"] != nil {
			kind = "update"
			if msgs, _ := body["messages"].([]any); len(msgs) == 2 {
				kind = "extract"
			}
		}
		f.record(r, kind, body)
		if status, content, ok := f.runHook(kind, body); ok {
			answer(w, status, content)
			return
		}
		switch kind {
		case "extract":
			answer(w, 200, f.extract(body))
		case "update":
			answer(w, 200, fakeUpdate(body))
		default:
			if body["stream"] == true {
				w.Header().Set("Content-Type", "text/event-stream")
				fl := w.(http.Flusher)
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"one\"}}]}\n\n")
				fl.Flush()
				select {
				case <-f.release:
				case <-time.After(5 * time.Second):
				}
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"two\"},\"finish_reason\":\"stop\"}]}\n\n")
				if so, _ := body["stream_options"].(map[string]any); so["include_usage"] == true {
					fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":2}}\n\n")
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "x", "choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "ok"}}},
				"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20, "cost": 0.002}})
		}
	})
	mux.HandleFunc("POST /embeddings", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.record(r, "embed", body)
		if status, _, ok := f.runHook("embed", body); ok {
			w.WriteHeader(status)
			return
		}
		model, _ := body["model"].(string)
		var data []map[string]any
		inputs, _ := body["input"].([]any)
		for i, in := range inputs {
			data = append(data, map[string]any{"index": i, "embedding": fakeVec(model, fmt.Sprint(in))})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "usage": map[string]any{"prompt_tokens": 10 * len(inputs), "total_tokens": 10 * len(inputs)}})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func answer(w http.ResponseWriter, status int, content string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if status != 200 {
		fmt.Fprint(w, `{"error":{"message":"fake failure"}}`)
		return
	}
	finish := "stop"
	if rest, ok := strings.CutPrefix(content, cutMark); ok {
		content, finish = rest, "length" // the answer stopped at max_tokens
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"id": "x", "choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": content}, "finish_reason": finish}},
		"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20}})
}

// cutMark before a hook's content makes the fake answer stop at the token
// limit (finish_reason "length").
const cutMark = "\x00cut:"

func (f *fakeProvider) record(r *http.Request, kind string, body map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, fakeReq{Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Kind: kind, Body: body})
}

func (f *fakeProvider) runHook(kind string, body map[string]any) (int, string, bool) {
	f.mu.Lock()
	hook := f.hook
	f.mu.Unlock()
	if hook == nil {
		return 0, "", false
	}
	return hook(kind, body)
}

func (f *fakeProvider) setHook(h func(kind string, body map[string]any) (int, string, bool)) {
	f.mu.Lock()
	f.hook = h
	f.mu.Unlock()
}

func (f *fakeProvider) setFacts(msg string, facts ...string) {
	f.mu.Lock()
	f.facts[msg] = facts
	f.mu.Unlock()
}

// requests returns the recorded requests of a kind ("" for all).
func (f *fakeProvider) requests(kind string) []fakeReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeReq
	for _, r := range f.reqs {
		if kind == "" || r.Kind == kind {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeProvider) last(t *testing.T, kind string) fakeReq {
	t.Helper()
	rs := f.requests(kind)
	if len(rs) == 0 {
		t.Fatalf("provider got no %s request", kind)
	}
	return rs[len(rs)-1]
}

func (f *fakeProvider) reset() {
	f.mu.Lock()
	f.reqs = nil
	f.mu.Unlock()
}

func messagesOf(body map[string]any) []map[string]any {
	raw, _ := json.Marshal(body["messages"])
	var out []map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

// extract answers the extraction call: the facts registered for each "user:"
// line of the input.
func (f *fakeProvider) extract(body map[string]any) string {
	msgs := messagesOf(body)
	input, _ := msgs[1]["content"].(string)
	f.mu.Lock()
	defer f.mu.Unlock()
	facts := []string{}
	for _, line := range strings.Split(input, "\n") {
		if text, ok := strings.CutPrefix(line, "user: "); ok {
			facts = append(facts, f.facts[text]...)
		}
	}
	b, _ := json.Marshal(map[string]any{"facts": facts})
	return string(b)
}

// fakeUpdate answers the update call: a new fact whose first four words
// equal those of a stored one updates it, others are added.
func fakeUpdate(body map[string]any) string {
	prompt, _ := messagesOf(body)[0]["content"].(string)
	var blocks []string
	rest := prompt
	for {
		i := strings.Index(rest, "```\n")
		if i < 0 {
			break
		}
		rest = rest[i+4:]
		j := strings.Index(rest, "\n```")
		if j < 0 {
			break
		}
		blocks = append(blocks, rest[:j])
		rest = rest[j+4:]
	}
	var old []struct{ ID, Text string }
	var facts []string
	if strings.Contains(prompt, "Current memory is empty") {
		_ = json.Unmarshal([]byte(blocks[0]), &facts)
	} else {
		_ = json.Unmarshal([]byte(blocks[0]), &old)
		_ = json.Unmarshal([]byte(blocks[1]), &facts)
	}
	head := func(s string) string {
		w := strings.Fields(strings.ToLower(s))
		return strings.Join(w[:min(4, len(w))], " ")
	}
	var actions []map[string]any
	for _, f := range facts {
		action := map[string]any{"id": "new", "text": f, "event": "ADD"}
		for _, o := range old {
			if head(o.Text) == head(f) {
				action = map[string]any{"id": o.ID, "text": f, "event": "UPDATE", "old_memory": o.Text}
			}
		}
		actions = append(actions, action)
	}
	b, _ := json.Marshal(map[string]any{"memory": actions})
	return string(b)
}

var stopWords = map[string]bool{"the": true, "user": true, "and": true, "what": true, "are": true, "was": true,
	"has": true, "have": true, "with": true, "for": true, "that": true, "this": true, "you": true, "now": true}

// fakeVec is a bag-of-words vector; the model name salts the hash, so
// vectors of different models do not match.
func fakeVec(model, text string) []float64 {
	v := make([]float64, 64)
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	for _, w := range words {
		if len(w) < 3 || stopWords[w] {
			continue
		}
		h := fnv.New32a()
		h.Write([]byte(model + "|" + w))
		v[h.Sum32()%64]++
	}
	return v
}

// --- fake upstream MCP server ---

func newFakeMCP(t *testing.T, token string) *httptest.Server {
	return newFakeMCPTools(t, token, "echo")
}

// newFakeMCPTools serves tools of the given names behind a bearer token; each
// answers "<name>:<text>".
func newFakeMCPTools(t *testing.T, token string, names ...string) *httptest.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "1"}, nil)
	type echoIn struct {
		Text string `json:"text"`
	}
	for _, name := range names {
		mcp.AddTool(srv, &mcp.Tool{Name: name, Description: name + " text"},
			func(ctx context.Context, req *mcp.CallToolRequest, in echoIn) (*mcp.CallToolResult, any, error) {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: name + ":" + in.Text}}}, nil, nil
			})
	}
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

// --- clock and logs ---

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// --- harness ---

type harness struct {
	t      *testing.T
	dir    string
	app    *App
	srv    *httptest.Server
	or     *fakeProvider
	clk    *clock
	logs   *logBuf
	apiKey string
	keyID  int64
}

const adminPassword = "correct horse battery"

// newHarness starts ProxyLLM on a fresh data dir with an OpenRouter-like
// provider (models vendor/a, vendor/b, vendor/x; embedding model emb/e), an
// admin with a real password and one API key.
func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, dir: t.TempDir(), clk: &clock{now: time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)}, logs: &logBuf{}}
	h.or = newFakeProvider(t, true, "vendor/a", "vendor/b", "vendor/x")
	h.or.embedModels = []string{"emb/e", "emb/e2"}
	h.open()
	ctx := context.Background()
	id, err := h.app.Store.SaveProvider(ctx, store.Provider{Name: "openrouter", Type: store.ProviderOpenRouter, BaseURL: h.or.srv.URL,
		APIKey: "sk-or-real", Enabled: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	if res := h.app.Providers.Refresh(ctx, id); res.Err != nil {
		t.Fatal(res.Err)
	}
	u, _ := h.app.Store.UserByName(ctx, "admin")
	hash, _ := auth.HashPassword(adminPassword)
	if err := h.app.Store.SetPassword(ctx, u.ID, hash, false); err != nil {
		t.Fatal(err)
	}
	h.apiKey, h.keyID = h.newKey("test")
	return h
}

func (h *harness) open() {
	h.t.Helper()
	log := slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	a, err := Open(Config{DataDir: h.dir}, log, memory.Options{Now: h.clk.Now})
	if err != nil {
		h.t.Fatal(err)
	}
	h.app = a
	h.srv = httptest.NewServer(a.Handler())
	h.t.Cleanup(func() {
		h.srv.Close()
		a.Close()
	})
}

// restart closes and reopens the app on the same data dir.
func (h *harness) restart() {
	h.t.Helper()
	h.srv.Close()
	h.app.Close()
	h.open()
}

// newKey creates an API key with memory experts (none: no memory).
func (h *harness) newKey(name string, experts ...string) (string, int64) {
	h.t.Helper()
	key := auth.NewAPIKey()
	id, err := h.app.Store.CreateAPIKey(context.Background(), name, auth.Hash(key), auth.Hint(key))
	if err != nil {
		h.t.Fatal(err)
	}
	if len(experts) > 0 {
		if err := h.app.Store.SetAPIKeyMemory(context.Background(), id, experts, true); err != nil {
			h.t.Fatal(err)
		}
	}
	return key, id
}

// enableMemory switches memory on with the given models.
func (h *harness) enableMemory(extract, embed string) {
	h.t.Helper()
	s := memory.DefaultSettings()
	s.Enabled, s.ExtractModel, s.EmbedModel = true, extract, embed
	s.MinRelevance = 0.49 // the tests' queries were tuned for this threshold
	if err := h.app.Memory.SaveSettings(context.Background(), s); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) post(path, key string, body any, header ...string) *http.Response {
	h.t.Helper()
	data, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL+path, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	return resp
}

// chat posts a chat and returns the status, failing on transport errors.
func (h *harness) chat(key, model string, msgs []map[string]any, header ...string) int {
	h.t.Helper()
	resp := h.post("/v1/chat/completions", key, map[string]any{"model": model, "messages": msgs}, header...)
	drain(resp)
	return resp.StatusCode
}

func (h *harness) modelIDs(key string) map[string]string {
	h.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var list struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&list)
	out := map[string]string{}
	for _, m := range list.Data {
		out[m.ID] = m.OwnedBy
	}
	return out
}

// runQueue runs the memory worker once and fails on errors.
func (h *harness) runQueue() int {
	h.t.Helper()
	n, err := h.app.Memory.RunOnce(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	return n
}

// waitQueued waits for the background Remember of a chat to land in the queue.
func (h *harness) waitQueued(n int) {
	h.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st, _ := h.app.Memory.Status(context.Background())
		queued := st.Singles
		for _, c := range st.Chats {
			queued += c.Messages
		}
		if queued >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatalf("queue did not reach %d messages", n)
}

func drain(resp *http.Response) string {
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func msg(role, content string) map[string]any {
	return map[string]any{"role": role, "content": content}
}

func user(content string) []map[string]any { return []map[string]any{msg("user", content)} }

func must(resp *http.Response, err error) *http.Response {
	if err != nil {
		panic(err)
	}
	return resp
}

// uiClient logs into the UI and returns a client carrying the session cookie.
func uiClient(t *testing.T, h *harness) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	page := drain(must(c.PostForm(h.srv.URL+"/ui/login", url.Values{"username": {"admin"}, "password": {adminPassword}})))
	if !strings.Contains(page, `id="ov-graph"`) {
		t.Fatalf("login failed: %s", page)
	}
	return c
}

func mcpSession(t *testing.T, endpoint, key string) (*mcp.ClientSession, error) {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	hc := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+key)
		return http.DefaultTransport.RoundTrip(r)
	})}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: hc, DisableStandaloneSSE: true, MaxRetries: -1}, nil)
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func toolNames(t *testing.T, s *mcp.ClientSession) []string {
	t.Helper()
	res, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	return names
}

// overviewStatus runs the overview's live check and returns each block's
// status by its title.
func overviewStatus(t *testing.T, c *http.Client, h *harness) map[string]string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/ui/overview/status", nil)
	req.Header.Set("Accept", "application/json")
	var g struct {
		Nodes []struct{ Title, Status string }
	}
	if err := json.Unmarshal([]byte(drain(must(c.Do(req)))), &g); err != nil {
		t.Fatalf("overview status: %v", err)
	}
	out := map[string]string{}
	for _, n := range g.Nodes {
		out[n.Title] = n.Status
	}
	return out
}
