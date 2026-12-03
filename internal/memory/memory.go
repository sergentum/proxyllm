// Package memory is ProxyLLM's optional long-term memory: facts about the
// user extracted from chat messages, kept per expert in memory.db, and added to
// the system prompt of later chats.
//
// The pipeline follows mem0 1.0.11, which memory-svc used: an extraction
// model call turns messages into facts; each fact is embedded and its 5
// nearest stored facts are looked up; an update call decides ADD, UPDATE,
// DELETE or NONE for each; the result is applied in one transaction with a
// history row per change. Model answers are validated with one retry. Log
// records never carry message or fact text.
package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"proxyllm/internal/logs"
	"proxyllm/internal/providers"
)

// Models are the model calls memory needs (providers.Service).
type Models interface {
	ChatJSON(ctx context.Context, model string, messages []providers.Message, o providers.CallOptions) (string, error)
	Embed(ctx context.Context, model string, texts []string, o providers.CallOptions) ([][]float32, error)
}

// ErrFormat means the model answered twice with JSON of the wrong shape; the
// batch is skipped. It never carries content.
var ErrFormat = errors.New("memory model answer stayed invalid after a retry")

// ErrNotConfigured means memory has no extraction or embedding model.
var ErrNotConfigured = errors.New("memory models are not set")

// Options tune the memory engine (tests use them).
type Options struct {
	Tick time.Duration    // how often the worker looks for due batches; default 2 s
	Now  func() time.Time // clock; default time.Now
}

// Memory is the memory engine over memory.db.
type Memory struct {
	db     *sql.DB
	models Models
	log    *slog.Logger
	tick   time.Duration
	now    func() time.Time

	// One extraction or fact change at a time: two concurrent adds could each
	// miss the other's fact and both ADD it.
	writeMu sync.Mutex

	cacheMu     sync.Mutex
	cache       map[string][]vecEntry // expert+model → vectors
	dataVersion int64

	started           time.Time
	formatFailures    atomic.Int64
	transportFailures atomic.Int64
	workerRunning     atomic.Bool

	reembedMu sync.Mutex
	reembed   ReembedStatus
}

// Open opens (creating if needed) memory.db at path; a database without experts
// gets the expert "general".
func Open(path string, models Models, log *slog.Logger, o Options) (*Memory, error) {
	db, err := openDB(path)
	if err != nil {
		return nil, err
	}
	m := &Memory{db: db, models: models, log: log, tick: o.Tick, now: o.Now, cache: map[string][]vecEntry{}, started: time.Now()}
	if m.tick <= 0 {
		m.tick = 2 * time.Second
	}
	if m.now == nil {
		m.now = time.Now
	}
	ctx := context.Background()
	experts, err := m.Experts(ctx)
	if err != nil {
		db.Close()
		return nil, err
	}
	if len(experts) == 0 {
		if err := m.seed(ctx); err != nil {
			db.Close()
			return nil, err
		}
	}
	return m, nil
}

// autoSetupKey marks a memory.db that still waits for its first provider to
// switch memory on with the default models.
const autoSetupKey = "auto_setup"

// seed fills a new memory.db: the starting experts, the default models and
// the mark that lets memory switch itself on once they answer.
func (m *Memory) seed(ctx context.Context) error {
	for _, e := range StartingExperts() {
		if err := m.CreateExpert(ctx, e); err != nil {
			return err
		}
	}
	for name, v := range map[string]string{"extract_model": DefaultExtractModel, "embed_model": DefaultEmbedModel, autoSetupKey: "1"} {
		if _, err := m.db.ExecContext(ctx, `INSERT OR IGNORE INTO memory_settings(name, value) VALUES(?, ?)`, name, v); err != nil {
			return err
		}
	}
	return nil
}

// AutoSetup switches memory on with its current (default) models, once, for
// a fresh install: it runs while the install still has the mark and memory is
// off, and only when both models answer. It reports whether memory was
// switched on. A failed check keeps the mark, so the next provider tries again.
func (m *Memory) AutoSetup(ctx context.Context) (bool, error) {
	var v string
	err := m.db.QueryRowContext(ctx, `SELECT value FROM memory_settings WHERE name = ?`, autoSetupKey).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	s, err := m.loadSettings(ctx)
	if err != nil {
		return false, err
	}
	if s.Enabled {
		return false, m.EndAutoSetup(ctx)
	}
	if err := m.Check(ctx, s); err != nil {
		m.log.Info("memory not switched on with the default models yet", "err", err.Error())
		return false, nil
	}
	s.Enabled = true
	if err := m.SaveSettings(ctx, s); err != nil {
		return false, err
	}
	return true, m.EndAutoSetup(ctx)
}

// Fresh reports whether memory.db is as seeded and memory was not set up yet.
func (m *Memory) Fresh(ctx context.Context) (bool, error) {
	var n int
	err := m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_settings WHERE name = ?`, autoSetupKey).Scan(&n)
	return n > 0, err
}

// EndAutoSetup drops the fresh-install mark: memory was set up by hand.
func (m *Memory) EndAutoSetup(ctx context.Context) error {
	_, err := m.db.ExecContext(ctx, `DELETE FROM memory_settings WHERE name = ?`, autoSetupKey)
	return err
}

// Close closes memory.db.
func (m *Memory) Close() error { return m.db.Close() }

// Settings returns the memory-wide settings.
func (m *Memory) Settings(ctx context.Context) (Settings, error) { return m.loadSettings(ctx) }

// SaveSettings validates and stores the memory-wide settings. Enabling memory
// needs both models.
func (m *Memory) SaveSettings(ctx context.Context, s Settings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	s.ExtractModel, s.EmbedModel = strings.TrimSpace(s.ExtractModel), strings.TrimSpace(s.EmbedModel)
	if s.Enabled && (s.ExtractModel == "" || s.EmbedModel == "") {
		return errors.New("choose the extraction and embedding models before enabling memory")
	}
	return m.storeSettings(ctx, s)
}

// HasSettings reports whether memory settings were ever saved.
func (m *Memory) HasSettings(ctx context.Context) (bool, error) { return m.hasSettings(ctx) }

// Enabled reports whether memory is switched on.
func (m *Memory) Enabled(ctx context.Context) bool {
	s, err := m.loadSettings(ctx)
	return err == nil && s.Enabled
}

func (s Settings) extractOptions() providers.CallOptions {
	return providers.CallOptions{Via: s.ExtractVia, ZDR: s.ZDR}
}

func (s Settings) embedOptions() providers.CallOptions {
	return providers.CallOptions{Via: s.EmbedVia, ZDR: s.ZDR}
}

// --- model answers ---

// stripAnswer removes reasoning blocks and a code fence around a JSON answer.
func stripAnswer(raw string) string {
	s := raw
	for {
		i := strings.Index(s, "<think>")
		if i < 0 {
			break
		}
		j := strings.Index(s[i:], "</think>")
		if j < 0 {
			s = s[:i]
			break
		}
		s = s[:i] + s[i+j+len("</think>"):]
	}
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		s = strings.TrimPrefix(s, "```")
		if nl := strings.IndexByte(s, '\n'); nl >= 0 && !strings.Contains(s[:nl], "{") {
			s = s[nl+1:]
		}
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	}
	return strings.TrimSpace(s)
}

// parseObject reads a JSON object from a model answer, also when it is
// wrapped in text.
func parseObject(raw string) map[string]any {
	s := stripAnswer(raw)
	for _, cand := range []string{s, between(s, "{", "}")} {
		if cand == "" {
			continue
		}
		var v map[string]any
		if err := jsonUnmarshalLoose(cand, &v); err == nil && v != nil {
			return v
		}
	}
	return nil
}

func between(s, open, close string) string {
	i, j := strings.Index(s, open), strings.LastIndex(s, close)
	if i < 0 || j <= i {
		return ""
	}
	return s[i : j+1]
}

// validateFacts checks the extraction answer {"facts": [string, …]}.
func validateFacts(raw string) ([]string, bool) {
	v := parseObject(raw)
	list, ok := v["facts"].([]any)
	if !ok {
		return nil, false
	}
	var facts []string
	for _, item := range list {
		if obj, ok := item.(map[string]any); ok {
			if f, ok := obj["fact"].(string); ok && f != "" {
				item = f
			} else {
				item = obj["text"]
			}
		}
		s, ok := item.(string)
		if !ok {
			return nil, false
		}
		if s = strings.TrimSpace(s); s != "" {
			facts = append(facts, s)
		}
	}
	return facts, true
}

type action struct {
	ID    string
	Text  string
	Event string
}

// validateActions checks the update answer {"memory": [{id, text, event}, …]}.
func validateActions(raw string) ([]action, bool) {
	v := parseObject(raw)
	list, ok := v["memory"].([]any)
	if !ok {
		return nil, false
	}
	var out []action
	for _, item := range list {
		obj, ok := item.(map[string]any)
		if !ok {
			return nil, false
		}
		event := strings.ToUpper(fmt.Sprint(obj["event"]))
		text, ok := obj["text"].(string)
		if !ok || (event != "ADD" && event != "UPDATE" && event != "DELETE" && event != "NONE") {
			return nil, false
		}
		id := ""
		switch x := obj["id"].(type) {
		case string:
			id = x
		case float64:
			id = fmt.Sprint(int64(x))
		}
		if (event == "UPDATE" || event == "DELETE") && id == "" {
			return nil, false
		}
		out = append(out, action{ID: id, Text: text, Event: event})
	}
	return out, true
}

// ask calls the extraction model and validates the answer, retrying once.
func ask[T any](ctx context.Context, m *Memory, s Settings, step string, msgs []providers.Message, validate func(string) (T, bool)) (T, error) {
	var zero T
	for attempt := 1; attempt <= 2; attempt++ {
		raw, err := m.models.ChatJSON(ctx, s.ExtractModel, msgs, s.extractOptions())
		if errors.Is(err, providers.ErrTruncated) {
			// The same input would be cut again: no second attempt.
			m.log.Warn("memory model answer cut at the token limit", "step", step, "max_tokens", providers.MaxJSONTokens)
			break
		}
		if err != nil {
			m.transportFailures.Add(1)
			m.log.Warn("memory model call failed", "step", step, "err", err.Error())
			return zero, err
		}
		if v, ok := validate(raw); ok {
			return v, nil
		}
		m.log.Warn("memory model returned invalid JSON", "step", step, "attempt", attempt)
	}
	m.formatFailures.Add(1)
	return zero, ErrFormat
}

func (m *Memory) embed(ctx context.Context, s Settings, texts []string) ([][]float32, error) {
	vecs, err := m.models.Embed(ctx, s.EmbedModel, texts, s.embedOptions())
	if err != nil {
		m.transportFailures.Add(1)
		m.log.Warn("memory embedding call failed", "err", err.Error())
	}
	return vecs, err
}

// --- the pipeline ---

// Entry is a user message to remember, with the assistant message it replied
// to (context for "the second one", "yes").
type Entry struct {
	Text    string
	Context string
}

// Change is one applied event.
type Change struct {
	Event string // ADD, UPDATE, DELETE
	ID    string
	Text  string
	Old   string
}

// add extracts facts from entries into expert and applies the update decision.
// importance "high" makes added facts core; an UPDATE keeps a fact core.
func (m *Memory) add(ctx context.Context, expertName string, entries []Entry, importance string) ([]Change, error) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	s, err := m.loadSettings(ctx)
	if err != nil {
		return nil, err
	}
	if s.ExtractModel == "" || s.EmbedModel == "" {
		return nil, ErrNotConfigured
	}
	expert, err := m.Expert(ctx, expertName)
	if err != nil {
		return nil, err
	}
	ctx = logs.WithExperts(ctx, expert.Name)

	var input strings.Builder
	input.WriteString("Input:\n")
	input.WriteString("Date: " + m.now().Format("2006-01-02 (Monday)") + "\n")
	for _, e := range entries {
		if e.Context != "" {
			input.WriteString("assistant: " + e.Context + "\n")
		}
		input.WriteString("user: " + e.Text + "\n")
	}
	facts, err := ask(logs.WithPurpose(ctx, logs.PurposeExtract), m, s, "extract", []providers.Message{
		{Role: "system", Content: strings.TrimSpace(expert.ExtractPrompt) + "\n\n" + ExtractFormat},
		{Role: "user", Content: input.String()},
	}, validateFacts)
	if err != nil || len(facts) == 0 {
		return nil, err
	}

	ctx = logs.WithPurpose(ctx, logs.PurposeFactEmbed)
	factVecs, err := m.embed(ctx, s, facts)
	if err != nil {
		return nil, err
	}
	vecOf := map[string][]float32{}
	for i, f := range facts {
		vecOf[f] = factVecs[i]
	}
	// The 5 nearest stored facts of each new fact, without duplicates; their
	// ids become "0", "1", … so the model cannot garble a UUID.
	var old []oldMemory
	tempID := map[string]string{}
	seen := map[string]bool{}
	for _, v := range factVecs {
		near, err := m.nearest(ctx, []string{expert.Name}, s.EmbedModel, v, 5, -1)
		if err != nil {
			return nil, err
		}
		for _, n := range near {
			if seen[n.id] {
				continue
			}
			seen[n.id] = true
			f, err := m.Fact(ctx, n.id)
			if err != nil {
				continue
			}
			tid := fmt.Sprint(len(old))
			tempID[tid] = f.ID
			old = append(old, oldMemory{ID: tid, Text: f.Text})
		}
	}

	actions, err := ask(logs.WithPurpose(ctx, logs.PurposeUpdate), m, s, "update", []providers.Message{
		{Role: "user", Content: buildUpdatePrompt(expert.UpdatePrompt, old, facts)},
	}, validateActions)
	if errors.Is(err, ErrFormat) {
		// The facts themselves are good: keep them unmerged rather than lose
		// them (a later cleanup can merge them).
		actions = addUnmerged(facts, old)
		m.log.Warn("memory update answer unusable; new facts stored without merging", "expert", expert.Name, "facts", len(actions))
	} else if err != nil {
		return nil, err
	}

	// Vectors for texts that are not one of the new facts verbatim.
	var missing []string
	for _, a := range actions {
		if (a.Event == "ADD" || a.Event == "UPDATE") && a.Text != "" && vecOf[a.Text] == nil {
			vecOf[a.Text] = []float32{} // placeholder: asked once
			missing = append(missing, a.Text)
		}
	}
	if len(missing) > 0 {
		vecs, err := m.embed(ctx, s, missing)
		if err != nil {
			return nil, err
		}
		for i, t := range missing {
			vecOf[t] = vecs[i]
		}
	}
	return m.apply(ctx, expert.Name, s.EmbedModel, actions, tempID, vecOf, importance == "high")
}

// addUnmerged turns new facts into ADD actions, leaving out those already
// stored word for word (case and surrounding space aside).
func addUnmerged(facts []string, old []oldMemory) []action {
	stored := map[string]bool{}
	for _, o := range old {
		stored[strings.ToLower(strings.TrimSpace(o.Text))] = true
	}
	var out []action
	for _, f := range facts {
		key := strings.ToLower(strings.TrimSpace(f))
		if stored[key] {
			continue
		}
		stored[key] = true
		out = append(out, action{Event: "ADD", Text: f})
	}
	return out
}

func (m *Memory) apply(ctx context.Context, expert, model string, actions []action, tempID map[string]string, vecOf map[string][]float32, core bool) ([]Change, error) {
	now := m.now()
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var changes []Change
	for _, a := range actions {
		if a.Text == "" {
			continue // mem0 skips entries without text, whatever the event
		}
		switch a.Event {
		case "ADD":
			id := newID()
			if _, err := tx.ExecContext(ctx, `INSERT INTO memory_facts(id, expert, text, core, embedding, embed_model, created, updated)
				VALUES(?, ?, ?, ?, ?, ?, ?, ?)`, id, expert, a.Text, core, encodeVec(vecOf[a.Text]), model, now.Unix(), now.Unix()); err != nil {
				return nil, err
			}
			if err := addHistory(ctx, tx, id, expert, "ADD", "", a.Text, now); err != nil {
				return nil, err
			}
			changes = append(changes, Change{Event: "ADD", ID: id, Text: a.Text})
		case "UPDATE", "DELETE":
			id, ok := tempID[a.ID]
			if !ok {
				m.log.Warn("memory update names an unknown id; skipped", "event", a.Event)
				continue
			}
			var oldText string
			var oldCore bool
			if err := tx.QueryRowContext(ctx, `SELECT text, core FROM memory_facts WHERE id = ?`, id).Scan(&oldText, &oldCore); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return nil, err
			}
			if a.Event == "DELETE" {
				if _, err := tx.ExecContext(ctx, `DELETE FROM memory_facts WHERE id = ?`, id); err != nil {
					return nil, err
				}
				if err := addHistory(ctx, tx, id, expert, "DELETE", oldText, "", now); err != nil {
					return nil, err
				}
				changes = append(changes, Change{Event: "DELETE", ID: id, Text: oldText})
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE memory_facts SET text = ?, core = ?, embedding = ?, embed_model = ?, updated = ? WHERE id = ?`,
				a.Text, oldCore || core, encodeVec(vecOf[a.Text]), model, now.Unix(), id); err != nil {
				return nil, err
			}
			if err := addHistory(ctx, tx, id, expert, "UPDATE", oldText, a.Text, now); err != nil {
				return nil, err
			}
			changes = append(changes, Change{Event: "UPDATE", ID: id, Text: a.Text, Old: oldText})
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	m.dropCache(expert)
	return changes, nil
}

// Save extracts and stores one text in expert now (UI and MCP save_fact): it is
// phrased as a fact and merged with what is stored, like chat messages.
func (m *Memory) Save(ctx context.Context, expert, text string, core bool) ([]Change, error) {
	text = strings.TrimSpace(text)
	if text == "" || len([]rune(text)) > 1500 {
		return nil, errors.New("text must be 1-1500 characters")
	}
	importance := "normal"
	if core {
		importance = "high"
	}
	return m.add(ctx, expert, []Entry{{Text: text}}, importance)
}

// Check calls both memory models once with the given settings: the embedding
// model must return a vector, the extraction model a JSON object. Memory is
// switched on (and kept on when settings change) only when this passes, so
// "on" means "works".
func (m *Memory) Check(ctx context.Context, s Settings) error {
	if s.ExtractModel == "" || s.EmbedModel == "" {
		return errors.New("choose the extraction and the embedding model")
	}
	ctx, cancel := context.WithTimeout(logs.WithPurpose(ctx, logs.PurposeCheck), 60*time.Second)
	defer cancel()
	vecs, err := m.models.Embed(ctx, s.EmbedModel, []string{"memory check"}, s.embedOptions())
	if err != nil {
		return fmt.Errorf("embedding model %s: %w", s.EmbedModel, err)
	}
	if len(vecs) != 1 || len(vecs[0]) == 0 {
		return fmt.Errorf("embedding model %s returned no vector", s.EmbedModel)
	}
	raw, err := m.models.ChatJSON(ctx, s.ExtractModel, []providers.Message{
		{Role: "system", Content: `Reply with only this JSON object: {"ok": true}`},
		{Role: "user", Content: "check"},
	}, s.extractOptions())
	if err != nil {
		return fmt.Errorf("extraction model %s: %w", s.ExtractModel, err)
	}
	var out map[string]any
	if jsonUnmarshalLoose(stripAnswer(raw), &out) != nil {
		return fmt.Errorf("extraction model %s did not answer with JSON", s.ExtractModel)
	}
	return nil
}
