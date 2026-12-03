// Package logs keeps a record of every model call ProxyLLM makes: the
// clients' chat and embedding requests and the memory engine's own calls.
//
// Two tables in logs.db: llm_calls holds what a call cost (time, key, chat,
// purpose, model, tokens, USD) and is always written; llm_call_bodies holds
// what was sent and what came back, written only while the journal is
// switched on (off by default) and deleted after the configured number of
// days. Calls are written by a background goroutine: a caller never waits.
package logs

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// Purposes of a call.
const (
	PurposeChat       = "chat"       // a client's /v1/chat/completions
	PurposeEmbeddings = "embeddings" // a client's /v1/embeddings
	PurposeRecall     = "recall"     // embedding of a chat message to find facts
	PurposeSearch     = "search"     // embedding of a fact search (UI, MCP)
	PurposeExtract    = "extract"    // facts from messages
	PurposeUpdate     = "update"     // merging new facts with stored ones
	PurposeFactEmbed  = "fact-embed" // vectors of new or edited facts
	PurposeReembed    = "reembed"
	PurposeImport     = "import"
	PurposeCheck      = "check" // memory model check
)

// Purposes lists the purposes for filters, in display order.
var Purposes = []string{PurposeChat, PurposeEmbeddings, PurposeRecall, PurposeSearch, PurposeExtract,
	PurposeUpdate, PurposeFactEmbed, PurposeReembed, PurposeImport, PurposeCheck}

// Roles of the models in the cost summary.
const (
	RoleMain       = "main"
	RoleEmbedding  = "embedding"
	RoleExtraction = "extraction"
)

// Endpoints.
const (
	EndpointChat       = "chat"
	EndpointEmbeddings = "embeddings"
)

const (
	// MaxText is the most kept of a request or a response.
	MaxText = 2 << 20
	// DefaultKeepDays is how long texts are kept unless set otherwise.
	DefaultKeepDays = 7
)

// Attr says on whose behalf and why a call is made. It travels in the
// context down to the provider call.
type Attr struct {
	Purpose string
	KeyID   int64
	KeyName string
	ChatID  string
	Experts []string
}

type ctxKey struct{}

// WithCall puts a into ctx.
func WithCall(ctx context.Context, a Attr) context.Context {
	return context.WithValue(ctx, ctxKey{}, a)
}

// From returns the Attr in ctx (zero when none).
func From(ctx context.Context) Attr {
	a, _ := ctx.Value(ctxKey{}).(Attr)
	return a
}

// WithPurpose keeps ctx's Attr with another purpose.
func WithPurpose(ctx context.Context, purpose string) context.Context {
	a := From(ctx)
	a.Purpose = purpose
	return WithCall(ctx, a)
}

// WithExperts keeps ctx's Attr with other experts.
func WithExperts(ctx context.Context, experts ...string) context.Context {
	a := From(ctx)
	a.Experts = experts
	return WithCall(ctx, a)
}

// Call is one model call.
type Call struct {
	ID       int64
	Start    time.Time
	Duration time.Duration
	TTFB     time.Duration // time to the first byte of a stream (0 otherwise)
	Attr
	Endpoint         string
	Model            string // the exposed id
	Provider         string
	Upstream         string // the provider's model id
	Stream           bool
	Status           int // HTTP status; 0 when the provider was not reached
	Error            string
	PromptTokens     int
	CompletionTokens int
	Cost             float64
	CostSource       string // "provider", "estimate" or "" (unknown)
	Request          string // texts: empty unless the journal is on
	Response         string
	HasText          bool // texts are stored (List without texts)
}

// Role is the call's model role in the summary.
func (c Call) Role() string {
	switch {
	case c.Purpose == PurposeChat || c.Purpose == PurposeEmbeddings:
		return RoleMain
	case c.Endpoint == EndpointEmbeddings:
		return RoleEmbedding
	}
	return RoleExtraction
}

// Tokens is prompt plus completion tokens.
func (c Call) Tokens() int { return c.PromptTokens + c.CompletionTokens }

// Failed reports a call that did not succeed.
func (c Call) Failed() bool { return c.Error != "" || c.Status < 200 || c.Status > 299 }

const schema = `
CREATE TABLE IF NOT EXISTS logs_settings (name TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS llm_calls (
	id INTEGER PRIMARY KEY,
	start_ms INTEGER NOT NULL,
	duration_ms INTEGER NOT NULL,
	ttfb_ms INTEGER NOT NULL DEFAULT 0,
	purpose TEXT NOT NULL,
	endpoint TEXT NOT NULL,
	key_id INTEGER NOT NULL DEFAULT 0,
	key_name TEXT NOT NULL DEFAULT '',
	chat_id TEXT NOT NULL DEFAULT '',
	experts TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL,
	provider TEXT NOT NULL DEFAULT '',
	upstream TEXT NOT NULL DEFAULT '',
	stream INTEGER NOT NULL DEFAULT 0,
	status INTEGER NOT NULL DEFAULT 0,
	error TEXT NOT NULL DEFAULT '',
	prompt_tokens INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0,
	cost REAL NOT NULL DEFAULT 0,
	cost_source TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS llm_calls_start ON llm_calls(start_ms);
CREATE INDEX IF NOT EXISTS llm_calls_chat ON llm_calls(chat_id) WHERE chat_id != '';
CREATE TABLE IF NOT EXISTS llm_call_bodies (
	call_id INTEGER PRIMARY KEY,
	start_ms INTEGER NOT NULL,
	request BLOB NOT NULL,
	response BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS llm_call_bodies_start ON llm_call_bodies(start_ms);
`

// Log is the call record.
type Log struct {
	db       *sql.DB
	log      *slog.Logger
	ch       chan Call
	pending  sync.WaitGroup
	enabled  atomic.Bool
	keepDays atomic.Int64
	dropped  atomic.Int64
	stop     chan struct{}
	stopped  chan struct{}
	closing  sync.Once
	now      func() time.Time
}

// Open opens (creating if needed) logs.db and starts the writer.
func Open(path string, log *slog.Logger) (*Log, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply logs schema: %w", err)
	}
	l := &Log{db: db, log: log, ch: make(chan Call, 1000), stop: make(chan struct{}), stopped: make(chan struct{}), now: time.Now}
	l.keepDays.Store(DefaultKeepDays)
	rows, err := db.Query(`SELECT name, value FROM logs_settings`)
	if err != nil {
		db.Close()
		return nil, err
	}
	for rows.Next() {
		var name, value string
		if rows.Scan(&name, &value) != nil {
			continue
		}
		switch name {
		case "enabled":
			l.enabled.Store(value == "1")
		case "keep_days":
			if n, err := strconv.Atoi(value); err == nil {
				l.keepDays.Store(int64(n))
			}
		}
	}
	rows.Close()
	go l.run()
	return l, nil
}

// Close writes what is queued and closes the database.
func (l *Log) Close() error {
	if l == nil {
		return nil
	}
	var err error
	l.closing.Do(func() {
		close(l.stop)
		<-l.stopped
		err = l.db.Close()
	})
	return err
}

// Settings returns whether texts are kept and for how many days.
func (l *Log) Settings() (enabled bool, keepDays int) {
	return l.enabled.Load(), int(l.keepDays.Load())
}

// SetSettings switches the journal (texts) on or off and sets how many days
// texts are kept (0: none are written).
func (l *Log) SetSettings(ctx context.Context, enabled bool, keepDays int) error {
	keepDays = max(0, min(keepDays, 3650))
	on := "0"
	if enabled {
		on = "1"
	}
	for name, value := range map[string]string{"enabled": on, "keep_days": strconv.Itoa(keepDays)} {
		if _, err := l.db.ExecContext(ctx, `INSERT INTO logs_settings(name, value) VALUES(?, ?)
			ON CONFLICT(name) DO UPDATE SET value = excluded.value`, name, value); err != nil {
			return err
		}
	}
	l.enabled.Store(enabled)
	l.keepDays.Store(int64(keepDays))
	return nil
}

// TextsOn reports whether calls' texts are written now; callers skip
// preparing them otherwise.
func (l *Log) TextsOn() bool {
	return l != nil && l.enabled.Load() && l.keepDays.Load() > 0
}

// Record queues c to be written; never blocks. A nil Log records nothing.
func (l *Log) Record(c Call) {
	if l == nil {
		return
	}
	if !l.TextsOn() {
		c.Request, c.Response = "", ""
	}
	c.Request, c.Response = Clip(c.Request), Clip(c.Response)
	l.pending.Add(1)
	select {
	case l.ch <- c:
	default:
		l.pending.Done()
		if n := l.dropped.Add(1); n == 1 || n%100 == 0 {
			l.log.Warn("call log queue full, calls not recorded", "dropped", n)
		}
	}
}

// Wait returns once every queued call is written (for tests).
func (l *Log) Wait() { l.pending.Wait() }

func (l *Log) run() {
	defer close(l.stopped)
	purge := time.NewTicker(time.Hour)
	defer purge.Stop()
	l.purge()
	for {
		select {
		case c := <-l.ch:
			l.write(c)
		case <-purge.C:
			l.purge()
		case <-l.stop:
			for {
				select {
				case c := <-l.ch:
					l.write(c)
				default:
					return
				}
			}
		}
	}
}

func (l *Log) write(c Call) {
	defer l.pending.Done()
	ctx := context.Background()
	res, err := l.db.ExecContext(ctx, `INSERT INTO llm_calls(start_ms, duration_ms, ttfb_ms, purpose, endpoint, key_id, key_name,
		chat_id, experts, model, provider, upstream, stream, status, error, prompt_tokens, completion_tokens, cost, cost_source)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.Start.UnixMilli(), c.Duration.Milliseconds(), c.TTFB.Milliseconds(), c.Purpose, c.Endpoint, c.KeyID, c.KeyName,
		c.ChatID, strings.Join(c.Experts, ","), c.Model, c.Provider, c.Upstream, c.Stream, c.Status, c.Error,
		c.PromptTokens, c.CompletionTokens, c.Cost, c.CostSource)
	if err != nil {
		l.log.Warn("record call", "err", err)
		return
	}
	if c.Request == "" && c.Response == "" {
		return
	}
	id, _ := res.LastInsertId()
	if _, err := l.db.ExecContext(ctx, `INSERT INTO llm_call_bodies(call_id, start_ms, request, response) VALUES(?, ?, ?, ?)`,
		id, c.Start.UnixMilli(), pack(c.Request), pack(c.Response)); err != nil {
		l.log.Warn("record call texts", "err", err)
	}
}

// purge deletes texts older than the kept days.
func (l *Log) purge() {
	days := l.keepDays.Load()
	cutoff := l.now().Add(-time.Duration(days) * 24 * time.Hour).UnixMilli()
	if _, err := l.db.Exec(`DELETE FROM llm_call_bodies WHERE start_ms < ?`, cutoff); err != nil {
		l.log.Warn("purge call texts", "err", err)
	}
}

// Purge deletes texts older than the kept days now.
func (l *Log) Purge() { l.purge() }

// DeleteTexts deletes every stored text; costs stay.
func (l *Log) DeleteTexts(ctx context.Context) error {
	_, err := l.db.ExecContext(ctx, `DELETE FROM llm_call_bodies`)
	return err
}

func pack(s string) []byte {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	_, _ = w.Write([]byte(s))
	_ = w.Close()
	return b.Bytes()
}

func unpack(b []byte) string {
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return ""
	}
	out, _ := io.ReadAll(io.LimitReader(r, 4*MaxText))
	return string(out)
}
