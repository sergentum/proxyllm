package memory

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
	"proxyllm/internal/logs"
)

// ErrNotFound is returned for an unknown expert or fact.
var ErrNotFound = errors.New("not found")

// ExpertNameRe is the allowed expert name.
var ExpertNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// DefaultExpert is created when memory.db has no expert.
const DefaultExpert = "general"

const schema = `
CREATE TABLE IF NOT EXISTS memory_settings (name TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS memory_experts (
	name TEXT PRIMARY KEY,
	description TEXT NOT NULL DEFAULT '',
	chat_prompt TEXT NOT NULL,
	extract_prompt TEXT NOT NULL,
	update_prompt TEXT NOT NULL,
	min_chars INTEGER NOT NULL,
	top_k INTEGER NOT NULL,
	core_max INTEGER NOT NULL,
	recent_n INTEGER NOT NULL,
	for_new_keys INTEGER NOT NULL DEFAULT 0,
	created INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS memory_facts (
	id TEXT PRIMARY KEY,
	expert TEXT NOT NULL,
	text TEXT NOT NULL,
	core INTEGER NOT NULL DEFAULT 0,
	embedding BLOB,
	embed_model TEXT NOT NULL DEFAULT '',
	created INTEGER NOT NULL,
	updated INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS memory_facts_expert ON memory_facts(expert, updated);
CREATE TABLE IF NOT EXISTS memory_history (
	id INTEGER PRIMARY KEY,
	fact_id TEXT NOT NULL,
	expert TEXT NOT NULL,
	event TEXT NOT NULL,
	old_text TEXT,
	new_text TEXT,
	at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS memory_history_fact ON memory_history(fact_id);
CREATE TABLE IF NOT EXISTS memory_queue (
	id INTEGER PRIMARY KEY,
	expert TEXT NOT NULL,
	chat_id TEXT NOT NULL DEFAULT '',
	key_id INTEGER NOT NULL DEFAULT 0,
	key_name TEXT NOT NULL DEFAULT '',
	text TEXT NOT NULL,
	context TEXT NOT NULL DEFAULT '',
	importance TEXT NOT NULL,
	created REAL NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 0,
	next_try REAL NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS memory_admin_log (
	id INTEGER PRIMARY KEY,
	at INTEGER NOT NULL,
	key_name TEXT NOT NULL,
	target TEXT NOT NULL,
	before TEXT NOT NULL DEFAULT '',
	after TEXT NOT NULL,
	reverted INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS memory_chats (
	expert TEXT NOT NULL,
	chat_id TEXT NOT NULL,
	last_activity REAL NOT NULL,
	PRIMARY KEY (expert, chat_id)
);
`

func openDB(path string) (*sql.DB, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetConnMaxIdleTime(0)
	if err := upgradeLegacy(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("upgrade memory.db: %w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply memory schema: %w", err)
	}
	// 1.1 had no "for new keys" mark: general gets it, as it was the expert
	// keys were given.
	var hasMark int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('memory_experts') WHERE name = 'for_new_keys'`).Scan(&hasMark); err != nil {
		db.Close()
		return nil, err
	}
	// 1.2 queued messages without the API key that sent them.
	var hasKey int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('memory_queue') WHERE name = 'key_id'`).Scan(&hasKey); err != nil {
		db.Close()
		return nil, err
	}
	if hasKey == 0 {
		for _, q := range []string{`ALTER TABLE memory_queue ADD COLUMN key_id INTEGER NOT NULL DEFAULT 0`,
			`ALTER TABLE memory_queue ADD COLUMN key_name TEXT NOT NULL DEFAULT ''`} {
			if _, err := db.Exec(q); err != nil {
				db.Close()
				return nil, fmt.Errorf("add queue key: %w", err)
			}
		}
	}
	if hasMark == 0 {
		for _, q := range []string{`ALTER TABLE memory_experts ADD COLUMN for_new_keys INTEGER NOT NULL DEFAULT 0`,
			`UPDATE memory_experts SET for_new_keys = 1 WHERE name = 'general'`} {
			if _, err := db.Exec(q); err != nil {
				db.Close()
				return nil, fmt.Errorf("add for_new_keys: %w", err)
			}
		}
	}
	if err := upgradePrompts(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("upgrade expert prompts: %w", err)
	}
	return db, nil
}

// upgradePrompts gives experts whose prompts were never edited the current
// default texts (promptUpgrades). An edited prompt is not touched.
func upgradePrompts(db *sql.DB) error {
	for _, u := range promptUpgrades {
		if _, err := db.Exec(`UPDATE memory_experts SET `+u.column+` = ? WHERE `+u.column+` = ?`, u.current, u.old); err != nil {
			return err
		}
	}
	return nil
}

// --- settings ---

// Settings are the memory-wide settings.
type Settings struct {
	Enabled          bool
	ExtractModel     string  // exposed model id: fact extraction and the update decision
	EmbedModel       string  // exposed model id: embeddings
	ExtractVia       string  // provider (by name, same base URL) whose key the extraction calls use; "" for the model's own
	EmbedVia         string  // the same for embedding calls
	ZDR              bool    // OpenRouter: zero-data-retention providers only
	QueryInstruction string  // put before search queries only (instruction-tuned embedders such as Qwen3)
	MinRelevance     float64 // similarity a fact needs to count as relevant to a message; depends on the embedding model
	BatchSize        int     // chat messages per extraction batch
	BatchIdleSeconds float64 // chat silence before a smaller batch is extracted
	MaxChars         int     // longer messages are not remembered
	MaxCodeShare     float64 // messages with more code than this share are not remembered
	MaxAttempts      int     // extraction attempts on connection failures before a batch is dropped
}

// DefaultSettings are used for anything not stored.
func DefaultSettings() Settings {
	return Settings{ZDR: true, MinRelevance: 0.35, BatchSize: 4, BatchIdleSeconds: 180, MaxChars: 1500, MaxCodeShare: 0.5, MaxAttempts: 5}
}

// Validate checks the numbers against their allowed ranges.
func (s Settings) Validate() error {
	switch {
	case s.BatchSize < 1 || s.BatchSize > 20:
		return errors.New("batch size must be 1-20")
	case s.BatchIdleSeconds < 10 || s.BatchIdleSeconds > 86400:
		return errors.New("batch idle time must be 10-86400 seconds")
	case s.MaxChars < 100 || s.MaxChars > 20000:
		return errors.New("max message length must be 100-20000")
	case s.MaxCodeShare < 0 || s.MaxCodeShare > 1:
		return errors.New("max code share must be 0-1")
	case s.MaxAttempts < 1 || s.MaxAttempts > 20:
		return errors.New("max attempts must be 1-20")
	case s.MinRelevance < 0 || s.MinRelevance > 1:
		return errors.New("min relevance must be 0-1")
	}
	return nil
}

func (m *Memory) loadSettings(ctx context.Context) (Settings, error) {
	s := DefaultSettings()
	rows, err := m.db.QueryContext(ctx, `SELECT name, value FROM memory_settings`)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, v string
		if err := rows.Scan(&name, &v); err != nil {
			return s, err
		}
		b := v == "1"
		i, _ := strconv.Atoi(v)
		f, _ := strconv.ParseFloat(v, 64)
		switch name {
		case "enabled":
			s.Enabled = b
		case "extract_model":
			s.ExtractModel = v
		case "embed_model":
			s.EmbedModel = v
		case "extract_via":
			s.ExtractVia = v
		case "embed_via":
			s.EmbedVia = v
		case "zdr":
			s.ZDR = b
		case "query_instruction":
			s.QueryInstruction = v
		case "min_relevance":
			s.MinRelevance = f
		case "batch_size":
			s.BatchSize = i
		case "batch_idle_seconds":
			s.BatchIdleSeconds = f
		case "max_chars":
			s.MaxChars = i
		case "max_code_share":
			s.MaxCodeShare = f
		case "max_attempts":
			s.MaxAttempts = i
		}
	}
	return s, rows.Err()
}

func (m *Memory) storeSettings(ctx context.Context, s Settings) error {
	b := func(v bool) string {
		if v {
			return "1"
		}
		return "0"
	}
	values := map[string]string{
		"enabled": b(s.Enabled), "extract_model": s.ExtractModel, "embed_model": s.EmbedModel,
		"extract_via": s.ExtractVia, "embed_via": s.EmbedVia, "zdr": b(s.ZDR), "query_instruction": s.QueryInstruction,
		"min_relevance": strconv.FormatFloat(s.MinRelevance, 'f', -1, 64),
		"batch_size":    strconv.Itoa(s.BatchSize), "batch_idle_seconds": strconv.FormatFloat(s.BatchIdleSeconds, 'f', -1, 64),
		"max_chars": strconv.Itoa(s.MaxChars), "max_code_share": strconv.FormatFloat(s.MaxCodeShare, 'f', -1, 64),
		"max_attempts": strconv.Itoa(s.MaxAttempts),
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for k, v := range values {
		if _, err := tx.ExecContext(ctx, `INSERT INTO memory_settings(name, value) VALUES(?, ?)
			ON CONFLICT(name) DO UPDATE SET value = excluded.value`, k, v); err != nil {
			return err
		}
	}
	// 1.0 kept a raw API key here; keys now live with their provider.
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_settings WHERE name = 'api_key'`); err != nil {
		return err
	}
	return tx.Commit()
}

// hasSettings reports whether settings were ever stored.
func (m *Memory) hasSettings(ctx context.Context) (bool, error) {
	var n int
	err := m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_settings`).Scan(&n)
	return n > 0, err
}

// --- experts ---

// Expert is a separate memory with its own prompts and recall numbers.
type Expert struct {
	Name          string
	Description   string
	ChatPrompt    string // put before the remembered facts in the system prompt
	ExtractPrompt string // what to extract (the fixed input and answer format is appended)
	UpdatePrompt  string // how to merge new facts into memory (the fixed format is appended)
	MinChars      int    // shorter messages are not remembered (unless "remember" or a reply in context)
	TopK          int    // relevant facts added to a chat, besides core and recent ones
	CoreMax       int    // core facts added to every chat
	RecentN       int    // newest facts added to every chat
	ForNewKeys    bool   // ticked for API keys created from now on
	Created       time.Time
}

// DefaultExpertValues returns an expert with the English default prompts and
// numbers.
func DefaultExpertValues(name string) Expert {
	return Expert{Name: name, ChatPrompt: DefaultChatPrompt, ExtractPrompt: DefaultExtractPrompt, UpdatePrompt: DefaultUpdatePrompt,
		MinChars: 25, TopK: 5, CoreMax: 20}
}

// Validate checks an expert's fields.
func (b Expert) Validate() error {
	switch {
	case !ExpertNameRe.MatchString(b.Name):
		return errors.New("expert name must be 1-32 characters: a-z, 0-9, _ - (starting with a letter or digit)")
	case strings.TrimSpace(b.ChatPrompt) == "", strings.TrimSpace(b.ExtractPrompt) == "", strings.TrimSpace(b.UpdatePrompt) == "":
		return errors.New("prompts must not be empty (use Reset to default)")
	case b.MinChars < 1 || b.MinChars > 1000:
		return errors.New("min message length must be 1-1000")
	case b.TopK < 0 || b.TopK > 50:
		return errors.New("relevant facts must be 0-50")
	case b.CoreMax < 0 || b.CoreMax > 200:
		return errors.New("core facts must be 0-200")
	case b.RecentN < 0 || b.RecentN > 50:
		return errors.New("recent facts must be 0-50")
	}
	return nil
}

const expertCols = `name, description, chat_prompt, extract_prompt, update_prompt, min_chars, top_k, core_max, recent_n, for_new_keys, created`

func scanExpert(scan func(...any) error) (Expert, error) {
	var b Expert
	var created int64
	err := scan(&b.Name, &b.Description, &b.ChatPrompt, &b.ExtractPrompt, &b.UpdatePrompt, &b.MinChars, &b.TopK,
		&b.CoreMax, &b.RecentN, &b.ForNewKeys, &created)
	if err != nil {
		return b, err
	}
	b.Created = time.Unix(created, 0)
	return b, nil
}

// Experts lists the experts by name.
func (m *Memory) Experts(ctx context.Context) ([]Expert, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT `+expertCols+` FROM memory_experts ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Expert
	for rows.Next() {
		b, err := scanExpert(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// Expert returns one expert.
func (m *Memory) Expert(ctx context.Context, name string) (Expert, error) {
	b, err := scanExpert(m.db.QueryRowContext(ctx, `SELECT `+expertCols+` FROM memory_experts WHERE name = ?`, name).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return b, ErrNotFound
	}
	return b, err
}

// ExpertExists reports whether an expert exists.
func (m *Memory) ExpertExists(ctx context.Context, name string) bool {
	var n int
	_ = m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_experts WHERE name = ?`, name).Scan(&n)
	return n > 0
}

// CreateExpert adds an expert.
func (m *Memory) CreateExpert(ctx context.Context, b Expert) error {
	if err := b.Validate(); err != nil {
		return err
	}
	if m.ExpertExists(ctx, b.Name) {
		return fmt.Errorf("expert %q already exists", b.Name)
	}
	_, err := m.db.ExecContext(ctx, `INSERT INTO memory_experts(`+expertCols+`) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		b.Name, b.Description, b.ChatPrompt, b.ExtractPrompt, b.UpdatePrompt, b.MinChars, b.TopK,
		b.CoreMax, b.RecentN, b.ForNewKeys, time.Now().Unix())
	return err
}

// UpdateExpert replaces an expert's settings (the name stays).
func (m *Memory) UpdateExpert(ctx context.Context, b Expert) error {
	if err := b.Validate(); err != nil {
		return err
	}
	res, err := m.db.ExecContext(ctx, `UPDATE memory_experts SET description = ?, chat_prompt = ?, extract_prompt = ?, update_prompt = ?,
		min_chars = ?, top_k = ?, core_max = ?, recent_n = ?, for_new_keys = ? WHERE name = ?`,
		b.Description, b.ChatPrompt, b.ExtractPrompt, b.UpdatePrompt, b.MinChars, b.TopK, b.CoreMax,
		b.RecentN, b.ForNewKeys, b.Name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteExpert removes an expert with its facts, history and queued messages.
func (m *Memory) DeleteExpert(ctx context.Context, name string) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM memory_experts WHERE name = ?`, `DELETE FROM memory_facts WHERE expert = ?`,
		`DELETE FROM memory_history WHERE expert = ?`, `DELETE FROM memory_queue WHERE expert = ?`,
		`DELETE FROM memory_chats WHERE expert = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, name); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	m.dropCache(name)
	return nil
}

// FactCounts returns the number of facts per expert.
func (m *Memory) FactCounts(ctx context.Context) (map[string]int, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT expert, COUNT(*) FROM memory_facts GROUP BY expert`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var b string
		var n int
		if err := rows.Scan(&b, &n); err != nil {
			return nil, err
		}
		out[b] = n
	}
	return out, rows.Err()
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// --- facts ---

// Fact is one remembered fact.
type Fact struct {
	ID         string
	Expert     string
	Text       string
	Core       bool
	EmbedModel string
	Created    time.Time
	Updated    time.Time
	Score      float64 // similarity, set by searches
}

// Date is when the fact was stored or last changed (YYYY-MM-DD).
func (f Fact) Date() string { return f.Updated.UTC().Format("2006-01-02") }

const factCols = `id, expert, text, core, embed_model, created, updated`

func scanFact(scan func(...any) error) (Fact, error) {
	var f Fact
	var created, updated int64
	err := scan(&f.ID, &f.Expert, &f.Text, &f.Core, &f.EmbedModel, &created, &updated)
	f.Created, f.Updated = time.Unix(created, 0), time.Unix(updated, 0)
	return f, err
}

func (m *Memory) queryFacts(ctx context.Context, q string, args ...any) ([]Fact, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT `+factCols+` FROM memory_facts `+q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Fact
	for rows.Next() {
		f, err := scanFact(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// Facts lists an expert's facts (or only core ones), newest first.
func (m *Memory) Facts(ctx context.Context, expert string, coreOnly bool, limit int) ([]Fact, error) {
	q := `WHERE expert = ?`
	if coreOnly {
		q += ` AND core = 1`
	}
	return m.queryFacts(ctx, q+` ORDER BY updated DESC, rowid DESC LIMIT ?`, expert, limit)
}

// Fact returns one fact.
func (m *Memory) Fact(ctx context.Context, id string) (Fact, error) {
	facts, err := m.queryFacts(ctx, `WHERE id = ?`, id)
	if err != nil {
		return Fact{}, err
	}
	if len(facts) == 0 {
		return Fact{}, ErrNotFound
	}
	return facts[0], nil
}

// ShortIDLen is how many leading characters of a fact id the memory block
// shows; the tools accept such a prefix as well as the full id.
const ShortIDLen = 8

// ShortID is the leading part of a fact id shown in the memory block.
func ShortID(id string) string {
	if len(id) > ShortIDLen {
		return id[:ShortIDLen]
	}
	return id
}

// FindFact finds a fact of one of experts by its id or by the id's first
// ShortIDLen or more characters.
func (m *Memory) FindFact(ctx context.Context, experts []string, ref string) (Fact, error) {
	ref = strings.TrimSpace(ref)
	if len(ref) < ShortIDLen || len(experts) == 0 {
		return Fact{}, ErrNotFound
	}
	q := `WHERE id LIKE ? ESCAPE '\' AND expert IN (?` + strings.Repeat(", ?", len(experts)-1) + `) LIMIT 2`
	args := []any{strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(ref) + "%"}
	for _, e := range experts {
		args = append(args, e)
	}
	facts, err := m.queryFacts(ctx, q, args...)
	switch {
	case err != nil:
		return Fact{}, err
	case len(facts) == 0:
		return Fact{}, ErrNotFound
	case len(facts) > 1:
		return Fact{}, errors.New("several facts start with this id; give the full id")
	}
	return facts[0], nil
}

// EditFact replaces the text of a fact of expert ("" for any expert) as
// given, with a new vector, and records the change.
func (m *Memory) EditFact(ctx context.Context, expert, id, text string) error {
	text = strings.TrimSpace(text)
	if text == "" || len([]rune(text)) > 1500 {
		return errors.New("text must be 1-1500 characters")
	}
	s, err := m.loadSettings(ctx)
	if err != nil {
		return err
	}
	if s.EmbedModel == "" {
		return ErrNotConfigured
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	f, err := m.Fact(ctx, id)
	if err != nil {
		return err
	}
	if expert != "" && f.Expert != expert {
		return ErrNotFound
	}
	if f.Text == text {
		return nil
	}
	vecs, err := m.embed(logs.WithExperts(logs.WithPurpose(ctx, logs.PurposeFactEmbed), f.Expert), s, []string{text})
	if err != nil {
		return err
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := m.now()
	if _, err := tx.ExecContext(ctx, `UPDATE memory_facts SET text = ?, embedding = ?, embed_model = ?, updated = ? WHERE id = ?`,
		text, encodeVec(vecs[0]), s.EmbedModel, now.Unix(), id); err != nil {
		return err
	}
	if err := addHistory(ctx, tx, id, f.Expert, "UPDATE", f.Text, text, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	m.dropCache(f.Expert)
	return nil
}

// HistoryEvent is one change of a fact.
type HistoryEvent struct {
	Event string // ADD, UPDATE, DELETE
	Old   string
	New   string
	At    time.Time
}

// History returns a fact's changes, oldest first, and its expert ("" when the
// fact has no history).
func (m *Memory) History(ctx context.Context, id string) ([]HistoryEvent, string, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT event, COALESCE(old_text, ''), COALESCE(new_text, ''), at, expert
		FROM memory_history WHERE fact_id = ? ORDER BY id`, id)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []HistoryEvent
	var expert string
	for rows.Next() {
		var e HistoryEvent
		var at int64
		if err := rows.Scan(&e.Event, &e.Old, &e.New, &at, &expert); err != nil {
			return nil, "", err
		}
		e.At = time.Unix(at, 0)
		out = append(out, e)
	}
	return out, expert, rows.Err()
}

// DeleteFact removes a fact of expert ("" for any expert) and records it.
func (m *Memory) DeleteFact(ctx context.Context, expert, id string) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	f, err := m.Fact(ctx, id)
	if err != nil {
		return err
	}
	if expert != "" && f.Expert != expert {
		return ErrNotFound
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_facts WHERE id = ?`, id); err != nil {
		return err
	}
	if err := addHistory(ctx, tx, id, f.Expert, "DELETE", f.Text, "", m.now()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	m.dropCache(f.Expert)
	return nil
}

// SetCore marks a fact of expert ("" for any expert) as core or not.
func (m *Memory) SetCore(ctx context.Context, expert, id string, core bool) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	f, err := m.Fact(ctx, id)
	if err != nil {
		return err
	}
	if expert != "" && f.Expert != expert {
		return ErrNotFound
	}
	_, err = m.db.ExecContext(ctx, `UPDATE memory_facts SET core = ? WHERE id = ?`, core, id)
	return err
}

func addHistory(ctx context.Context, tx *sql.Tx, factID, expert, event, oldText, newText string, at time.Time) error {
	null := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO memory_history(fact_id, expert, event, old_text, new_text, at) VALUES(?, ?, ?, ?, ?, ?)`,
		factID, expert, event, null(oldText), null(newText), at.Unix())
	return err
}

// StaleCount is how many facts have no vector from the current embedding
// model (they are listed but not found by search until re-embedded).
func (m *Memory) StaleCount(ctx context.Context, embedModel string) (int, error) {
	var n int
	err := m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_facts WHERE embed_model != ? OR embedding IS NULL`, embedModel).Scan(&n)
	return n, err
}

// --- vectors ---

func encodeVec(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(x))
	}
	return b
}

func decodeVec(b []byte) []float32 {
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v
}

func norm(v []float32) float64 {
	var s float64
	for _, x := range v {
		s += float64(x) * float64(x)
	}
	return math.Sqrt(s)
}

type vecEntry struct {
	id   string
	vec  []float32
	norm float64
}

// vectors returns an expert's vectors from model, cached until the expert changes
// (here or, through SQLite's data_version, in another process such as an
// import).
func (m *Memory) vectors(ctx context.Context, expert, model string) ([]vecEntry, error) {
	var dv int64
	if err := m.db.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&dv); err != nil {
		return nil, err
	}
	m.cacheMu.Lock()
	if dv != m.dataVersion {
		m.cache = map[string][]vecEntry{}
		m.dataVersion = dv
	}
	key := expert + "\x00" + model
	if v, ok := m.cache[key]; ok {
		m.cacheMu.Unlock()
		return v, nil
	}
	m.cacheMu.Unlock()

	rows, err := m.db.QueryContext(ctx, `SELECT id, embedding FROM memory_facts WHERE expert = ? AND embed_model = ? AND embedding IS NOT NULL`, expert, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []vecEntry
	for rows.Next() {
		var id string
		var blob []byte
		if err := rows.Scan(&id, &blob); err != nil {
			return nil, err
		}
		v := decodeVec(blob)
		out = append(out, vecEntry{id: id, vec: v, norm: norm(v)})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	m.cacheMu.Lock()
	m.cache[key] = out
	m.cacheMu.Unlock()
	return out, nil
}

func (m *Memory) dropCache(expert string) {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	for k := range m.cache {
		if strings.HasPrefix(k, expert+"\x00") {
			delete(m.cache, k)
		}
	}
}

type scored struct {
	id    string
	score float64
}

// nearest returns up to limit facts of experts closest to q (cosine >=
// minScore), best first.
func (m *Memory) nearest(ctx context.Context, experts []string, model string, q []float32, limit int, minScore float64) ([]scored, error) {
	qn := norm(q)
	if qn == 0 || limit <= 0 {
		return nil, nil
	}
	var all []scored
	for _, b := range experts {
		vecs, err := m.vectors(ctx, b, model)
		if err != nil {
			return nil, err
		}
		for _, e := range vecs {
			if len(e.vec) != len(q) || e.norm == 0 {
				continue
			}
			var dot float64
			for i, x := range e.vec {
				dot += float64(x) * float64(q[i])
			}
			if s := dot / (e.norm * qn); s >= minScore {
				all = append(all, scored{e.id, s})
			}
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].score > all[j].score })
	if len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

// upgradeLegacy brings a memory.db of ProxyLLM 1.0–1.1 to the current
// schema. Those versions called experts "banks" (table memory_banks, column
// bank) and kept two per-bank columns that are gone: min_relevance (moved to
// the settings in 1.1) and read_banks (an expert is now chosen per API key,
// for reading and writing alike). The old names appear only here.
func upgradeLegacy(db *sql.DB) error {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'memory_banks'`).Scan(&n); err != nil || n == 0 {
		return err
	}
	cols := func(table string) map[string]bool {
		out := map[string]bool{}
		rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
		if err != nil {
			return out
		}
		defer rows.Close()
		for rows.Next() {
			var c string
			if rows.Scan(&c) == nil {
				out[c] = true
			}
		}
		return out
	}
	stmts := []string{}
	if cols("memory_banks")["min_relevance"] {
		stmts = append(stmts, `CREATE TABLE IF NOT EXISTS memory_settings (name TEXT PRIMARY KEY, value TEXT NOT NULL)`,
			`INSERT OR IGNORE INTO memory_settings(name, value)
			SELECT 'min_relevance', CAST(min_relevance AS TEXT) FROM memory_banks WHERE min_relevance > 0
			ORDER BY name = 'general' DESC, name LIMIT 1`,
			`ALTER TABLE memory_banks DROP COLUMN min_relevance`)
	}
	if cols("memory_banks")["read_banks"] {
		stmts = append(stmts, `ALTER TABLE memory_banks DROP COLUMN read_banks`)
	}
	stmts = append(stmts, `DROP INDEX IF EXISTS memory_facts_bank`, `ALTER TABLE memory_banks RENAME TO memory_experts`)
	for _, t := range []string{"memory_facts", "memory_history", "memory_queue", "memory_chats"} {
		if cols(t)["bank"] {
			stmts = append(stmts, `ALTER TABLE `+t+` RENAME COLUMN bank TO expert`)
		}
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range stmts {
		if _, err := tx.Exec(q); err != nil {
			return fmt.Errorf("%s: %w", strings.Fields(q)[0]+" "+strings.Fields(q)[1], err)
		}
	}
	return tx.Commit()
}
