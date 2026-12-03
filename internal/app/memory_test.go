package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"proxyllm/internal/logs"
	"proxyllm/internal/memory"
	"proxyllm/internal/store"
)

const (
	catMsg  = "My ginger cat Barsik is 7 years old, he is lovely"
	catFact = "The user's cat is named Barsik, is 7 years old and is ginger"
)

// systemOf returns the system message the provider received in the last chat.
func systemOf(t *testing.T, f *fakeProvider) string {
	t.Helper()
	msgs := messagesOf(f.last(t, "chat").Body)
	if len(msgs) == 0 || msgs[0]["role"] != "system" {
		return ""
	}
	s, _ := msgs[0]["content"].(string)
	return s
}

func (h *harness) facts(expert string) []memory.Fact {
	h.t.Helper()
	fs, err := h.app.Memory.Facts(context.Background(), expert, false, 100)
	if err != nil {
		h.t.Fatal(err)
	}
	return fs
}

func TestMemoryOffByDefault(t *testing.T) {
	h := newHarness(t)
	key, _ := h.newKey("with-memory", memory.DefaultExpert)
	if code := h.chat(key, "vendor/a", user(catMsg)); code != 200 {
		t.Fatalf("chat %d", code)
	}
	if len(h.or.requests("embed")) != 0 || len(h.or.requests("extract")) != 0 || systemOf(t, h.or) != "" {
		t.Fatal("memory was used while off")
	}
	if st, _ := h.app.Memory.Status(context.Background()); st.Singles != 0 {
		t.Fatal("message queued while memory is off")
	}
	s, err := mcpSession(t, h.srv.URL+"/mcp", key)
	if err != nil {
		t.Fatal(err)
	}
	if names := toolNames(t, s); len(names) != 0 {
		t.Fatalf("memory tools while off: %v", names)
	}
	s.Close()
	page := drain(must(uiClient(t, h).Get(h.srv.URL + "/ui/memory/settings")))
	if !strings.Contains(page, "Memory is off") || !strings.Contains(page, "plain proxy") {
		t.Fatalf("memory page: %s", page)
	}
	// A header naming an expert does nothing while memory is off.
	if code := h.chat(h.apiKey, "vendor/a", user("hi"), "X-Memory-Expert", "nope"); code != 200 {
		t.Fatalf("header while off: %d", code)
	}
}

func TestMemoryEndToEnd(t *testing.T) {
	h := newHarness(t)
	h.enableMemory("vendor/x", "emb/e")
	key, _ := h.newKey("with-memory", memory.DefaultExpert)
	ctx := context.Background()

	// 1. A fact is extracted from a chat message (no chat id: extracted at once).
	h.or.setFacts(catMsg, catFact)
	if code := h.chat(key, "vendor/a", user(catMsg)); code != 200 {
		t.Fatalf("chat %d", code)
	}
	h.waitQueued(1)
	if n := h.runQueue(); n != 1 {
		t.Fatalf("jobs %d", n)
	}
	fs := h.facts("general")
	if len(fs) != 1 || fs[0].Text != catFact || fs[0].Core {
		t.Fatalf("facts %+v", fs)
	}
	catID := fs[0].ID
	ex := h.or.last(t, "extract")
	sys, _ := messagesOf(ex.Body)[0]["content"].(string)
	in, _ := messagesOf(ex.Body)[1]["content"].(string)
	if !strings.HasPrefix(sys, memory.DefaultExtractPrompt) || !strings.HasSuffix(sys, memory.ExtractFormat) || in != "Input:\nDate: "+h.clk.Now().Format("2006-01-02 (Monday)")+"\nuser: "+catMsg+"\n" {
		t.Fatalf("extraction request: system %q… input %q", sys[:40], in)
	}
	// Memory calls carry the ZDR policy; the chat itself does not.
	if p, _ := ex.Body["provider"].(map[string]any); p["zdr"] != true || p["data_collection"] != "deny" {
		t.Fatalf("extraction provider policy %v", ex.Body["provider"])
	}
	if p, _ := h.or.last(t, "embed").Body["provider"].(map[string]any); p["zdr"] != true {
		t.Fatalf("embedding provider policy %v", h.or.last(t, "embed").Body["provider"])
	}
	if h.or.last(t, "chat").Body["provider"] != nil {
		t.Fatal("chat got the memory policy")
	}

	// 2. A later chat gets the fact under its expert's heading and chat
	// prompt, dated, with its short id; the block says how notes are fixed.
	if code := h.chat(key, "vendor/a", []map[string]any{msg("system", "be brief"), msg("user", "my cat Barsik")}); code != 200 {
		t.Fatalf("chat %d", code)
	}
	sys = systemOf(t, h.or)
	cat := h.facts("general")[0]
	if !strings.HasPrefix(sys, "be brief\n\nLong-term memory about the user, kept by separate experts") ||
		!strings.Contains(sys, "## Expert \"general\" — Lasting facts about you") || !strings.Contains(sys, memory.DefaultChatPrompt) ||
		!strings.Contains(sys, "- [2026-11-20] "+catFact+" ("+memory.ShortID(cat.ID)+")") || !strings.Contains(sys, "memory-update_fact") {
		t.Fatalf("system prompt %q", sys)
	}
	if strings.Contains(sys, "Core facts:") {
		t.Fatal("non-core fact listed as core")
	}
	if st, _ := h.app.Memory.Status(ctx); st.Singles != 0 {
		t.Fatal("a message shorter than min_chars was queued")
	}

	// 3. A change updates the same fact; history ADD → UPDATE.
	h.clk.Advance(24 * time.Hour)
	h.or.setFacts("Barsik turned 8 last week, we celebrated", "The user's cat is named Barsik, is 8 years old and is ginger")
	h.chat(key, "vendor/a", user("Barsik turned 8 last week, we celebrated"))
	h.waitQueued(1)
	h.runQueue()
	fs = h.facts("general")
	if len(fs) != 1 || fs[0].ID != catID || !strings.Contains(fs[0].Text, "8 years") || fs[0].Date() != "2026-11-21" {
		t.Fatalf("after update %+v", fs)
	}
	events, _, _ := h.app.Memory.History(ctx, catID)
	if len(events) != 2 || events[0].Event != "ADD" || events[1].Event != "UPDATE" || events[1].Old != catFact {
		t.Fatalf("history %+v", events)
	}

	// 4. "remember" makes a core fact, added to every chat; an update keeps it core.
	h.or.setFacts("remember: I am allergic to peanuts", "The user is allergic to peanuts")
	h.chat(key, "vendor/a", user("remember: I am allergic to peanuts"))
	h.waitQueued(1)
	h.runQueue()
	h.or.setFacts("turns out also to cashews, the doctor says", "The user is allergic to peanuts and cashews")
	h.chat(key, "vendor/a", user("turns out also to cashews, the doctor says"))
	h.waitQueued(1)
	h.runQueue()
	core, _ := h.app.Memory.Facts(ctx, "general", true, 10)
	if len(core) != 1 || core[0].Text != "The user is allergic to peanuts and cashews" {
		t.Fatalf("core %+v", core)
	}
	h.chat(key, "vendor/a", user("what's the weather like on Mars today?"))
	if sys := systemOf(t, h.or); !strings.Contains(sys, "Core facts:\n- [2026-11-21] The user is allergic to peanuts and cashews") || strings.Contains(sys, "Barsik") {
		t.Fatalf("unrelated chat system prompt %q", sys)
	}
	h.waitQueued(1)
	h.runQueue()

	// 5. Open WebUI background tasks are neither enriched nor remembered.
	h.or.reset()
	h.chat(key, "vendor/a", user("### Task: Generate a title for the chat about Barsik"))
	if systemOf(t, h.or) != "" || len(h.or.requests("embed")) != 0 {
		t.Fatal("task prompt used memory")
	}
	// 6. A key without an expert never touches memory.
	h.chat(h.apiKey, "vendor/a", user("my cat Barsik again, a long message"))
	if systemOf(t, h.or) != "" || len(h.or.requests("embed")) != 0 {
		t.Fatal("key without an expert used memory")
	}
	time.Sleep(50 * time.Millisecond)
	if st, _ := h.app.Memory.Status(ctx); st.Singles != 0 {
		t.Fatalf("queued without an expert: %d", st.Singles)
	}
	// Log records carry no fact or message text.
	if logs := h.logs.String(); strings.Contains(logs, "Barsik") || strings.Contains(logs, "peanuts") {
		t.Fatalf("content in logs: %s", logs)
	}
}

func TestMemoryBatchingContextAndRestart(t *testing.T) {
	h := newHarness(t)
	h.enableMemory("vendor/x", "emb/e")
	key, _ := h.newKey("with-memory", memory.DefaultExpert)
	chatID := []string{"X-OpenWebUI-Chat-Id", "chat-7"}
	texts := []string{"I work as a programmer at an expert", "We live in Lisbon since spring", "My daughter Mia goes to school"}
	for i, text := range texts {
		h.chat(key, "vendor/a", user(text), chatID...)
		h.waitQueued(i + 1)
		if n := h.runQueue(); n != 0 {
			t.Fatalf("batch ran at %d messages", i+1)
		}
	}
	// The fourth message is a reply: the assistant message goes with it as context.
	h.chat(key, "vendor/a", []map[string]any{msg("user", "suggest a robot vacuum"),
		msg("assistant", "Here are three: Roborock S8, Dreame L20, Ecovacs X2."), msg("user", "I'll take the second")}, chatID...)
	h.waitQueued(4)
	if n := h.runQueue(); n != 1 {
		t.Fatalf("full batch did not run: %d", n)
	}
	in, _ := messagesOf(h.or.last(t, "extract").Body)[1]["content"].(string)
	for _, want := range append(texts, "assistant: Here are three: Roborock S8, Dreame L20, Ecovacs X2.\nuser: I'll take the second") {
		if !strings.Contains(in, want) {
			t.Fatalf("batch input lacks %q: %q", want, in)
		}
	}
	if strings.Count(in, "user: ") != 4 {
		t.Fatalf("batch input %q", in)
	}

	// A smaller batch waits for silence, which survives a restart.
	h.chat(key, "vendor/a", user("We are planning a trip to Japan in May"), chatID...)
	h.waitQueued(1)
	h.restart()
	h.clk.Advance(170 * time.Second)
	if n := h.runQueue(); n != 0 {
		t.Fatal("batch ran before the idle time")
	}
	h.clk.Advance(20 * time.Second)
	if n := h.runQueue(); n != 1 {
		t.Fatal("silent batch did not run after the restart")
	}
}

func TestMemoryFailures(t *testing.T) {
	h := newHarness(t)
	h.enableMemory("vendor/x", "emb/e")
	ctx := context.Background()
	h.or.setFacts(catMsg, catFact)

	// Invalid JSON twice: the message is skipped and counted.
	h.or.setHook(func(kind string, _ map[string]any) (int, string, bool) {
		return 200, "Sure! Here are the facts: Barsik", kind == "extract"
	})
	if _, err := h.app.Memory.Remember(ctx, "general", catMsg, "", ""); err != nil {
		t.Fatal(err)
	}
	h.runQueue()
	st, _ := h.app.Memory.Status(ctx)
	if st.FormatFailures != 1 || st.Singles != 0 || len(h.or.requests("extract")) != 2 || len(h.facts("general")) != 0 {
		t.Fatalf("after invalid JSON: %+v, %d extract calls", st, len(h.or.requests("extract")))
	}

	// A JSON answer wrapped in a code fence and reasoning is accepted.
	h.or.setHook(func(kind string, _ map[string]any) (int, string, bool) {
		return 200, "<think>hmm</think>\n```json\n{\"facts\": [\"" + catFact + "\"]}\n```", kind == "extract"
	})
	_, _ = h.app.Memory.Remember(ctx, "general", catMsg, "", "")
	h.runQueue()
	if len(h.facts("general")) != 1 {
		t.Fatal("fenced JSON answer rejected")
	}

	// A failed query embedding is retried once, so the chat still gets memory.
	withMemory, _ := h.newKey("with-memory-retry", memory.DefaultExpert)
	failed := false
	h.or.setHook(func(kind string, _ map[string]any) (int, string, bool) {
		if kind == "embed" && !failed {
			failed = true
			return 504, "", true
		}
		return 0, "", false
	})
	h.chat(withMemory, "vendor/a", user("my cat Barsik"))
	if sys := systemOf(t, h.or); !failed || !strings.Contains(sys, catFact) {
		t.Fatalf("recall after one failed embedding: %q", sys)
	}

	// Provider down: retried with back-off, dropped after max_attempts (5).
	h.or.setHook(func(kind string, _ map[string]any) (int, string, bool) { return 500, "", kind == "extract" })
	_, _ = h.app.Memory.Remember(ctx, "general", "We moved to Porto last month, near the river", "", "")
	for attempt := 1; attempt <= 5; attempt++ {
		if n := h.runQueue(); n != 1 {
			t.Fatalf("attempt %d: %d jobs", attempt, n)
		}
		if n := h.runQueue(); n != 0 {
			t.Fatalf("attempt %d retried without back-off", attempt)
		}
		h.clk.Advance(time.Duration(30<<(attempt-1)) * time.Second)
	}
	st, _ = h.app.Memory.Status(ctx)
	if st.Singles != 0 || st.TransportFailures != 6 { // 5 attempts + the failed query embedding above
		t.Fatalf("after outage %+v", st)
	}
	if logs := h.logs.String(); strings.Contains(logs, "Barsik") || strings.Contains(logs, "Porto") {
		t.Fatalf("content in logs: %s", logs)
	}

	// A recall failure leaves the chat working without memory.
	key, _ := h.newKey("with-memory", memory.DefaultExpert)
	h.or.setHook(func(kind string, _ map[string]any) (int, string, bool) { return 500, "", kind == "embed" })
	if code := h.chat(key, "vendor/a", user("tell me about my cat Barsik")); code != 200 {
		t.Fatalf("chat during embedding outage: %d", code)
	}
}

func TestMemoryExperts(t *testing.T) {
	h := newHarness(t)
	h.enableMemory("vendor/x", "emb/e")
	ctx := context.Background()
	psy := memory.DefaultExpertValues("psy")
	psy.ExtractPrompt = "PSY PROMPT: extract feelings"
	if err := h.app.Memory.CreateExpert(ctx, psy); err != nil {
		t.Fatal(err)
	}
	ms, _ := h.app.Memory.Settings(ctx)
	ms.MinRelevance = 0.3 // the fake bag-of-words vectors are less similar than real ones
	_ = h.app.Memory.SaveSettings(ctx, ms)
	both, _ := h.newKey("both", "general", "psy")
	general, _ := h.newKey("general", "general")

	// Each expert decides by its own prompt what of a message is for it:
	// psy keeps the feeling, general the cat; each ignores the other message.
	const anxious = "I often feel anxious before meetings at work"
	const anxiousFact = "The user often feels anxious before work meetings"
	h.or.setHook(func(kind string, body map[string]any) (int, string, bool) {
		if kind != "extract" {
			return 0, "", false
		}
		msgs := messagesOf(body)
		sys, _ := msgs[0]["content"].(string)
		in, _ := msgs[1]["content"].(string)
		facts := []string{}
		switch {
		case strings.HasPrefix(sys, "PSY PROMPT") && strings.Contains(in, "anxious"):
			facts = append(facts, anxiousFact)
		case !strings.HasPrefix(sys, "PSY PROMPT") && strings.Contains(in, "Barsik"):
			facts = append(facts, catFact)
		}
		out, _ := json.Marshal(map[string]any{"facts": facts})
		return 200, string(out), true
	})
	h.chat(both, "vendor/a", user(catMsg))
	h.chat(both, "vendor/a", user(anxious))
	h.waitQueued(4) // two messages, each queued for both experts
	h.runQueue()
	if g, p := h.facts("general"), h.facts("psy"); len(g) != 1 || g[0].Text != catFact || len(p) != 1 || p[0].Text != anxiousFact {
		t.Fatalf("general %+v psy %+v", g, p)
	}
	h.or.setHook(nil)

	// A key with both experts gets a section of each; a key with general
	// only does not see psy.
	h.chat(both, "vendor/a", user("my cat Barsik and work meetings"))
	if sys := systemOf(t, h.or); !strings.Contains(sys, "Barsik") || !strings.Contains(sys, "anxious") {
		t.Fatalf("both recall %q", sys)
	}
	h.chat(general, "vendor/a", user("my cat Barsik and work meetings"))
	if sys := systemOf(t, h.or); strings.Contains(sys, "anxious") || !strings.Contains(sys, "Barsik") {
		t.Fatalf("general recall: %q", sys)
	}
	// The header chooses the experts (a list); an unknown one is an error.
	h.chat(general, "vendor/a", user("work meetings anxious"), "X-Memory-Expert", "psy")
	if sys := systemOf(t, h.or); !strings.Contains(sys, "anxious") || strings.Contains(sys, "Barsik") {
		t.Fatalf("X-Memory-Expert psy: %q", sys)
	}
	h.chat(general, "vendor/a", user("my cat Barsik and work meetings"), "X-Memory-Expert", "general, psy")
	if sys := systemOf(t, h.or); !strings.Contains(sys, "anxious") || !strings.Contains(sys, "Barsik") {
		t.Fatalf("X-Memory-Expert list: %q", sys)
	}
	if code := h.chat(general, "vendor/a", user("hi"), "X-Memory-Expert", "general,nope"); code != 400 {
		t.Fatalf("unknown expert: %d", code)
	}
	// recent_n adds the newest facts even when unrelated.
	g, _ := h.app.Memory.Expert(ctx, "general")
	g.RecentN = 1
	_ = h.app.Memory.UpdateExpert(ctx, g)
	h.chat(general, "vendor/a", user("what's the weather on Mars?"))
	if sys := systemOf(t, h.or); !strings.Contains(sys, "Recent facts:\n- [2026-11-20] "+catFact) {
		t.Fatalf("recent facts: %q", sys)
	}

	// Deleting an expert removes its facts and turns memory off for its keys.
	c := uiClient(t, h)
	page := drain(must(c.PostForm(h.srv.URL+"/ui/memory/experts/psy/delete", url.Values{})))
	if !strings.Contains(page, "type its name") || !h.app.Memory.ExpertExists(ctx, "psy") {
		t.Fatal("expert with facts deleted without confirmation")
	}
	drain(must(c.PostForm(h.srv.URL+"/ui/memory/experts/psy/delete", url.Values{"confirm": {"psy"}})))
	if h.app.Memory.ExpertExists(ctx, "psy") || len(h.facts("psy")) != 0 {
		t.Fatal("expert not deleted")
	}
	keys, _ := h.app.Store.APIKeys(ctx)
	for _, k := range keys {
		if slices.Contains(k.MemoryExperts, "psy") {
			t.Fatal("key still points at the deleted expert")
		}
	}
}

func TestMemoryOwnKeyAndLocalModels(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	// A second entry of the same service, only for its key: its models clash
	// with the first entry's names and are skipped.
	if _, err := h.app.Store.SaveProvider(ctx, store.Provider{Name: "or-memory", Type: store.ProviderOpenRouter, BaseURL: h.or.srv.URL,
		APIKey: "sk-memory-own", Enabled: true}, false); err != nil {
		t.Fatal(err)
	}
	s := memory.DefaultSettings()
	s.Enabled, s.ExtractModel, s.EmbedModel = true, "vendor/x", "emb/e"
	s.ExtractVia, s.EmbedVia = "or-memory", "or-memory"
	if err := h.app.Memory.SaveSettings(ctx, s); err != nil {
		t.Fatal(err)
	}
	key, _ := h.newKey("with-memory", memory.DefaultExpert)
	h.or.setFacts(catMsg, catFact)
	h.chat(key, "vendor/a", user(catMsg))
	h.waitQueued(1)
	h.runQueue()
	for _, r := range h.or.requests("") {
		want := "Bearer sk-memory-own"
		if r.Kind == "chat" {
			want = "Bearer sk-or-real"
		}
		if r.Auth != want {
			t.Fatalf("%s request with %q, want %q", r.Kind, r.Auth, want)
		}
	}

	// Fully local memory: both models on an OpenAI-compatible server without a key.
	ollama := newFakeProvider(t, false, "qwen3:8b")
	ollama.embedModels = []string{"nomic-embed-text"}
	pid, _ := h.app.Store.SaveProvider(ctx, store.Provider{Name: "ollama", Type: store.ProviderOpenAI, BaseURL: ollama.srv.URL, ModelPrefix: "ollama", Enabled: true}, false)
	h.app.Providers.Refresh(ctx, pid)
	s.ExtractModel, s.EmbedModel, s.ExtractVia, s.EmbedVia = "ollama/qwen3:8b", "ollama/nomic-embed-text", "", ""
	_ = h.app.Memory.SaveSettings(ctx, s)
	ollama.setFacts("We have a dog too, a beagle named Rex", "The user has a beagle named Rex")
	_, _ = h.app.Memory.Remember(ctx, "general", "We have a dog too, a beagle named Rex", "", "")
	h.runQueue()
	if fs := h.facts("general"); len(fs) != 2 {
		t.Fatalf("local memory facts %+v", fs)
	}
	for _, r := range ollama.requests("") {
		if r.Auth != "" || r.Body["provider"] != nil {
			t.Fatalf("local %s request: auth %q provider %v", r.Kind, r.Auth, r.Body["provider"])
		}
	}
	if ex := ollama.last(t, "extract"); ex.Body["model"] != "qwen3:8b" {
		t.Fatalf("local extraction model %v", ex.Body["model"])
	}
	// Memory models do not have to be enabled for clients.
	m, _ := h.app.Store.ModelByExposed(ctx, "ollama/qwen3:8b")
	_ = h.app.Store.SetModelEnabled(ctx, m.ID, false)
	_, _ = h.app.Memory.Remember(ctx, "general", "remember that I prefer tea over coffee", "", "")
	h.runQueue()
	if st, _ := h.app.Memory.Status(ctx); st.TransportFailures != 0 {
		t.Fatal("a model disabled for clients broke memory")
	}
}

func TestReembed(t *testing.T) {
	h := newHarness(t)
	h.enableMemory("vendor/x", "emb/e")
	ctx := context.Background()
	h.or.setFacts(catMsg, catFact)
	_, _ = h.app.Memory.Remember(ctx, "general", catMsg, "", "")
	h.runQueue()
	if found, _ := h.app.Memory.Search(ctx, []string{"general"}, "cat Barsik", 5, 0.3); len(found) != 1 {
		t.Fatal("search before the model change")
	}
	c := uiClient(t, h)
	form := url.Values{"extract_model": {"vendor/x"}, "embed_model": {"emb/e2"}, "zdr": {"1"}, "batch_size": {"4"},
		"batch_idle_seconds": {"180"}, "max_chars": {"1500"}, "max_code_share": {"0.5"}, "max_attempts": {"5"}}
	if page := drain(must(c.PostForm(h.srv.URL+"/ui/memory/settings", form))); !strings.Contains(page, "Re-embed all") {
		t.Fatalf("no re-embed hint: %s", page)
	}
	if page := drain(must(c.Get(h.srv.URL + "/ui/memory/settings"))); !strings.Contains(page, "1 of 1 facts have no vector") {
		t.Fatalf("no stale banner: %s", page)
	}
	if found, _ := h.app.Memory.Search(ctx, []string{"general"}, "cat Barsik", 5, 0.3); len(found) != 0 {
		t.Fatal("old vectors compared with the new model")
	}
	drain(must(c.PostForm(h.srv.URL+"/ui/memory/reembed", nil)))
	for i := 0; i < 100 && h.app.Memory.ReembedStatus().Running; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if r := h.app.Memory.ReembedStatus(); r.Running || r.Done != 1 || r.Error != "" {
		t.Fatalf("reembed %+v", r)
	}
	if n, _ := h.app.Memory.StaleCount(ctx, "emb/e2"); n != 0 {
		t.Fatalf("stale after reembed: %d", n)
	}
	if found, _ := h.app.Memory.Search(ctx, []string{"general"}, "cat Barsik", 5, 0.3); len(found) != 1 {
		t.Fatal("search after re-embedding")
	}
}

func callTool[T any](t *testing.T, s *mcp.ClientSession, name string, args map[string]any) T {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil || res.IsError {
		t.Fatalf("%s: %v %+v", name, err, res)
	}
	var out T
	raw, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMemoryTools(t *testing.T) {
	h := newHarness(t)
	h.enableMemory("vendor/x", "emb/e")
	ctx := context.Background()
	_ = h.app.Memory.CreateExpert(ctx, memory.DefaultExpertValues("psy"))
	key, _ := h.newKey("with-memory", "general")
	noTools, noToolsID := h.newKey("expert-no-tools", "general")
	_ = h.app.Store.SetAPIKeyMemory(ctx, noToolsID, []string{"general"}, false)
	h.or.setFacts("I am vegetarian", "The user is vegetarian")
	h.or.setFacts("I sleep badly in winter", "The user sleeps badly in winter")
	if _, err := h.app.Memory.Save(ctx, "psy", "I sleep badly in winter", false); err != nil {
		t.Fatal(err)
	}

	s, err := mcpSession(t, h.srv.URL+"/mcp", key)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	names := toolNames(t, s)
	for _, want := range []string{"memory-list_facts", "memory-search_facts", "memory-save_fact", "memory-delete_fact", "memory-set_core"} {
		if !slices.Contains(names, want) {
			t.Fatalf("tools %v lack %s", names, want)
		}
	}
	saved := callTool[memory.SavedOut](t, s, "memory-save_fact", map[string]any{"text": "I am vegetarian", "core": true})
	if !saved.OK || len(saved.Changes) != 1 || saved.Changes[0].Event != "ADD" {
		t.Fatalf("save %+v", saved)
	}
	list := callTool[memory.FactsOut](t, s, "memory-list_facts", map[string]any{})
	if len(list.Facts) != 1 || list.Facts[0].Text != "The user is vegetarian" || !list.Facts[0].Core || list.Facts[0].Expert != "general" {
		t.Fatalf("list %+v", list)
	}
	found := callTool[memory.FactsOut](t, s, "memory-search_facts", map[string]any{"query": "vegetarian food"})
	if len(found.Facts) != 1 || found.Facts[0].Score == nil {
		t.Fatalf("search %+v", found)
	}
	// A fact of another expert cannot be touched.
	psyFact := h.facts("psy")[0]
	if r := callTool[memory.ResultOut](t, s, "memory-delete_fact", map[string]any{"fact_id": psyFact.ID}); r.OK {
		t.Fatal("deleted a fact of another expert")
	}
	if r := callTool[memory.ResultOut](t, s, "memory-set_core", map[string]any{"fact_id": list.Facts[0].ID, "core": false}); !r.OK {
		t.Fatal("set_core failed")
	}
	if r := callTool[memory.ResultOut](t, s, "memory-delete_fact", map[string]any{"fact_id": list.Facts[0].ID}); !r.OK || len(h.facts("general")) != 0 {
		t.Fatal("delete failed")
	}
	// /mcp/memory serves only the memory tools; a key without the mark gets none.
	one, err := mcpSession(t, h.srv.URL+"/mcp/memory", key)
	if err != nil {
		t.Fatal(err)
	}
	if n := toolNames(t, one); len(n) != 6 {
		t.Fatalf("/mcp/memory tools %v", n)
	}
	one.Close()
	s2, err := mcpSession(t, h.srv.URL+"/mcp", noTools)
	if err != nil {
		t.Fatal(err)
	}
	if n := toolNames(t, s2); len(n) != 0 {
		t.Fatalf("key without the memory mark: %v", n)
	}
	s2.Close()

	// A key with two experts: the tools work on both and name the expert.
	both, _ := h.newKey("both", "general", "psy")
	s3, err := mcpSession(t, h.srv.URL+"/mcp", both)
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	if r := callTool[memory.SavedOut](t, s3, "memory-save_fact", map[string]any{"text": "I am vegetarian"}); r.OK || !strings.Contains(r.Error, "general, psy") {
		t.Fatalf("save without an expert among two: %+v", r)
	}
	if r := callTool[memory.SavedOut](t, s3, "memory-save_fact", map[string]any{"text": "I am vegetarian", "expert": "general"}); !r.OK {
		t.Fatalf("save to general: %+v", r)
	}
	all := callTool[memory.FactsOut](t, s3, "memory-list_facts", map[string]any{})
	experts := map[string]int{}
	for _, f := range all.Facts {
		experts[f.Expert]++
	}
	if experts["general"] != 1 || experts["psy"] != 1 {
		t.Fatalf("list over both experts %+v", all)
	}
	if only := callTool[memory.FactsOut](t, s3, "memory-list_facts", map[string]any{"expert": "psy"}); len(only.Facts) != 1 || only.Facts[0].Expert != "psy" {
		t.Fatalf("list of psy %+v", only)
	}
	if r := callTool[memory.ResultOut](t, s3, "memory-delete_fact", map[string]any{"fact_id": psyFact.ID}); !r.OK {
		t.Fatal("a key with psy cannot delete a psy fact")
	}

	// update_fact takes the short id the memory block shows and replaces the
	// text as given, with history.
	veg := h.facts("general")[0]
	r := callTool[memory.ResultOut](t, s3, "memory-update_fact", map[string]any{"fact_id": memory.ShortID(veg.ID), "text": "The user is vegan since 2025"})
	if !r.OK || r.ID != veg.ID {
		t.Fatalf("update_fact %+v", r)
	}
	if f := h.facts("general"); len(f) != 1 || f[0].Text != "The user is vegan since 2025" {
		t.Fatalf("after update_fact %+v", f)
	}
	if hist, _, _ := h.app.Memory.History(ctx, veg.ID); len(hist) == 0 || hist[len(hist)-1].Event != "UPDATE" || hist[len(hist)-1].Old != "The user is vegetarian" {
		t.Fatalf("history %+v", hist)
	}
	if found := callTool[memory.FactsOut](t, s3, "memory-search_facts", map[string]any{"query": "vegan"}); len(found.Facts) == 0 || found.Facts[0].ID != veg.ID {
		t.Fatalf("search after update %+v", found)
	}
	if r := callTool[memory.ResultOut](t, s3, "memory-update_fact", map[string]any{"fact_id": "1234", "text": "x"}); r.OK {
		t.Fatal("updated by a too short id")
	}
	// A key that does not have the fact's expert cannot touch it.
	_ = h.app.Memory.CreateExpert(ctx, memory.DefaultExpertValues("other"))
	otherKey, _ := h.newKey("other-only", "other")
	s4, err := mcpSession(t, h.srv.URL+"/mcp", otherKey)
	if err != nil {
		t.Fatal(err)
	}
	defer s4.Close()
	if r := callTool[memory.ResultOut](t, s4, "memory-update_fact", map[string]any{"fact_id": veg.ID, "text": "hacked"}); r.OK {
		t.Fatal("updated a fact of another expert")
	}

	// The memory block points a key without the tools at the chat and the UI.
	h.chat(noTools, "vendor/a", user("the user is vegan since 2025, what can I cook"))
	if sys := systemOf(t, h.or); !strings.Contains(sys, "Memory → Facts") || strings.Contains(sys, "memory-update_fact") || !strings.Contains(sys, "("+memory.ShortID(veg.ID)+")") {
		t.Fatalf("block for a key without tools: %q", sys)
	}
}

func TestImportMemsvc(t *testing.T) {
	h := newHarness(t)
	h.enableMemory("vendor/x", "emb/e")
	ctx := context.Background()
	calls := 0
	mux := http.NewServeMux()
	auth := func(hf http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer mem-token" {
				http.Error(w, "no", 401)
				return
			}
			calls++
			w.Header().Set("Content-Type", "application/json")
			hf(w, r)
		}
	}
	mux.HandleFunc("GET /facts", auth(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"id":"7b0e1c3e-0000-4000-8000-000000000001","text":"Пользователя зовут Джон","date":"2026-11-10","core":true},
			{"id":"7b0e1c3e-0000-4000-8000-000000000002","text":"Кота пользователя зовут Барсик, ему 8 лет","date":"2026-11-12","core":false}]`)
	}))
	mux.HandleFunc("GET /settings", auth(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"settings":[{"name":"top_k","value":7},{"name":"min_relevance","value":0.45},{"name":"batch_size","value":3}]}`)
	}))
	mux.HandleFunc("GET /facts/{id}/history", auth(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.PathValue("id"), "2") {
			fmt.Fprint(w, `{"events":[{"event":"ADD","old":null,"new":"Кота пользователя зовут Барсик, ему 7 лет","at":"2026-11-01T09:00:00.123456-08:00"},
				{"event":"UPDATE","old":"Кота пользователя зовут Барсик, ему 7 лет","new":"Кота пользователя зовут Барсик, ему 8 лет","at":"2026-11-12T10:00:00-08:00"}]}`)
			return
		}
		fmt.Fprint(w, `{"events":[{"event":"ADD","old":null,"new":"Пользователя зовут Джон","at":"2026-11-10T08:00:00"}]}`)
	}))
	msvc := httptest.NewServer(mux)
	defer msvc.Close()

	res, err := h.app.ImportMemsvc(ctx, msvc.URL, "mem-token", "general")
	if err != nil {
		t.Fatal(err)
	}
	if res.Facts != 2 || res.Core != 1 || res.History != 3 || res.Settings != 3 {
		t.Fatalf("import %+v", res)
	}
	fs := h.facts("general")
	if len(fs) != 2 || fs[0].ID != "7b0e1c3e-0000-4000-8000-000000000002" || fs[0].Date() != "2026-11-12" || fs[0].Created.UTC().Day() != 1 {
		t.Fatalf("facts %+v", fs)
	}
	b, _ := h.app.Memory.Expert(ctx, "general")
	if b.ExtractPrompt != memory.MemsvcExtractPrompt || b.ChatPrompt != memory.MemsvcChatPrompt || b.TopK != 7 {
		t.Fatalf("expert %+v", b)
	}
	s, _ := h.app.Memory.Settings(ctx)
	if s.BatchSize != 3 || s.MinRelevance != 0.45 || s.QueryInstruction != memory.MemsvcQueryInstruction || !strings.Contains(s.QueryInstruction, "\nQuery: ") {
		t.Fatalf("settings %+v", s)
	}
	if found, _ := h.app.Memory.Search(ctx, []string{"general"}, "Барсик", 5, 0.3); len(found) != 1 {
		t.Fatalf("imported facts not searchable: %+v", found)
	}
	// A second import skips what is there.
	res, err = h.app.ImportMemsvc(ctx, msvc.URL, "mem-token", "general")
	if err != nil || res.Facts != 0 || res.Skipped != 2 {
		t.Fatalf("re-import %+v %v", res, err)
	}
	if _, err := h.app.ImportMemsvc(ctx, msvc.URL, "wrong", "general"); err == nil {
		t.Fatal("import with a wrong token succeeded")
	}
}

func TestMemoryPages(t *testing.T) {
	h := newHarness(t)
	c := uiClient(t, h)
	ctx := context.Background()

	// Enabling with the default models, which this provider does not serve,
	// fails and sends to the settings.
	page := drain(must(c.PostForm(h.srv.URL+"/ui/memory/enable", nil)))
	if !strings.Contains(page, memory.DefaultEmbedModel) || h.app.Memory.Enabled(ctx) {
		t.Fatalf("enable with models the provider lacks: %s", page)
	}
	if !strings.Contains(page, `<option value="emb/e" data-url="`+h.or.srv.URL+`"`) || !strings.Contains(page, `<option value="vendor/x" data-url="`+h.or.srv.URL+`"`) {
		t.Fatalf("model choices missing: %s", page)
	}
	form := url.Values{"extract_model": {"nope/model"}, "embed_model": {"emb/e"}, "zdr": {"1"}, "batch_size": {"4"},
		"batch_idle_seconds": {"180"}, "max_chars": {"1500"}, "max_code_share": {"0.5"}, "max_attempts": {"5"}}
	if page := drain(must(c.PostForm(h.srv.URL+"/ui/memory/settings", form))); !strings.Contains(page, "Unknown model nope/model") {
		t.Fatal("unknown model accepted")
	}
	form.Set("extract_model", "vendor/x")
	form.Set("batch_size", "99")
	if page := drain(must(c.PostForm(h.srv.URL+"/ui/memory/settings", form))); !strings.Contains(page, "batch size must be 1-20") {
		t.Fatal("bad batch size accepted")
	}
	form.Set("batch_size", "4")
	form.Set("min_relevance", "0,4")
	drain(must(c.PostForm(h.srv.URL+"/ui/memory/settings", form)))
	if ms, _ := h.app.Memory.Settings(ctx); ms.MinRelevance != 0.4 {
		t.Fatalf("min relevance %v", ms.MinRelevance)
	}
	page = drain(must(c.PostForm(h.srv.URL+"/ui/memory/enable", nil)))
	if !h.app.Memory.Enabled(ctx) || !strings.Contains(page, "memory is on") || !strings.Contains(page, "Waiting for extraction") {
		t.Fatalf("memory not enabled: %s", page)
	}

	// Experts: create, edit, reset a prompt; the fixed format is shown.
	drain(must(c.PostForm(h.srv.URL+"/ui/memory/experts", url.Values{"name": {"psy"}, "description": {"therapy notes"}})))
	page = drain(must(c.Get(h.srv.URL + "/ui/memory/experts/psy")))
	if !strings.Contains(page, "therapy notes") || !strings.Contains(page, "Answer format: only a JSON object") || !strings.Contains(page, "Do not return anything except the JSON format.") {
		t.Fatalf("expert page: %s", page)
	}
	expertForm := url.Values{"description": {"therapy"}, "chat_prompt": {"MY CHAT PROMPT"}, "extract_prompt": {"MY EXTRACT"}, "update_prompt": {"MY UPDATE"},
		"min_chars": {"10"}, "top_k": {"3"}, "core_max": {"5"}, "recent_n": {"2"}}
	drain(must(c.PostForm(h.srv.URL+"/ui/memory/experts/psy", expertForm)))
	b, _ := h.app.Memory.Expert(ctx, "psy")
	if b.ExtractPrompt != "MY EXTRACT" || b.RecentN != 2 {
		t.Fatalf("expert after save %+v", b)
	}
	expertForm.Set("reset", "extract")
	drain(must(c.PostForm(h.srv.URL+"/ui/memory/experts/psy", expertForm)))
	if b, _ := h.app.Memory.Expert(ctx, "psy"); b.ExtractPrompt != memory.DefaultExtractPrompt || b.ChatPrompt != "MY CHAT PROMPT" {
		t.Fatalf("reset %+v", b)
	}

	// Keys: tick experts and the memory tools.
	drain(must(c.PostForm(fmt.Sprintf("%s/ui/keys/%d/access", h.srv.URL, h.keyID), url.Values{"memory_expert": {"psy", "general"}, "memory_tools": {"1"}})))
	keys, _ := h.app.Store.APIKeys(ctx)
	if !slices.Equal(keys[0].MemoryExperts, []string{"general", "psy"}) || !keys[0].MemoryTools {
		t.Fatalf("key %+v", keys[0])
	}
	if page := drain(must(c.Get(h.srv.URL + "/ui/memory/experts"))); !strings.Contains(page, "test") {
		t.Fatal("experts page does not list the key")
	}

	// Facts: save, list, mark core, history, delete.
	h.or.setFacts("I am vegetarian", "The user is vegetarian")
	page = drain(must(c.PostForm(h.srv.URL+"/ui/memory/facts", url.Values{"expert": {"psy"}, "text": {"I am vegetarian"}})))
	if !strings.Contains(page, "Saved: ADD") || !strings.Contains(page, "The user is vegetarian") {
		t.Fatalf("save fact: %s", page)
	}
	f := h.facts("psy")[0]
	drain(must(c.PostForm(h.srv.URL+"/ui/memory/facts/"+f.ID+"/core", url.Values{"core": {"1"}})))
	if f, _ := h.app.Memory.Fact(ctx, f.ID); !f.Core {
		t.Fatal("not marked core")
	}
	if page := drain(must(c.Get(h.srv.URL + "/ui/memory/facts?expert=psy&q=vegetarian"))); !strings.Contains(page, "1 found") {
		t.Fatalf("search page: %s", page)
	}
	if page := drain(must(c.Get(h.srv.URL + "/ui/memory/facts/" + f.ID))); !strings.Contains(page, "ADD") || !strings.Contains(page, "exists, core") {
		t.Fatalf("history page: %s", page)
	}
	// Edit the text by hand: saved as written, with history.
	page = drain(must(c.PostForm(h.srv.URL+"/ui/memory/facts/"+f.ID+"/edit", url.Values{"text": {"The user is vegetarian, eats fish"}})))
	if g, _ := h.app.Memory.Fact(ctx, f.ID); g.Text != "The user is vegetarian, eats fish" || !g.Core || !strings.Contains(page, "Fact saved") || !strings.Contains(page, memory.ShortID(f.ID)) {
		t.Fatalf("edit fact: %+v %s", g, page)
	}
	drain(must(c.PostForm(h.srv.URL+"/ui/memory/facts/"+f.ID+"/delete", nil)))
	if page := drain(must(c.Get(h.srv.URL + "/ui/memory/facts/" + f.ID))); !strings.Contains(page, "deleted") || !strings.Contains(page, "DELETE") {
		t.Fatalf("deleted fact history: %s", page)
	}

	// Disabling keeps the facts.
	page = drain(must(c.PostForm(h.srv.URL+"/ui/memory/disable", nil)))
	if h.app.Memory.Enabled(ctx) || !strings.Contains(page, "Facts are kept") {
		t.Fatal("disable failed")
	}
}

// TestMinRelevanceMovesToSettings: a 1.0 memory.db kept min relevance per
// expert; it becomes the memory setting (from expert "general").
// A data dir of ProxyLLM 1.1, where experts were called "banks" (table
// memory_banks, columns bank and api_keys.memory_bank) and kept min_relevance
// and read_banks, opens with everything moved over.
func TestUpgradeFromBanks(t *testing.T) {
	h := newHarness(t)
	h.enableMemory("vendor/x", "emb/e")
	ctx := context.Background()
	_, id := h.newKey("owui")
	h.or.setFacts("I am vegetarian", "The user is vegetarian")
	if _, err := h.app.Memory.Save(ctx, "general", "I am vegetarian", false); err != nil {
		t.Fatal(err)
	}
	h.srv.Close()
	h.app.Close()
	exec := func(file string, qs ...string) {
		db, err := sql.Open("sqlite", filepath.Join(h.dir, file))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, q := range qs {
			if _, err := db.Exec(q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
	}
	exec("memory.db",
		`ALTER TABLE memory_experts RENAME TO memory_banks`,
		`ALTER TABLE memory_banks ADD COLUMN min_relevance REAL NOT NULL DEFAULT 0`,
		`ALTER TABLE memory_banks ADD COLUMN read_banks TEXT NOT NULL DEFAULT '[]'`,
		`UPDATE memory_banks SET min_relevance = 0.42 WHERE name = 'general'`,
		`DELETE FROM memory_settings WHERE name = 'min_relevance'`,
		`DROP INDEX memory_facts_expert`,
		`ALTER TABLE memory_facts RENAME COLUMN expert TO bank`,
		`CREATE INDEX memory_facts_bank ON memory_facts(bank, updated)`,
		`ALTER TABLE memory_history RENAME COLUMN expert TO bank`,
		`ALTER TABLE memory_queue RENAME COLUMN expert TO bank`,
		`ALTER TABLE memory_chats RENAME COLUMN expert TO bank`)
	exec("proxyllm.db",
		`ALTER TABLE api_keys ADD COLUMN memory_bank TEXT NOT NULL DEFAULT ''`,
		fmt.Sprintf(`UPDATE api_keys SET memory_bank = 'general' WHERE id = %d`, id),
		`DROP TABLE api_key_experts`)
	h.open()
	if s, _ := h.app.Memory.Settings(ctx); s.MinRelevance != 0.42 {
		t.Fatalf("min relevance %v", s.MinRelevance)
	}
	if f := h.facts("general"); len(f) != 1 || f[0].Text != "The user is vegetarian" {
		t.Fatalf("facts %+v", f)
	}
	keys, _ := h.app.Store.APIKeys(ctx)
	for _, k := range keys {
		if k.ID == id && !slices.Equal(k.MemoryExperts, []string{"general"}) {
			t.Fatalf("key experts %+v", k.MemoryExperts)
		}
	}
	// A second start finds nothing left to move.
	h.restart()
	if f := h.facts("general"); len(f) != 1 {
		t.Fatalf("facts after restart %+v", f)
	}
}

// A fresh install starts with three experts (only general for new keys) and
// the default models, and switches memory on by itself as soon as a saved
// provider serves both models — once; after that memory is set up by hand.
func TestFreshInstallDefaults(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	experts, _ := h.app.Memory.Experts(ctx)
	var names, forNew []string
	for _, e := range experts {
		names = append(names, e.Name)
		if e.ForNewKeys {
			forNew = append(forNew, e.Name)
		}
		if strings.TrimSpace(e.ExtractPrompt) == "" || strings.TrimSpace(e.UpdatePrompt) == "" || strings.TrimSpace(e.ChatPrompt) == "" || e.Description == "" {
			t.Fatalf("expert %s lacks prompts or a description", e.Name)
		}
	}
	if !slices.Equal(names, []string{"finance", "general", "psychology"}) || !slices.Equal(forNew, []string{"general"}) {
		t.Fatalf("experts %v, for new keys %v", names, forNew)
	}
	s, _ := h.app.Memory.Settings(ctx)
	if s.Enabled || s.ExtractModel != memory.DefaultExtractModel || s.EmbedModel != memory.DefaultEmbedModel || !s.ZDR {
		t.Fatalf("settings %+v", s)
	}

	c := uiClient(t, h)
	// A new key gets the experts marked for new keys.
	drain(must(c.PostForm(h.srv.URL+"/ui/keys", url.Values{"name": {"fresh"}})))
	keys, _ := h.app.Store.APIKeys(ctx)
	for _, k := range keys {
		if k.Name == "fresh" && !slices.Equal(k.MemoryExperts, []string{"general"}) {
			t.Fatalf("new key experts %v", k.MemoryExperts)
		}
	}

	// The fake provider serves other model names: point the settings at
	// them (as if they were the defaults), then save the provider.
	s.ExtractModel, s.EmbedModel = "vendor/x", "emb/e"
	if err := h.app.Memory.SaveSettings(ctx, s); err != nil {
		t.Fatal(err)
	}
	ps, _ := h.app.Store.Providers(ctx)
	save := url.Values{"id": {fmt.Sprint(ps[0].ID)}, "type": {ps[0].Type}, "name": {ps[0].Name}, "base_url": {ps[0].BaseURL}, "enabled": {"1"}}
	page := drain(must(c.PostForm(h.srv.URL+"/ui/providers", save)))
	if !h.app.Memory.Enabled(ctx) || !strings.Contains(page, "Memory is on with the default models") {
		t.Fatalf("memory not switched on by itself: %s", page)
	}
	// Once only: switched off by hand, it stays off.
	drain(must(c.PostForm(h.srv.URL+"/ui/memory/disable", nil)))
	drain(must(c.PostForm(h.srv.URL+"/ui/providers", save)))
	if h.app.Memory.Enabled(ctx) {
		t.Fatal("memory switched itself on again")
	}

	// The extraction input carries the date, and the psychology expert's own
	// prompt goes to the model.
	h.enableMemory("vendor/x", "emb/e")
	key, _ := h.newKey("psy", "psychology")
	h.or.setFacts("I have slept really badly all this week", "The user slept badly the whole week")
	h.chat(key, "vendor/a", user("I have slept really badly all this week"))
	h.waitQueued(1)
	h.runQueue()
	ex := h.or.last(t, "extract")
	sys, _ := messagesOf(ex.Body)[0]["content"].(string)
	in, _ := messagesOf(ex.Body)[1]["content"].(string)
	if !strings.HasPrefix(sys, memory.PsychologyExtractPrompt) || !strings.Contains(in, "Date: "+h.clk.Now().Format("2006-01-02")) {
		t.Fatalf("psychology extraction: %q… %q", sys[:60], in)
	}
	if f := h.facts("psychology"); len(f) != 1 {
		t.Fatalf("psychology facts %+v", f)
	}
}

// adminOut mirrors the admin tools' answer.
type adminOut struct {
	OK       bool   `json:"ok"`
	ChangeID int64  `json:"change_id"`
	Message  string `json:"message"`
	Error    string `json:"error"`
}

// The built-in admin MCP server: only for keys with the mark; it edits
// experts and memory settings, refuses models no provider offers, logs every
// change, and the UI reverts them.
func TestAdminTools(t *testing.T) {
	h := newHarness(t)
	h.enableMemory("vendor/x", "emb/e")
	ctx := context.Background()
	plain, _ := h.newKey("plain", "general")
	adminKey, adminID := h.newKey("admin-key", "general")
	if err := h.app.Store.SetAPIKeyAdmin(ctx, adminID, true); err != nil {
		t.Fatal(err)
	}

	// A key without the mark sees no admin tools; /mcp/admin is refused.
	s0, err := mcpSession(t, h.srv.URL+"/mcp", plain)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range toolNames(t, s0) {
		if strings.HasPrefix(n, "admin-") {
			t.Fatalf("plain key sees %s", n)
		}
	}
	s0.Close()
	if resp := h.post("/mcp/admin", plain, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("/mcp/admin for a plain key: %d", resp.StatusCode)
	}

	s, err := mcpSession(t, h.srv.URL+"/mcp/admin", adminKey)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	names := toolNames(t, s)
	for _, want := range []string{"admin-memory_status", "admin-list_models", "admin-get_expert", "admin-create_expert",
		"admin-update_expert", "admin-update_memory_settings", "admin-memory_on", "admin-memory_off"} {
		if !slices.Contains(names, want) {
			t.Fatalf("admin tools %v lack %s", names, want)
		}
	}
	for _, n := range names {
		if strings.Contains(n, "delete") || strings.Contains(n, "key") || strings.Contains(n, "provider") {
			t.Fatalf("admin offers %s", n)
		}
	}

	// Status and the finance expert.
	status := callTool[struct {
		Settings map[string]any
		Experts  []struct {
			Name   string
			UsedBy []string `json:"used_by"`
		}
	}](t, s, "admin-memory_status", map[string]any{})
	if status.Settings["enabled"] != true || len(status.Experts) != 3 {
		t.Fatalf("status %+v", status)
	}
	if fmt.Sprint(status.Settings) == "" || strings.Contains(fmt.Sprint(status.Settings), "sk-") {
		t.Fatal("status leaks a secret")
	}
	fin := callTool[map[string]any](t, s, "admin-get_expert", map[string]any{"name": "finance"})
	if fin["extract_prompt"] != memory.FinanceExtractPrompt {
		t.Fatalf("finance expert %v", fin["name"])
	}

	// "Do not collect finance facts, only high-level advice": the model
	// rewrites the prompt; everything else stays.
	r := callTool[adminOut](t, s, "admin-update_expert", map[string]any{"name": "finance",
		"extract_prompt": "Keep only the user's high-level financial goals and attitudes; no amounts, no transactions."})
	if !r.OK || r.ChangeID == 0 {
		t.Fatalf("update_expert %+v", r)
	}
	if e, _ := h.app.Memory.Expert(ctx, "finance"); !strings.HasPrefix(e.ExtractPrompt, "Keep only") || e.ChatPrompt != memory.FinanceChatPrompt {
		t.Fatalf("finance after update %+v", e)
	}
	editID := r.ChangeID

	// A model no provider offers is refused, nothing changes.
	if r := callTool[adminOut](t, s, "admin-update_memory_settings", map[string]any{"embed_model": "nowhere/embed"}); r.OK || !strings.Contains(r.Error, "not saved") {
		t.Fatalf("unknown model accepted %+v", r)
	}
	if st, _ := h.app.Memory.Settings(ctx); st.EmbedModel != "emb/e" || !st.Enabled {
		t.Fatalf("settings changed by a refused call %+v", st)
	}
	if r := callTool[adminOut](t, s, "admin-update_memory_settings", map[string]any{"min_relevance": 0.5}); !r.OK {
		t.Fatalf("min relevance %+v", r)
	}
	if r := callTool[adminOut](t, s, "admin-update_memory_settings", map[string]any{"batch_size": 99}); r.OK {
		t.Fatal("batch size 99 accepted")
	}
	models := callTool[struct{ Models []memory.AdminModel }](t, s, "admin-list_models", map[string]any{"kind": "embedding"})
	if len(models.Models) == 0 || !slices.ContainsFunc(models.Models, func(m memory.AdminModel) bool { return m.ID == "emb/e" }) {
		t.Fatalf("embedding models %+v", models)
	}

	// Create an expert; switch memory off.
	if r := callTool[adminOut](t, s, "admin-create_expert", map[string]any{"name": "car", "description": "the user's car"}); !r.OK {
		t.Fatalf("create %+v", r)
	}
	createID := int64(0)
	off := callTool[adminOut](t, s, "admin-memory_off", map[string]any{})
	if !off.OK || h.app.Memory.Enabled(ctx) {
		t.Fatalf("memory_off %+v", off)
	}

	// The UI lists the changes with the key and reverts them.
	c := uiClient(t, h)
	page := drain(must(c.Get(h.srv.URL + "/ui/memory/settings")))
	if !strings.Contains(page, "Changes made by the model") || !strings.Contains(page, "admin-key") || !strings.Contains(page, "expert:finance") ||
		!strings.Contains(page, "ExtractPrompt") {
		t.Fatalf("change log not shown: %s", page)
	}
	changes, _ := h.app.Memory.AdminChanges(ctx, 50)
	for _, ch := range changes {
		if ch.Target == "expert:car" {
			createID = ch.ID
		}
	}
	for _, id := range []int64{off.ChangeID, editID, createID} {
		drain(must(c.PostForm(fmt.Sprintf("%s/ui/memory/changes/%d/revert", h.srv.URL, id), nil)))
	}
	if !h.app.Memory.Enabled(ctx) {
		t.Fatal("memory_off not reverted")
	}
	if e, _ := h.app.Memory.Expert(ctx, "finance"); e.ExtractPrompt != memory.FinanceExtractPrompt {
		t.Fatal("finance prompt not reverted")
	}
	if h.app.Memory.ExpertExists(ctx, "car") {
		t.Fatal("created expert not reverted")
	}
	if page := drain(must(c.PostForm(fmt.Sprintf("%s/ui/memory/changes/%d/revert", h.srv.URL, editID), nil))); !strings.Contains(page, "already reverted") {
		t.Fatal("reverted twice")
	}

	// An external MCP server cannot take the name.
	if _, err := h.app.Store.SaveMCPServer(ctx, store.MCPServer{Name: "admin", URL: "http://x/mcp", Enabled: true}); err == nil {
		t.Fatal("external server named admin")
	}
}

// A chat's message is embedded once for all of a key's experts, and not at
// all while no expert has a fact left to search (none yet, or every fact
// already in the block as core or recent).
func TestRecallEmbedsOnce(t *testing.T) {
	h := newHarness(t)
	h.enableMemory("vendor/x", "emb/e")
	ctx := context.Background()
	if err := h.app.Memory.CreateExpert(ctx, memory.DefaultExpertValues("psy")); err != nil {
		t.Fatal(err)
	}
	ms, _ := h.app.Memory.Settings(ctx)
	ms.MinRelevance = 0.3 // the fake bag-of-words vectors are less similar than real ones
	_ = h.app.Memory.SaveSettings(ctx, ms)
	both, _ := h.newKey("both", "general", "psy")
	const question = "my cat Barsik and work meetings"

	// Empty memory: no embedding, no memory block.
	h.chat(both, "vendor/a", user(question), "X-OpenWebUI-Chat-Id", "c1")
	if n := len(h.or.requests("embed")); n != 0 || systemOf(t, h.or) != "" {
		t.Fatalf("empty memory: %d embeddings, system %q", n, systemOf(t, h.or))
	}

	// A fact in each expert: one embedding finds both.
	const anxious = "I often feel anxious before meetings at work"
	const anxiousFact = "The user often feels anxious before work meetings"
	h.or.setFacts(catMsg, catFact)
	h.or.setFacts(anxious, anxiousFact)
	_, _ = h.app.Memory.Remember(ctx, "general", catMsg, "", "")
	_, _ = h.app.Memory.Remember(ctx, "psy", anxious, "", "")
	h.runQueue()
	if len(h.facts("general")) != 1 || len(h.facts("psy")) != 1 {
		t.Fatalf("facts general %+v psy %+v", h.facts("general"), h.facts("psy"))
	}
	h.or.reset()
	h.chat(both, "vendor/a", user(question), "X-OpenWebUI-Chat-Id", "c2")
	if sys := systemOf(t, h.or); !strings.Contains(sys, catFact) || !strings.Contains(sys, anxiousFact) {
		t.Fatalf("recall: %q", sys)
	}
	if n := len(h.or.requests("embed")); n != 1 {
		t.Fatalf("%d query embeddings for two experts", n)
	}
	recall := byPurpose(callsOf(t, h, logs.Filter{Chat: "c2"}, false), logs.PurposeRecall)
	if len(recall) != 1 || !slices.Equal(recall[0].Experts, []string{"general", "psy"}) {
		t.Fatalf("recall calls: %+v", recall)
	}

	// Every fact already shown as recent: nothing left to search.
	for _, name := range []string{"general", "psy"} {
		e, _ := h.app.Memory.Expert(ctx, name)
		e.RecentN = 5
		_ = h.app.Memory.UpdateExpert(ctx, e)
	}
	h.or.reset()
	h.chat(both, "vendor/a", user(question), "X-OpenWebUI-Chat-Id", "c3")
	if sys := systemOf(t, h.or); !strings.Contains(sys, catFact) || !strings.Contains(sys, anxiousFact) {
		t.Fatalf("recent recall: %q", sys)
	}
	if n := len(h.or.requests("embed")); n != 0 {
		t.Fatalf("%d embeddings with every fact shown", n)
	}
}

// An update answer cut at the token limit is not asked again (it would be cut
// again), and an unusable update answer keeps the new facts unmerged instead
// of dropping the batch.
func TestMemoryUpdateCutOrInvalid(t *testing.T) {
	h := newHarness(t)
	h.enableMemory("vendor/x", "emb/e")
	ctx := context.Background()
	h.or.setFacts(catMsg, catFact)
	const dogMsg = "We also have a dog called Rex, a calm old beagle"
	const dogFact = "The user has a dog called Rex, a calm old beagle"
	h.or.setFacts(dogMsg, dogFact)

	h.or.setHook(func(kind string, _ map[string]any) (int, string, bool) {
		return 200, cutMark + `{"memory": [{"id": "0", "text": "The user`, kind == "update"
	})
	_, _ = h.app.Memory.Remember(ctx, "general", catMsg, "", "")
	h.runQueue()
	if n := len(h.or.requests("update")); n != 1 {
		t.Fatalf("%d update calls for a cut answer", n)
	}
	if mt := h.or.last(t, "update").Body["max_tokens"]; mt != float64(8000) {
		t.Fatalf("max_tokens %v", mt)
	}
	if fs := h.facts("general"); len(fs) != 1 || fs[0].Text != catFact {
		t.Fatalf("facts after a cut answer: %+v", fs)
	}

	// Invalid JSON twice: asked twice, then stored unmerged; a fact already
	// stored word for word is not added again.
	h.or.reset()
	h.or.setFacts(dogMsg, dogFact, catFact)
	h.or.setHook(func(kind string, _ map[string]any) (int, string, bool) {
		return 200, "Sure! Here is what I would change", kind == "update"
	})
	_, _ = h.app.Memory.Remember(ctx, "general", dogMsg, "", "")
	h.runQueue()
	if n := len(h.or.requests("update")); n != 2 {
		t.Fatalf("%d update calls for invalid answers", n)
	}
	fs := h.facts("general")
	if len(fs) != 2 {
		t.Fatalf("facts after invalid answers: %+v", fs)
	}
	if st, _ := h.app.Memory.Status(ctx); st.Singles != 0 {
		t.Fatalf("queue after unusable update answers: %+v", st)
	}
	if logs := h.logs.String(); !strings.Contains(logs, "stored without merging") || !strings.Contains(logs, "cut at the token limit") {
		t.Fatalf("logs: %s", logs)
	}
}
