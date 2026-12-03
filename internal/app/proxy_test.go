package app

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	_ "modernc.org/sqlite"

	"proxyllm/internal/mcpgw"
	"proxyllm/internal/memory"
	"proxyllm/internal/store"
)

func TestAuth(t *testing.T) {
	h := newHarness(t)
	if r := h.post("/v1/chat/completions", "", map[string]any{"model": "vendor/a"}); r.StatusCode != 401 {
		t.Fatalf("no key: %d", r.StatusCode)
	}
	if r := h.post("/v1/chat/completions", "pk-wrong", map[string]any{"model": "vendor/a"}); r.StatusCode != 401 {
		t.Fatalf("bad key: %d", r.StatusCode)
	}
	if resp, _ := http.Get(h.srv.URL + "/health"); resp.StatusCode != 200 {
		t.Fatalf("health: %d", resp.StatusCode)
	}
	// A disabled key is refused (fresh key: not cached yet).
	k, id := h.newKey("off")
	_ = h.app.Store.SetAPIKeyEnabled(context.Background(), id, false)
	if code := h.chat(k, "vendor/a", user("hi")); code != 401 {
		t.Fatalf("disabled key: %d", code)
	}
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	// An API key does not open the UI.
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/ui/access", nil)
	req.Header.Set("Authorization", "Bearer "+h.apiKey)
	if r, _ := noRedirect.Do(req); r.StatusCode != http.StatusSeeOther || r.Header.Get("Location") != "/ui/login" {
		t.Fatalf("UI with API key: %d %s", r.StatusCode, r.Header.Get("Location"))
	}
	// The root leads to the UI.
	if r, _ := noRedirect.Get(h.srv.URL + "/"); r.StatusCode != http.StatusSeeOther || r.Header.Get("Location") != "/ui" {
		t.Fatalf("root: %d %s", r.StatusCode, r.Header.Get("Location"))
	}
}

func TestProvidersAndRouting(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	ollama := newFakeProvider(t, false, "llama3.2:3b", "vendor/a")
	ollama.embedModels = []string{"nomic-embed-text"}

	// Added through the UI: OpenAI-compatible, no key, the prefix defaults to the name.
	c := uiClient(t, h)
	page := drain(must(c.PostForm(h.srv.URL+"/ui/providers", url.Values{"type": {"openai"}, "name": {"ollama"}, "base_url": {ollama.srv.URL}})))
	if !strings.Contains(page, "Provider saved") || !strings.Contains(page, "ollama/llama3.2:3b") {
		t.Fatalf("after adding ollama: %s", page)
	}

	models := h.modelIDs(h.apiKey)
	for id, owner := range map[string]string{"vendor/a": "openrouter", "emb/e": "openrouter", "ollama/llama3.2:3b": "ollama",
		"ollama/vendor/a": "ollama", "ollama/nomic-embed-text": "ollama"} {
		if models[id] != owner {
			t.Fatalf("model %s owned by %q, want %q; list %v", id, models[id], owner, models)
		}
	}

	// Each model goes to its provider, with that provider's key and model id.
	if code := h.chat(h.apiKey, "ollama/llama3.2:3b", user("hi")); code != 200 {
		t.Fatalf("ollama chat: %d", code)
	}
	if r := ollama.last(t, "chat"); r.Body["model"] != "llama3.2:3b" || r.Auth != "" {
		t.Fatalf("ollama got model %v auth %q", r.Body["model"], r.Auth)
	}
	if code := h.chat(h.apiKey, "vendor/a", user("hi")); code != 200 {
		t.Fatalf("openrouter chat: %d", code)
	}
	if r := h.or.last(t, "chat"); r.Body["model"] != "vendor/a" || r.Auth != "Bearer sk-or-real" {
		t.Fatalf("openrouter got model %v auth %q", r.Body["model"], r.Auth)
	}
	if len(ollama.requests("chat")) != 1 {
		t.Fatal("the OpenRouter chat reached ollama")
	}

	// A disabled model is hidden and refused; an unknown one does not exist.
	m, _ := h.app.Store.ModelByExposed(ctx, "vendor/b")
	_ = h.app.Store.SetModelEnabled(ctx, m.ID, false)
	if _, ok := h.modelIDs(h.apiKey)["vendor/b"]; ok {
		t.Fatal("disabled model listed")
	}
	if code := h.chat(h.apiKey, "vendor/b", user("hi")); code != 403 {
		t.Fatalf("disabled model: %d", code)
	}
	if code := h.chat(h.apiKey, "nope/x", user("hi")); code != 404 {
		t.Fatalf("unknown model: %d", code)
	}
	// Old 0.x names are not supported.
	if code := h.chat(h.apiKey, "openrouter/vendor/a", user("hi")); code != 404 {
		t.Fatalf("old name: %d", code)
	}

	// A disabled provider takes its models away.
	op, _ := h.app.Store.ModelByExposed(ctx, "ollama/llama3.2:3b")
	_ = h.app.Store.SetProviderEnabled(ctx, op.ProviderID, false)
	if _, ok := h.modelIDs(h.apiKey)["ollama/llama3.2:3b"]; ok {
		t.Fatal("model of a disabled provider listed")
	}
	if code := h.chat(h.apiKey, "ollama/llama3.2:3b", user("hi")); code != 404 {
		t.Fatalf("model of a disabled provider: %d", code)
	}

	// Same name from a provider without prefix: skipped and reported.
	dup := newFakeProvider(t, false, "vendor/a", "dup/only")
	did, err := h.app.Store.SaveProvider(ctx, store.Provider{Name: "dup", Type: store.ProviderOpenAI, BaseURL: dup.srv.URL, Enabled: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	res := h.app.Providers.Refresh(ctx, did)
	if res.Err != nil || !slices.Equal(res.Conflicts, []string{"vendor/a"}) || res.Added != 1 || !strings.Contains(res.Summary(), "prefix") {
		t.Fatalf("conflict result %+v %s", res, res.Summary())
	}
	if models := h.modelIDs(h.apiKey); models["vendor/a"] != "openrouter" || models["dup/only"] != "dup" {
		t.Fatalf("after conflict %v", models)
	}

	// The provider's list changes: gone → unavailable, new → disabled unless the provider says otherwise.
	h.or.mu.Lock()
	h.or.models = []string{"vendor/a", "vendor/x", "vendor/c"}
	h.or.mu.Unlock()
	orModel, _ := h.app.Store.ModelByExposed(ctx, "vendor/a")
	res = h.app.Providers.Refresh(ctx, orModel.ProviderID)
	if res.Added != 1 || res.Unavailable != 1 {
		t.Fatalf("refresh %+v", res)
	}
	if m, _ := h.app.Store.ModelByExposed(ctx, "vendor/b"); m.Available {
		t.Fatal("dropped model still available")
	}
	if m, _ := h.app.Store.ModelByExposed(ctx, "vendor/c"); m.Enabled {
		t.Fatal("new model enabled by default after the first fetch")
	}
	p, _ := h.app.Store.Provider(ctx, orModel.ProviderID)
	p.NewModelsEnabled = true
	if _, err := h.app.Store.SaveProvider(ctx, p, false); err != nil {
		t.Fatal(err)
	}
	h.or.mu.Lock()
	h.or.models = append(h.or.models, "vendor/d")
	h.or.mu.Unlock()
	h.app.Providers.Refresh(ctx, p.ID)
	if m, _ := h.app.Store.ModelByExposed(ctx, "vendor/d"); !m.Enabled {
		t.Fatal("new model disabled although the provider enables new models")
	}

	// An unreachable provider records the error; the others keep working.
	dup.srv.Close()
	if res := h.app.Providers.Refresh(ctx, did); res.Err == nil {
		t.Fatal("refresh of a closed server succeeded")
	}
	if pr, _ := h.app.Store.Provider(ctx, did); pr.LastError == "" {
		t.Fatal("fetch error not recorded")
	}
	if code := h.chat(h.apiKey, "vendor/a", user("hi")); code != 200 {
		t.Fatalf("chat after another provider failed: %d", code)
	}
	if !strings.Contains(drain(must(c.Get(h.srv.URL+"/ui/providers"))), "cannot reach") {
		t.Fatal("providers page does not show the fetch error")
	}
}

func TestModelFilterPage(t *testing.T) {
	h := newHarness(t)
	c := uiClient(t, h)
	usable := func() int {
		n, _ := h.app.Store.CountModels(context.Background())
		return n.Usable
	}
	if usable() != 5 {
		t.Fatalf("all models start enabled, got %d", usable())
	}
	drain(must(c.PostForm(h.srv.URL+"/ui/models/bulk", url.Values{"scope": {"all"}, "action": {"disable"}})))
	if usable() != 0 {
		t.Fatalf("disable all left %d", usable())
	}
	// The page lists every model (filters run in the browser); "Enable shown"
	// sends the ids of the rows the filters show.
	page := drain(must(c.Get(h.srv.URL + "/ui/models")))
	if strings.Count(page, "<tr data-id=") != 5 {
		t.Fatalf("models page does not list all models: %s", page)
	}
	var ids []string
	for _, name := range []string{"vendor/a", "vendor/b", "vendor/x"} {
		m, _ := h.app.Store.ModelByExposed(context.Background(), name)
		ids = append(ids, fmt.Sprint(m.ID))
	}
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL+"/ui/models/bulk", strings.NewReader(url.Values{"action": {"enable"}, "ids": {strings.Join(ids, ",")}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if out := drain(must(c.Do(req))); usable() != 3 || !strings.Contains(out, `"changed":3`) || !strings.Contains(out, `"usable":3`) {
		t.Fatalf("enable shown: usable %d answer %s", usable(), out)
	}
	// One model off by its switch (JSON answer for the page's fetch).
	m, _ := h.app.Store.ModelByExposed(context.Background(), "vendor/x")
	req, _ = http.NewRequest(http.MethodPost, fmt.Sprintf("%s/ui/models/%d/toggle", h.srv.URL, m.ID), strings.NewReader("enabled=0"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if out := drain(must(c.Do(req))); usable() != 2 || !strings.Contains(out, `"enabled":false`) {
		t.Fatalf("toggle: usable %d answer %s", usable(), out)
	}
	if models := h.modelIDs(h.apiKey); len(models) != 2 || models["vendor/a"] == "" {
		t.Fatalf("/v1/models %v", models)
	}
	// Prices and context length from OpenRouter are shown per million tokens.
	page = drain(must(c.Get(h.srv.URL + "/ui/models?provider=" + fmt.Sprint(m.ProviderID) + "&state=enabled")))
	if !strings.Contains(page, "$0.15") || !strings.Contains(page, "131K") || !strings.Contains(page, `<option value="openrouter" selected>`) {
		t.Fatalf("prices not shown: %s", page)
	}
}

func TestPlainChatPassesThrough(t *testing.T) {
	h := newHarness(t)
	body := map[string]any{"model": "vendor/a", "temperature": 0.3,
		"messages": []any{msg("system", "be brief"), msg("user", "hello there, how are you")},
		"tools":    []any{map[string]any{"type": "function", "function": map[string]any{"name": "f"}}}}
	resp := h.post("/v1/chat/completions", h.apiKey, body)
	if out := drain(resp); resp.StatusCode != 200 || !strings.Contains(out, `"content":"ok"`) {
		t.Fatalf("status %d body %s", resp.StatusCode, out)
	}
	got := h.or.last(t, "chat").Body
	if got["temperature"] != 0.3 || got["tools"] == nil || got["provider"] != nil {
		t.Fatalf("body changed: %v", got)
	}
	if msgs := messagesOf(got); len(msgs) != 2 || msgs[0]["content"] != "be brief" {
		t.Fatalf("messages changed: %v", msgs)
	}
	// Embeddings route the same way.
	resp = h.post("/v1/embeddings", h.apiKey, map[string]any{"model": "emb/e", "input": []string{"x"}})
	if out := drain(resp); resp.StatusCode != 200 || !strings.Contains(out, "embedding") {
		t.Fatalf("embeddings %d %s", resp.StatusCode, out)
	}
}

func TestStreamIsRelayedChunkByChunk(t *testing.T) {
	h := newHarness(t)
	resp := h.post("/v1/chat/completions", h.apiKey, map[string]any{"model": "vendor/a", "stream": true, "messages": user("stream please")})
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	reader := bufio.NewReader(resp.Body)
	first, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(first, "one") {
		t.Fatalf("first chunk %q err %v", first, err)
	}
	// The first chunk arrived while upstream still holds the stream open.
	close(h.or.release)
	rest, _ := io.ReadAll(reader)
	if !strings.Contains(string(rest), "two") || !strings.Contains(string(rest), "[DONE]") {
		t.Fatalf("rest %q", rest)
	}
}

func TestMCPGatewayPermissions(t *testing.T) {
	h := newHarness(t)
	up := newFakeMCP(t, "up-token")
	ctx := context.Background()
	upID, err := h.app.Store.SaveMCPServer(ctx, store.MCPServer{Name: "up", URL: up.URL, Token: "up-token", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	other := newFakeMCP(t, "other-token")
	if _, err := h.app.Store.SaveMCPServer(ctx, store.MCPServer{Name: "other", URL: other.URL, Token: "other-token", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.app.Store.SaveMCPServer(ctx, store.MCPServer{Name: "memory", URL: other.URL, Enabled: true}); err == nil {
		t.Fatal("the reserved name memory was accepted")
	}
	if err := h.app.Store.SetAPIKeyServers(ctx, h.keyID, []int64{upID}); err != nil {
		t.Fatal(err)
	}

	s, err := mcpSession(t, h.srv.URL+"/mcp", h.apiKey)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if names := toolNames(t, s); !slices.Equal(names, []string{"up-echo"}) {
		t.Fatalf("tools %v", names)
	}
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "up-echo", Arguments: map[string]any{"text": "привет"}})
	if err != nil || res.IsError || res.Content[0].(*mcp.TextContent).Text != "echo:привет" {
		t.Fatalf("call: %v %+v", err, res)
	}
	if res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "other-echo", Arguments: map[string]any{"text": "x"}}); err == nil && !res.IsError {
		t.Fatal("called a tool of a server the key may not use")
	}
	one, err := mcpSession(t, h.srv.URL+"/mcp/up", h.apiKey)
	if err != nil {
		t.Fatal(err)
	}
	if names := toolNames(t, one); !slices.Equal(names, []string{"up-echo"}) {
		t.Fatalf("scoped tools %v", names)
	}
	one.Close()
	resp := h.post("/mcp/other", h.apiKey, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("/mcp/other status %d", resp.StatusCode)
	}
	drain(resp)
	if _, err := mcpSession(t, h.srv.URL+"/mcp", "pk-wrong"); err == nil {
		t.Fatal("bad key reached MCP")
	}

	// Through the UI: grant "other", then switch "up" off for everyone.
	c := uiClient(t, h)
	servers, _ := h.app.Store.MCPServers(ctx)
	form := url.Values{}
	for _, srv := range servers {
		form.Add("server", fmt.Sprint(srv.ID))
	}
	drain(must(c.PostForm(fmt.Sprintf("%s/ui/keys/%d/access", h.srv.URL, h.keyID), form)))
	if names := toolNames(t, s); !slices.Equal(names, []string{"other-echo", "up-echo"}) {
		t.Fatalf("after grant %v", names)
	}
	drain(must(c.PostForm(fmt.Sprintf("%s/ui/servers/%d/toggle", h.srv.URL, upID), url.Values{"enabled": {"0"}})))
	if names := toolNames(t, s); !slices.Equal(names, []string{"other-echo"}) {
		t.Fatalf("after disabling up %v", names)
	}
	// The overview: the disabled server is off, the granted one answers.
	st := overviewStatus(t, c, h)
	if st["up"] != "off" || st["other"] != "ok" || st["MCP gateway"] != "ok" || st["Chat API"] != "ok" {
		t.Fatalf("overview after disabling up: %v", st)
	}
	drain(must(c.PostForm(h.srv.URL+"/ui/servers", url.Values{"name": {"dead"}, "url": {"http://127.0.0.1:1/mcp"}, "enabled": {"1"}})))
	if st := overviewStatus(t, c, h); st["dead"] != "bad" || st["other"] != "ok" {
		t.Fatalf("overview with a dead server: %v", st)
	}
	drain(must(c.PostForm(fmt.Sprintf("%s/ui/keys/%d/access", h.srv.URL, h.keyID), url.Values{})))
	if names := toolNames(t, s); len(names) != 0 {
		t.Fatalf("after revoke %v", names)
	}
}

func TestUIKeysAndUsers(t *testing.T) {
	h := newHarness(t)
	jar, _ := cookiejar.New(nil)
	bad := &http.Client{Jar: jar}
	page := drain(must(bad.PostForm(h.srv.URL+"/ui/login", url.Values{"username": {"admin"}, "password": {"wrong password!"}})))
	if !strings.Contains(page, "Wrong username or password") {
		t.Fatalf("bad login page: %s", page)
	}

	c := uiClient(t, h)
	page = drain(must(c.PostForm(h.srv.URL+"/ui/keys", url.Values{"name": {"open-webui"}})))
	key := regexp.MustCompile(`pk-[A-Za-z0-9_-]{43}`).FindString(page)
	if key == "" {
		t.Fatalf("new key not shown: %s", page)
	}
	if strings.Contains(drain(must(c.Get(h.srv.URL+"/ui/keys"))), key) {
		t.Fatal("key shown twice")
	}
	if code := h.chat(key, "vendor/a", user("hi")); code != 200 {
		t.Fatalf("new key refused: %d", code)
	}
	keys, _ := h.app.Store.APIKeys(context.Background())
	var id int64
	for _, k := range keys {
		if k.Name == "open-webui" {
			id = k.ID
		}
	}
	drain(must(c.PostForm(fmt.Sprintf("%s/ui/keys/%d/toggle", h.srv.URL, id), url.Values{"enabled": {"0"}})))
	if code := h.chat(key, "vendor/a", user("hi")); code != 401 {
		t.Fatalf("disabled key still works: %d", code)
	}

	page = drain(must(c.PostForm(h.srv.URL+"/ui/users", url.Values{"username": {"bob"}, "password": {"short"}})))
	if !strings.Contains(page, "at least") {
		t.Fatalf("weak password accepted: %s", page)
	}
	drain(must(c.PostForm(h.srv.URL+"/ui/users", url.Values{"username": {"bob"}, "password": {"another long secret"}})))
	if _, err := h.app.Store.UserByName(context.Background(), "bob"); err != nil {
		t.Fatal("user not created")
	}

	drain(must(c.PostForm(h.srv.URL+"/ui/logout", nil)))
	noRedirect := &http.Client{Jar: c.Jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if r := must(noRedirect.Get(h.srv.URL + "/ui/keys")); r.StatusCode != http.StatusSeeOther {
		t.Fatalf("session survived logout: %d", r.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL+"/ui/keys", strings.NewReader("name=evil"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if r := must(http.DefaultClient.Do(req)); r.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site post: %d", r.StatusCode)
	}
}

// TestFirstRun walks the onboarding path: admin/admin → new password →
// OpenRouter key → models fetched → API key → chat.
func TestFirstRun(t *testing.T) {
	or := newFakeProvider(t, true, "vendor/a", "vendor/b")
	dir := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	a, err := Open(Config{DataDir: dir}, log, memory.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()

	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	page := drain(must(c.PostForm(srv.URL+"/ui/login", url.Values{"username": {"admin"}, "password": {"admin"}})))
	if !strings.Contains(page, "Set your own") {
		t.Fatalf("default login not forced to change: %s", page)
	}
	if !strings.Contains(drain(must(c.Get(srv.URL+"/ui/providers"))), "Set your own") {
		t.Fatal("providers page reachable with the default password")
	}
	if r := must(c.PostForm(srv.URL+"/ui/keys", url.Values{"name": {"x"}})); r.StatusCode != http.StatusForbidden {
		t.Fatalf("POST with the default password: %d", r.StatusCode)
	}
	for _, bad := range []url.Values{
		{"password": {"short"}, "confirm": {"short"}},
		{"password": {"long enough secret"}, "confirm": {"different secret!"}},
	} {
		if p := drain(must(c.PostForm(srv.URL+"/ui/password", bad))); !strings.Contains(p, `, false);`) {
			t.Fatalf("bad new password accepted: %v", bad)
		}
	}
	page = drain(must(c.PostForm(srv.URL+"/ui/password", url.Values{"password": {"a new long secret"}, "confirm": {"a new long secret"}})))
	if !strings.Contains(page, "Password changed") {
		t.Fatalf("change failed: %s", page)
	}
	page = drain(must(c.PostForm(srv.URL+"/ui/login", url.Values{"username": {"admin"}, "password": {"a new long secret"}})))
	if !strings.Contains(page, "No providers") || !strings.Contains(page, "optional") {
		t.Fatalf("overview does not point at providers / memory as optional: %s", page)
	}

	page = drain(must(c.PostForm(srv.URL+"/ui/providers", url.Values{"type": {"openrouter"}, "name": {"openrouter"},
		"base_url": {or.srv.URL}, "api_key": {"sk-or-new"}})))
	if !strings.Contains(page, "2 new") || !strings.Contains(page, "vendor/b") {
		t.Fatalf("models not fetched after adding the key: %s", page)
	}
	page = drain(must(c.PostForm(srv.URL+"/ui/keys", url.Values{"name": {"open-webui"}})))
	key := regexp.MustCompile(`pk-[A-Za-z0-9_-]{43}`).FindString(page)
	resp, _ := http.DefaultClient.Do(func() *http.Request {
		r, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"vendor/b","messages":[{"role":"user","content":"hi"}]}`))
		r.Header.Set("Authorization", "Bearer "+key)
		return r
	}())
	if drain(resp); resp.StatusCode != 200 || or.last(t, "chat").Auth != "Bearer sk-or-new" {
		t.Fatalf("chat after onboarding: %d", resp.StatusCode)
	}

	// reset-admin brings back admin/admin with the mark and ends the session.
	if err := ResetAdmin(context.Background(), a.Store, "admin"); err != nil {
		t.Fatal(err)
	}
	if u, _ := a.Store.UserByName(context.Background(), "admin"); !u.MustChange {
		t.Fatal("reset did not set the must-change mark")
	}
	if p := drain(must(c.Get(srv.URL + "/ui/keys"))); !strings.Contains(p, "Log in to ProxyLLM") {
		t.Fatal("reset did not end the session")
	}
}

// TestUpgradeFrom0x opens a database written by 0.2: the OpenRouter key
// becomes a provider, the memory aliases become the memory models.
func TestUpgradeFrom0x(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "proxyllm.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
		`CREATE TABLE aliases (name TEXT PRIMARY KEY, model TEXT NOT NULL, extra TEXT NOT NULL DEFAULT '{}')`,
		`CREATE TABLE api_keys (id INTEGER PRIMARY KEY, name TEXT NOT NULL, key_hash TEXT NOT NULL UNIQUE, hint TEXT NOT NULL,
			enabled INTEGER NOT NULL DEFAULT 1, created INTEGER NOT NULL, last_used INTEGER NOT NULL DEFAULT 0)`,
		`INSERT INTO settings VALUES ('openrouter_api_key', 'sk-or-old')`,
		`INSERT INTO aliases VALUES ('memory-extract', 'qwen/extract', '{}'), ('memory-embed', 'qwen/embed', '{}')`,
		`INSERT INTO api_keys(name, key_hash, hint, created) VALUES ('open-webui', 'h', 'pk-…', 1)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	a, err := Open(Config{DataDir: dir}, slog.New(slog.NewTextHandler(io.Discard, nil)), memory.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ctx := context.Background()
	ps, _ := a.Store.Providers(ctx)
	if len(ps) != 1 || ps[0].Name != "openrouter" || ps[0].APIKey != "sk-or-old" || ps[0].BaseURL != store.OpenRouterURL || ps[0].ModelPrefix != "" {
		t.Fatalf("providers %+v", ps)
	}
	s, _ := a.Memory.Settings(ctx)
	if s.ExtractModel != "qwen/extract" || s.EmbedModel != "qwen/embed" || s.Enabled || !s.ZDR {
		t.Fatalf("memory settings %+v", s)
	}
	if aliases, _ := a.Store.LegacyAliases(ctx); aliases != nil {
		t.Fatal("aliases table kept")
	}
	keys, _ := a.Store.APIKeys(ctx)
	if len(keys) != 1 || len(keys[0].MemoryExperts) != 0 {
		t.Fatalf("keys %+v", keys)
	}
	if experts, _ := a.Memory.Experts(ctx); len(experts) != 3 || !slices.ContainsFunc(experts, func(e memory.Expert) bool { return e.Name == "general" }) {
		t.Fatalf("experts %+v", experts)
	}
}

// TestMemoryKeyViaProvider: memory settings accept as key only a provider
// entry with the same base URL as the model's provider; turning memory on
// calls both models first.
func TestMemoryKeyViaProvider(t *testing.T) {
	h := newHarness(t)
	c := uiClient(t, h)
	ctx := context.Background()
	page := drain(must(c.PostForm(h.srv.URL+"/ui/providers", url.Values{"type": {"openrouter"}, "name": {"or-memory"},
		"base_url": {h.or.srv.URL}, "api_key": {"sk-or-v1-memory-key-0000000001"}})))
	if !strings.Contains(page, "skipped because another provider already has the same name") {
		t.Fatalf("second entry of the same service: %s", page)
	}
	ollama := newFakeProvider(t, false, "qwen3:8b")
	pid, _ := h.app.Store.SaveProvider(ctx, store.Provider{Name: "ollama", Type: store.ProviderOpenAI, BaseURL: ollama.srv.URL, ModelPrefix: "ollama", Enabled: true}, false)
	h.app.Providers.Refresh(ctx, pid)

	form := url.Values{"extract_model": {"vendor/x"}, "extract_via": {"ollama"}, "embed_model": {"emb/e"}, "batch_size": {"4"},
		"batch_idle_seconds": {"180"}, "max_chars": {"1500"}, "max_code_share": {"0.5"}, "max_attempts": {"5"}}
	if page := drain(must(c.PostForm(h.srv.URL+"/ui/memory/settings", form))); !strings.Contains(page, "same base URL") {
		t.Fatal("key of a provider with another base URL accepted")
	}
	form.Set("extract_via", "or-memory")
	if page := drain(must(c.PostForm(h.srv.URL+"/ui/memory/settings", form))); !strings.Contains(page, "Memory settings saved") {
		t.Fatalf("memory key not saved: %s", page)
	}
	page = drain(must(c.PostForm(h.srv.URL+"/ui/memory/enable", nil)))
	if !strings.Contains(page, "memory is on") || !h.app.Memory.Enabled(ctx) {
		t.Fatalf("enable: %s", page)
	}
	if got := h.or.last(t, "extract").Auth; got != "Bearer sk-or-v1-memory-key-0000000001" {
		t.Fatalf("check call with %q", got)
	}
	// A model that does not answer keeps memory off; saving it while on turns memory off.
	form.Set("extract_model", "ollama/qwen3:8b")
	form.Set("extract_via", "")
	ollama.srv.Close()
	if page := drain(must(c.PostForm(h.srv.URL+"/ui/memory/settings", form))); !strings.Contains(page, "memory is now off") || h.app.Memory.Enabled(ctx) {
		t.Fatalf("broken model saved while on: %s", page)
	}
	if page := drain(must(c.PostForm(h.srv.URL+"/ui/memory/enable", nil))); !strings.Contains(page, "Memory stays off") || h.app.Memory.Enabled(ctx) {
		t.Fatal("memory turned on with a dead model")
	}
}

// TestOpenAIEntryOnOpenRouterGetsEmbeddings: an OpenAI-compatible entry with
// OpenRouter's URL also fetches the separate embedding model list.
func TestOpenAIEntryOnOpenRouterGetsEmbeddings(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pid, err := h.app.Store.SaveProvider(ctx, store.Provider{Name: "orcompat", Type: store.ProviderOpenAI, BaseURL: h.or.srv.URL,
		ModelPrefix: "orcompat", Enabled: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	if res := h.app.Providers.Refresh(ctx, pid); res.Err != nil {
		t.Fatal(res.Err)
	}
	m, err := h.app.Store.ModelByExposed(ctx, "orcompat/emb/e")
	if err != nil || m.Kind != "embedding" {
		t.Fatalf("embedding model %+v %v", m, err)
	}
}

// Tools switched off on the MCP servers page are neither listed nor callable
// through the gateway; the dialog's table shows each tool with its state.
func TestMCPToolFilter(t *testing.T) {
	h := newHarness(t)
	up := newFakeMCPTools(t, "up-token", "echo", "shout")
	ctx := context.Background()
	id, err := h.app.Store.SaveMCPServer(ctx, store.MCPServer{Name: "up", URL: up.URL, Token: "up-token", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.app.Store.SetAPIKeyServers(ctx, h.keyID, []int64{id}); err != nil {
		t.Fatal(err)
	}
	c := uiClient(t, h)
	type toolsReply struct {
		OK    bool
		Tools []mcpgw.ToolInfo
	}
	fetch := func() toolsReply {
		t.Helper()
		req, _ := http.NewRequest("GET", fmt.Sprintf("%s/ui/servers/%d/tools", h.srv.URL, id), nil)
		req.Header.Set("Accept", "application/json")
		var out toolsReply
		if err := json.Unmarshal([]byte(drain(must(c.Do(req)))), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	r := fetch()
	if !r.OK || len(r.Tools) != 2 || r.Tools[0].Name != "echo" || r.Tools[1].Name != "shout" ||
		!r.Tools[0].Enabled || !r.Tools[1].Enabled || r.Tools[0].Tokens == 0 {
		t.Fatalf("tools %+v", r)
	}

	// Saving the dialog with the table: shout unticked.
	form := url.Values{"id": {fmt.Sprint(id)}, "name": {"up"}, "url": {up.URL}, "enabled": {"1"},
		"tools_listed": {"1"}, "tool": {"echo", "shout"}, "tool_on": {"echo"}}
	drain(must(c.PostForm(h.srv.URL+"/ui/servers", form)))
	if srv, _ := h.app.Store.MCPServer(ctx, id); !slices.Equal(srv.DisabledTools, []string{"shout"}) {
		t.Fatalf("disabled %v", srv.DisabledTools)
	}
	s, err := mcpSession(t, h.srv.URL+"/mcp", h.apiKey)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if names := toolNames(t, s); !slices.Equal(names, []string{"up-echo"}) {
		t.Fatalf("tools after filter %v", names)
	}
	if res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "up-shout", Arguments: map[string]any{"text": "x"}}); err == nil && !res.IsError {
		t.Fatal("a switched-off tool was called")
	}
	if r := fetch(); !r.Tools[0].Enabled || r.Tools[1].Enabled {
		t.Fatalf("tools after filter %+v", r.Tools)
	}
	if page := drain(must(c.Get(h.srv.URL + "/ui/servers"))); !strings.Contains(page, "1 off") {
		t.Fatal("servers page does not show the switched-off tool")
	}

	// Saving without fetching keeps the choice; all ticked again shows both.
	delete(form, "tools_listed")
	drain(must(c.PostForm(h.srv.URL+"/ui/servers", form)))
	if names := toolNames(t, s); !slices.Equal(names, []string{"up-echo"}) {
		t.Fatalf("tools after a save without the table %v", names)
	}
	form.Set("tools_listed", "1")
	form["tool_on"] = []string{"echo", "shout"}
	drain(must(c.PostForm(h.srv.URL+"/ui/servers", form)))
	if names := toolNames(t, s); !slices.Equal(names, []string{"up-echo", "up-shout"}) {
		t.Fatalf("tools after enabling all %v", names)
	}
}
