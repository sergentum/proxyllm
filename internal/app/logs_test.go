package app

import (
	"context"
	"encoding/base64"
	"math"
	"net/url"
	"strings"
	"testing"

	"proxyllm/internal/logs"
	"proxyllm/internal/memory"
)

func callsOf(t *testing.T, h *harness, f logs.Filter, texts bool) []logs.Call {
	t.Helper()
	h.app.Calls.Wait()
	f.Limit = 1000
	calls, err := h.app.Calls.List(context.Background(), f, texts)
	if err != nil {
		t.Fatal(err)
	}
	return calls
}

func byPurpose(calls []logs.Call, purpose string) []logs.Call {
	var out []logs.Call
	for _, c := range calls {
		if c.Purpose == purpose {
			out = append(out, c)
		}
	}
	return out
}

// The journal is off by default: costs are recorded, texts are not.
func TestCallLogOffByDefault(t *testing.T) {
	h := newHarness(t)
	if on, days := h.app.Calls.Settings(); on || days != 7 {
		t.Fatalf("defaults: on=%v days=%d", on, days)
	}
	if st := h.chat(h.apiKey, "vendor/a", user("a secret question about Barsik")); st != 200 {
		t.Fatalf("chat: %d", st)
	}
	calls := callsOf(t, h, logs.Filter{}, true)
	if len(calls) != 1 {
		t.Fatalf("calls: %+v", calls)
	}
	c := calls[0]
	if c.Purpose != logs.PurposeChat || c.KeyName != "test" || c.Model != "vendor/a" || c.Status != 200 ||
		c.PromptTokens != 100 || c.CompletionTokens != 20 || c.Cost != 0.002 || c.CostSource != "provider" {
		t.Fatalf("call: %+v", c)
	}
	if c.HasText || c.Request != "" || c.Response != "" {
		t.Fatalf("texts stored with the journal off: %+v", c)
	}
	page := drain(must(uiClient(t, h).Get(h.srv.URL + "/ui/logs")))
	if strings.Contains(page, "Barsik") || !strings.Contains(page, "No texts for this call") {
		t.Fatalf("logs page: %s", page)
	}
}

// With the journal on, a chat with memory records the chat and every memory
// call of it, each with the key, the chat and the expert, and the texts.
func TestCallLogJournal(t *testing.T) {
	h := newHarness(t)
	c := uiClient(t, h)
	drain(must(c.PostForm(h.srv.URL+"/ui/logs/settings", url.Values{"enabled": {"1"}, "keep_days": {"7"}})))
	if on, days := h.app.Calls.Settings(); !on || days != 7 {
		t.Fatalf("settings not saved: %v %d", on, days)
	}
	h.enableMemory("vendor/x", "emb/e")
	key, _ := h.newKey("with-memory", memory.DefaultExpert)
	const text = "We adopted a ginger cat named Barsik"
	h.or.setFacts(text, "The user has a ginger cat named Barsik")
	img := "data:image/png;base64," + base64.StdEncoding.EncodeToString(make([]byte, 30000))
	content := []map[string]any{{"type": "text", "text": text}, {"type": "image_url", "image_url": map[string]any{"url": img}}}
	h.chat(key, "vendor/a", []map[string]any{{"role": "user", "content": content}}, "X-OpenWebUI-Chat-Id", "chat-42")
	h.waitQueued(1)
	h.clk.Advance(1e12) // the chat batch runs after silence
	h.runQueue()
	h.chat(key, "vendor/a", user("tell me about my ginger cat named Barsik"), "X-OpenWebUI-Chat-Id", "chat-42")

	calls := callsOf(t, h, logs.Filter{Chat: "chat-42"}, true)
	chat := byPurpose(calls, logs.PurposeChat) // newest first
	if len(chat) != 2 {
		t.Fatalf("chat calls: %+v", calls)
	}
	if !strings.Contains(chat[0].Request, "Long-term memory") || !strings.Contains(chat[0].Request, "ginger cat named Barsik") {
		t.Fatalf("memory block missing from the request: %.800s", chat[0].Request)
	}
	req := chat[1].Request
	if !strings.Contains(req, text) || !strings.Contains(req, "[image, 40 KB]") || strings.Contains(req, "base64,") {
		t.Fatalf("chat request text: %.500s", req)
	}
	if !strings.Contains(chat[0].Response, `"content":"ok"`) || chat[0].Experts[0] != "general" {
		t.Fatalf("chat call: %+v", chat[0])
	}
	for _, p := range []string{logs.PurposeRecall, logs.PurposeExtract, logs.PurposeUpdate, logs.PurposeFactEmbed} {
		got := byPurpose(calls, p)
		if len(got) == 0 {
			t.Fatalf("no %s call of the chat: %+v", p, calls)
		}
		for _, g := range got {
			if g.KeyName != "with-memory" || g.ChatID != "chat-42" || len(g.Experts) != 1 || g.Experts[0] != "general" || !g.HasText {
				t.Fatalf("%s call attribution: %+v", p, g)
			}
		}
	}
	ext := byPurpose(calls, logs.PurposeExtract)[0]
	if !strings.Contains(ext.Request, text) || !strings.Contains(ext.Response, "Barsik") || ext.CostSource != "estimate" {
		t.Fatalf("extract call: %+v", ext)
	}
	emb := byPurpose(calls, logs.PurposeFactEmbed)[0]
	if !strings.Contains(emb.Response, "vectors ×") || strings.Contains(emb.Response, "embedding\":[") || emb.PromptTokens == 0 {
		t.Fatalf("embedding response kept vectors or lost usage: %+v", emb)
	}

	page := drain(must(c.Get(h.srv.URL + "/ui/logs?chat=chat-42")))
	for _, want := range []string{"Barsik", "fact-embed", "with-memory", "Received"} {
		if !strings.Contains(page, want) {
			t.Fatalf("logs page lacks %q", want)
		}
	}

	// Deleting texts keeps the costs.
	drain(must(c.PostForm(h.srv.URL+"/ui/logs/texts/delete", url.Values{})))
	after := callsOf(t, h, logs.Filter{Chat: "chat-42"}, true)
	if len(after) != len(calls) {
		t.Fatalf("costs lost: %d → %d", len(calls), len(after))
	}
	for _, a := range after {
		if a.HasText {
			t.Fatalf("text kept: %+v", a)
		}
	}
}

// A stream is priced from the usage chunk ProxyLLM asks for, and recorded
// put back together.
func TestCallLogStream(t *testing.T) {
	h := newHarness(t)
	if err := h.app.Calls.SetSettings(context.Background(), true, 7); err != nil {
		t.Fatal(err)
	}
	close(h.or.release)
	resp := h.post("/v1/chat/completions", h.apiKey, map[string]any{"model": "vendor/a", "stream": true, "messages": user("hi")})
	body := drain(resp)
	if !strings.Contains(body, `"usage"`) {
		t.Fatalf("client did not get the usage chunk: %s", body)
	}
	so, _ := h.or.last(t, "chat").Body["stream_options"].(map[string]any)
	if so["include_usage"] != true {
		t.Fatalf("include_usage not asked: %v", h.or.last(t, "chat").Body)
	}
	c := callsOf(t, h, logs.Filter{}, true)[0]
	want := 50*0.00000015 + 2*0.0000006
	if !c.Stream || c.PromptTokens != 50 || c.CompletionTokens != 2 || c.CostSource != "estimate" || math.Abs(c.Cost-want) > 1e-12 {
		t.Fatalf("stream call: %+v", c)
	}
	if !strings.Contains(c.Response, `"content":"onetwo"`) || !strings.Contains(c.Response, `"finish_reason":"stop"`) {
		t.Fatalf("assembled response: %s", c.Response)
	}

	// A client that says include_usage=false is left alone.
	resp = h.post("/v1/chat/completions", h.apiKey, map[string]any{"model": "vendor/a", "stream": true,
		"stream_options": map[string]any{"include_usage": false}, "messages": user("hi")})
	drain(resp)
	so, _ = h.or.last(t, "chat").Body["stream_options"].(map[string]any)
	if so["include_usage"] != false {
		t.Fatalf("client's stream_options changed: %v", so)
	}
}

// The cost summary splits by key, expert and model role.
func TestCostSummary(t *testing.T) {
	h := newHarness(t)
	h.enableMemory("vendor/x", "emb/e")
	key, _ := h.newKey("with-memory", memory.DefaultExpert)
	const text = "remember that I prefer tea over coffee"
	h.or.setFacts(text, "The user prefers tea over coffee")
	h.chat(key, "vendor/a", user(text))
	h.waitQueued(1)
	h.runQueue()
	h.chat(h.apiKey, "vendor/b", user("hello there"))
	h.app.Calls.Wait()

	s, err := h.app.Calls.Summarize(context.Background(), logs.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	row := func(rows []logs.Row, name string) logs.Row {
		for _, r := range rows {
			if r.Name == name {
				return r
			}
		}
		t.Fatalf("no row %q in %+v", name, rows)
		return logs.Row{}
	}
	if r := row(s.ByKey, "test"); r.Calls != 1 || r.Cost != 0.002 {
		t.Fatalf("key test: %+v", r)
	}
	if r := row(s.ByKey, "with-memory"); r.Calls < 4 || r.Cost <= 0.002 {
		t.Fatalf("key with-memory: %+v", r)
	}
	if r := row(s.ByRole, logs.RoleMain); r.Calls != 2 || r.Cost != 0.004 {
		t.Fatalf("main role: %+v", r)
	}
	if row(s.ByRole, logs.RoleEmbedding).Calls == 0 || row(s.ByRole, logs.RoleExtraction).Calls < 2 {
		t.Fatalf("memory roles: %+v", s.ByRole)
	}
	gen := row(s.ByExpert, "general")
	if gen.Calls != row(s.ByRole, logs.RoleEmbedding).Calls+row(s.ByRole, logs.RoleExtraction).Calls {
		t.Fatalf("expert general: %+v, roles %+v", gen, s.ByRole)
	}
	if math.Abs(s.Total.Cost-(row(s.ByKey, "test").Cost+row(s.ByKey, "with-memory").Cost)) > 1e-12 {
		t.Fatalf("total %v does not add up: %+v", s.Total, s.ByKey)
	}

	page := drain(must(uiClient(t, h).Get(h.srv.URL + "/ui/costs")))
	for _, want := range []string{"By API key", "with-memory", "By expert", "extraction", "$0.0040"} {
		if !strings.Contains(page, want) {
			t.Fatalf("costs page lacks %q", want)
		}
	}
}
