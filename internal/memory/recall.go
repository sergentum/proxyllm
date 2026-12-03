package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"proxyllm/internal/logs"
)

func newID() string { return uuid.NewString() }

// queryEmbedTimeout bounds the first attempt to embed a search query.
var queryEmbedTimeout = 7 * time.Second

// jsonUnmarshalLoose is json.Unmarshal that, like Python's strict=False,
// accepts raw control characters (newlines, tabs) inside strings.
func jsonUnmarshalLoose(s string, v any) error {
	err := json.Unmarshal([]byte(s), v)
	if err == nil {
		return nil
	}
	var b strings.Builder
	inStr, esc := false, false
	for _, r := range s {
		switch {
		case esc:
			esc = false
		case inStr && r == '\\':
			esc = true
		case r == '"':
			inStr = !inStr
		case inStr && r == '\n':
			b.WriteString(`\n`)
			continue
		case inStr && r == '\r':
			b.WriteString(`\r`)
			continue
		case inStr && r == '\t':
			b.WriteString(`\t`)
			continue
		}
		b.WriteRune(r)
	}
	return json.Unmarshal([]byte(b.String()), v)
}

// Search finds facts of experts by meaning, best first (the query gets the
// query instruction; stored facts never do).
func (m *Memory) Search(ctx context.Context, experts []string, query string, limit int, minScore float64) ([]Fact, error) {
	s, err := m.loadSettings(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	vec, err := m.embedQuery(ctx, s, query)
	if err != nil {
		return nil, err
	}
	return m.factsNear(ctx, s, experts, vec, limit, minScore)
}

// embedQuery returns the vector of a search query (with the query
// instruction). A chat waits for this call: a slow upstream (OpenRouter
// sometimes routes to a provider that hangs) gets one quick retry instead of
// eating the whole recall budget.
func (m *Memory) embedQuery(ctx context.Context, s Settings, query string) ([]float32, error) {
	if s.EmbedModel == "" {
		return nil, ErrNotConfigured
	}
	input := []string{s.QueryInstruction + strings.ReplaceAll(strings.TrimSpace(query), "\n", " ")}
	first, cancel := context.WithTimeout(ctx, queryEmbedTimeout)
	vecs, err := m.embed(first, s, input)
	cancel()
	if err != nil && ctx.Err() == nil {
		vecs, err = m.embed(ctx, s, input)
	}
	if err != nil {
		return nil, err
	}
	return vecs[0], nil
}

// factsNear returns the facts of experts closest to vec, best first, with
// their scores.
func (m *Memory) factsNear(ctx context.Context, s Settings, experts []string, vec []float32, limit int, minScore float64) ([]Fact, error) {
	near, err := m.nearest(ctx, experts, s.EmbedModel, vec, limit, minScore)
	if err != nil {
		return nil, err
	}
	out := make([]Fact, 0, len(near))
	for _, n := range near {
		f, err := m.Fact(ctx, n.id)
		if err != nil {
			continue
		}
		f.Score = n.score
		out = append(out, f)
	}
	return out, nil
}

// RecallOptions shape the memory block.
type RecallOptions struct {
	// Tools: the client has the memory MCP tools for these experts, so the
	// block tells the model how to correct notes with them.
	Tools bool
}

// Recall returns the text to add to a chat's system prompt for a user
// message in a chat of several experts: one section per expert, in the order
// given, each headed by the expert's name and description, every note with
// its date and short id, so the model can tell the experts apart and refer
// to a note. "" when no expert has anything. An expert that fails is left
// out (the others still come), and the first error is returned with the
// text.
//
// The message is embedded once for all experts, and only when some expert
// has facts left to search (with a vector of the current embedding model and
// not already shown as core or recent): the chat waits for this call.
func (m *Memory) Recall(ctx context.Context, experts []string, query string, o RecallOptions) (string, error) {
	s, err := m.loadSettings(ctx)
	if err != nil {
		return "", err
	}
	var firstErr error
	fail := func(name string, err error) {
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("expert %s: %w", name, err)
		}
	}
	var sections []*recallSection
	var searched []string
	for _, name := range experts {
		sec, err := m.recallBase(ctx, name)
		if err != nil {
			fail(name, err)
			continue
		}
		sections = append(sections, sec)
		if sec.expert.TopK <= 0 || strings.TrimSpace(query) == "" {
			continue
		}
		more, err := m.hasUnshown(ctx, sec.expert.Name, s.EmbedModel, sec.shown)
		if err != nil {
			fail(name, err)
			continue
		}
		if more {
			sec.search = true
			searched = append(searched, sec.expert.Name)
		}
	}
	if len(searched) > 0 {
		vec, err := m.embedQuery(logs.WithExperts(ctx, searched...), s, truncate(query, 2000))
		for _, sec := range sections {
			if !sec.search {
				continue
			}
			if err != nil {
				fail(sec.expert.Name, err)
				continue
			}
			found, err := m.factsNear(ctx, s, []string{sec.expert.Name}, vec, sec.expert.TopK+len(sec.shown), s.MinRelevance)
			fail(sec.expert.Name, err)
			for _, f := range found {
				if !sec.shown[f.ID] && len(sec.relevant) < sec.expert.TopK {
					sec.relevant = append(sec.relevant, f)
				}
			}
		}
	}
	var parts []string
	for _, sec := range sections {
		if text := formatRecall(sec.expert, sec.core, sec.recent, sec.relevant); text != "" {
			parts = append(parts, text)
		}
	}
	if len(parts) == 0 {
		return "", firstErr
	}
	intro := "Long-term memory about the user, kept by separate experts, each with its own notes. A note reads: [date it was stored or last changed] text (id)."
	outro := "Corrections the user states in the chat are picked up by the memory by itself: the expert updates or removes its note. The user can also edit notes in ProxyLLM under Memory → Facts."
	if o.Tools {
		outro = "When the user asks to correct, complete or forget a note, use the memory tools with the note's id: memory-update_fact (new text) or memory-delete_fact; to add a note only when the user explicitly asks to remember something, memory-save_fact with the expert's name. Everything else the user says in the chat is remembered by itself after each message, corrections included: do not save it yourself."
	}
	return intro + "\n\n" + strings.Join(parts, "\n\n") + "\n\n" + outro, firstErr
}

// recallSection is one expert's part of the memory block while it is built.
type recallSection struct {
	expert                 Expert
	core, recent, relevant []Fact
	shown                  map[string]bool // core and recent facts, never repeated as relevant
	search                 bool            // the expert has facts left to search
}

// recallBase reads an expert with its core facts and its newest facts
// (recent_n): the part of its section that needs no search.
func (m *Memory) recallBase(ctx context.Context, expertName string) (*recallSection, error) {
	expert, err := m.Expert(ctx, expertName)
	if err != nil {
		return nil, err
	}
	core, err := m.Facts(ctx, expert.Name, true, expert.CoreMax)
	if err != nil {
		return nil, err
	}
	sec := &recallSection{expert: expert, core: core, shown: map[string]bool{}}
	for _, f := range core {
		sec.shown[f.ID] = true
	}
	if expert.RecentN > 0 {
		latest, err := m.queryFacts(ctx, `WHERE expert = ? AND core = 0 ORDER BY updated DESC, rowid DESC LIMIT ?`, expert.Name, expert.RecentN)
		if err != nil {
			return nil, err
		}
		for _, f := range latest {
			sec.shown[f.ID] = true
			sec.recent = append(sec.recent, f)
		}
	}
	return sec, nil
}

// hasUnshown reports whether an expert has a fact with a vector of model
// that is not in shown, i.e. whether a search could add anything.
func (m *Memory) hasUnshown(ctx context.Context, expert, model string, shown map[string]bool) (bool, error) {
	if model == "" {
		return false, nil
	}
	vecs, err := m.vectors(ctx, expert, model)
	if err != nil {
		return false, err
	}
	for _, v := range vecs {
		if !shown[v.id] {
			return true, nil
		}
	}
	return false, nil
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func formatRecall(e Expert, core, recent, relevant []Fact) string {
	if len(core)+len(recent)+len(relevant) == 0 {
		return ""
	}
	head := "## Expert \"" + e.Name + "\""
	if e.Description != "" {
		head += " — " + e.Description
	}
	parts := []string{head, strings.TrimSpace(e.ChatPrompt)}
	section := func(title string, facts []Fact) {
		if len(facts) == 0 {
			return
		}
		lines := make([]string, len(facts))
		for i, f := range facts {
			lines[i] = "- [" + f.Date() + "] " + f.Text + " (" + ShortID(f.ID) + ")"
		}
		parts = append(parts, title+"\n"+strings.Join(lines, "\n"))
	}
	section("Core facts:", core)
	section("Recent facts:", recent)
	section("May relate to the current message:", relevant)
	return strings.Join(parts, "\n\n")
}

// Remember hands a user message of expert over for extraction: filtered, then
// queued. chatID groups messages of one chat into batches ("" for none);
// context is the assistant message the user replied to. The API key in ctx
// (logs.Attr) is kept with the message, so the extraction calls are charged to
// it. It returns the filter verdict.
func (m *Memory) Remember(ctx context.Context, expertName, text, chatID, context string) (Verdict, error) {
	s, err := m.loadSettings(ctx)
	if err != nil {
		return Verdict{}, err
	}
	expert, err := m.Expert(ctx, expertName)
	if err != nil {
		return Verdict{}, err
	}
	context = TrimContext(context)
	v := Judge(text, expert.MinChars, s.MaxChars, s.MaxCodeShare, context != "")
	now := float64(m.now().UnixNano()) / 1e9
	if chatID != "" {
		if _, err := m.db.ExecContext(ctx, `INSERT INTO memory_chats(expert, chat_id, last_activity) VALUES(?, ?, ?)
			ON CONFLICT(expert, chat_id) DO UPDATE SET last_activity = excluded.last_activity`, expert.Name, chatID, now); err != nil {
			return v, err
		}
	}
	if !v.Store {
		return v, nil
	}
	who := logs.From(ctx)
	_, err = m.db.ExecContext(ctx, `INSERT INTO memory_queue(expert, chat_id, key_id, key_name, text, context, importance, created)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?)`, expert.Name, chatID, who.KeyID, who.KeyName, strings.TrimSpace(text), context, v.Importance, now)
	return v, err
}
