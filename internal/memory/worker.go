package memory

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"proxyllm/internal/logs"
)

// Queue rules (as in memory-svc): messages of one chat of an expert are
// extracted together once BatchSize are queued or the chat has been silent
// for BatchIdleSeconds; a message without a chat id, and any "remember"
// message, is extracted on its own at once. Silence is measured from the
// stored last activity, so a restart neither loses nor re-times anything.

type job struct {
	expert     string
	who        logs.Attr // the API key and chat of the messages
	ids        []int64
	entries    []Entry
	importance string
}

func (m *Memory) nowSec() float64 { return float64(m.now().UnixNano()) / 1e9 }

func (m *Memory) readyJobs(ctx context.Context, s Settings) ([]job, error) {
	now := m.nowSec()
	var jobs []job
	rows, err := m.db.QueryContext(ctx, `SELECT id, expert, chat_id, key_id, key_name, text, context, importance FROM memory_queue
		WHERE (chat_id = '' OR importance = 'high') AND next_try <= ? ORDER BY id`, now)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var j job
		var id int64
		var e Entry
		if err := rows.Scan(&id, &j.expert, &j.who.ChatID, &j.who.KeyID, &j.who.KeyName, &e.Text, &e.Context, &j.importance); err != nil {
			rows.Close()
			return nil, err
		}
		j.ids, j.entries = []int64{id}, []Entry{e}
		jobs = append(jobs, j)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	type chat struct {
		expert, id   string
		count        int
		lastActivity float64
		nextTry      float64
	}
	var chats []chat
	rows, err = m.db.QueryContext(ctx, `SELECT q.expert, q.chat_id, COUNT(*), COALESCE(c.last_activity, MAX(q.created)), MIN(q.next_try)
		FROM memory_queue q LEFT JOIN memory_chats c ON c.expert = q.expert AND c.chat_id = q.chat_id
		WHERE q.chat_id != '' AND q.importance != 'high' GROUP BY q.expert, q.chat_id`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c chat
		if err := rows.Scan(&c.expert, &c.id, &c.count, &c.lastActivity, &c.nextTry); err != nil {
			rows.Close()
			return nil, err
		}
		chats = append(chats, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, c := range chats {
		if c.nextTry > now || (c.count < s.BatchSize && now-c.lastActivity < s.BatchIdleSeconds) {
			continue
		}
		rows, err := m.db.QueryContext(ctx, `SELECT id, key_id, key_name, text, context FROM memory_queue
			WHERE expert = ? AND chat_id = ? AND importance != 'high' ORDER BY id LIMIT 20`, c.expert, c.id)
		if err != nil {
			return nil, err
		}
		j := job{expert: c.expert, importance: "normal", who: logs.Attr{ChatID: c.id}}
		for rows.Next() {
			var id, keyID int64
			var keyName string
			var e Entry
			if err := rows.Scan(&id, &keyID, &keyName, &e.Text, &e.Context); err != nil {
				rows.Close()
				return nil, err
			}
			if j.who.KeyID == 0 {
				j.who.KeyID, j.who.KeyName = keyID, keyName // the batch is charged to its first message's key
			}
			j.ids = append(j.ids, id)
			j.entries = append(j.entries, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, nil
}

func (m *Memory) done(ctx context.Context, ids []int64) error {
	for _, id := range ids {
		if _, err := m.db.ExecContext(ctx, `DELETE FROM memory_queue WHERE id = ?`, id); err != nil {
			return err
		}
	}
	return nil
}

// retryLater backs the items off (30 s, 60 s, 120 s, …) and drops those out
// of attempts; it returns how many were dropped.
func (m *Memory) retryLater(ctx context.Context, ids []int64, maxAttempts int) (int, error) {
	now := m.nowSec()
	dropped := 0
	for _, id := range ids {
		var attempts int
		if err := m.db.QueryRowContext(ctx, `SELECT attempts FROM memory_queue WHERE id = ?`, id).Scan(&attempts); err != nil {
			continue
		}
		attempts++
		if attempts >= maxAttempts {
			if _, err := m.db.ExecContext(ctx, `DELETE FROM memory_queue WHERE id = ?`, id); err != nil {
				return dropped, err
			}
			dropped++
			continue
		}
		next := now + 30*math.Pow(2, float64(attempts-1))
		if _, err := m.db.ExecContext(ctx, `UPDATE memory_queue SET attempts = ?, next_try = ? WHERE id = ?`, attempts, next, id); err != nil {
			return dropped, err
		}
	}
	return dropped, nil
}

// RunOnce runs every batch due now and returns how many ran. Memory switched
// off leaves the queue as it is.
func (m *Memory) RunOnce(ctx context.Context) (int, error) {
	s, err := m.loadSettings(ctx)
	if err != nil || !s.Enabled {
		return 0, err
	}
	jobs, err := m.readyJobs(ctx, s)
	if err != nil {
		return 0, err
	}
	for _, j := range jobs {
		err := m.runJob(ctx, j)
		switch {
		case err == nil:
			_ = m.done(ctx, j.ids)
		case errors.Is(err, ErrFormat):
			_ = m.done(ctx, j.ids)
			m.log.Warn("memory batch skipped: model answer stayed invalid after a retry", "expert", j.expert, "messages", len(j.ids))
		case errors.Is(err, ErrNotFound):
			_ = m.done(ctx, j.ids) // the expert was deleted
		default:
			dropped, _ := m.retryLater(ctx, j.ids, s.MaxAttempts)
			m.log.Warn("memory batch failed, will retry", "expert", j.expert, "err", errType(err), "dropped", dropped, "max_attempts", s.MaxAttempts)
		}
	}
	// Activity rows of chats with nothing queued, silent for a day.
	_, _ = m.db.ExecContext(ctx, `DELETE FROM memory_chats WHERE last_activity < ? AND NOT EXISTS
		(SELECT 1 FROM memory_queue q WHERE q.expert = memory_chats.expert AND q.chat_id = memory_chats.chat_id)`, m.nowSec()-86400)
	return len(jobs), nil
}

func (m *Memory) runJob(ctx context.Context, j job) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic in memory batch: %v", r)
		}
	}()
	jctx, cancel := context.WithTimeout(logs.WithCall(ctx, j.who), 5*time.Minute)
	defer cancel()
	_, err = m.add(jctx, j.expert, j.entries, j.importance)
	return err
}

// Run processes the queue until ctx ends (one goroutine for the process).
func (m *Memory) Run(ctx context.Context) {
	m.workerRunning.Store(true)
	defer m.workerRunning.Store(false)
	t := time.NewTicker(m.tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			func() {
				defer func() {
					if r := recover(); r != nil {
						m.log.Error("memory worker tick panicked", "panic", fmt.Sprint(r))
					}
				}()
				if _, err := m.RunOnce(ctx); err != nil && ctx.Err() == nil {
					m.log.Warn("memory worker tick failed", "err", errType(err))
				}
			}()
		}
	}
}

func errType(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return err.Error() // memory errors are built without content
}

// --- status ---

// QueuedChat is a chat batch waiting for extraction.
type QueuedChat struct {
	Expert       string
	ChatID       string
	Messages     int
	Oldest       time.Time
	LastActivity time.Time
	Attempts     int
	DueIn        time.Duration
}

// Status is what the memory overview shows.
type Status struct {
	Started           time.Time
	WorkerRunning     bool
	FormatFailures    int64 // since start: batches skipped for invalid model answers
	TransportFailures int64 // since start: failed model calls (batches retried)
	Singles           int
	SinglesRetrying   int
	Chats             []QueuedChat
	BatchSize         int
	BatchIdle         time.Duration
	Facts             int
	Stale             int // facts without a vector of the current embedding model
	Reembed           ReembedStatus
}

func secTime(sec float64) time.Time { return time.Unix(0, int64(sec*1e9)) }

// Status reports the queue, failure counters and vectors.
func (m *Memory) Status(ctx context.Context) (Status, error) {
	s, err := m.loadSettings(ctx)
	if err != nil {
		return Status{}, err
	}
	st := Status{Started: m.started, WorkerRunning: m.workerRunning.Load(), FormatFailures: m.formatFailures.Load(),
		TransportFailures: m.transportFailures.Load(), BatchSize: s.BatchSize,
		BatchIdle: time.Duration(s.BatchIdleSeconds * float64(time.Second)), Reembed: m.ReembedStatus()}
	if err := m.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(attempts > 0), 0) FROM memory_queue
		WHERE chat_id = '' OR importance = 'high'`).Scan(&st.Singles, &st.SinglesRetrying); err != nil {
		return st, err
	}
	now := m.nowSec()
	rows, err := m.db.QueryContext(ctx, `SELECT q.expert, q.chat_id, COUNT(*), COALESCE(c.last_activity, MAX(q.created)), MIN(q.next_try),
		MAX(q.attempts), MIN(q.created) FROM memory_queue q LEFT JOIN memory_chats c ON c.expert = q.expert AND c.chat_id = q.chat_id
		WHERE q.chat_id != '' AND q.importance != 'high' GROUP BY q.expert, q.chat_id ORDER BY MIN(q.created)`)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var c QueuedChat
		var last, next, oldest float64
		if err := rows.Scan(&c.Expert, &c.ChatID, &c.Messages, &last, &next, &c.Attempts, &oldest); err != nil {
			return st, err
		}
		due := last + s.BatchIdleSeconds
		if c.Messages >= s.BatchSize {
			due = now
		}
		due = math.Max(due, next)
		c.LastActivity, c.Oldest = secTime(last), secTime(oldest)
		c.DueIn = time.Duration(math.Max(0, due-now) * float64(time.Second))
		st.Chats = append(st.Chats, c)
	}
	if err := rows.Err(); err != nil {
		return st, err
	}
	if err := m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_facts`).Scan(&st.Facts); err != nil {
		return st, err
	}
	st.Stale, err = m.StaleCount(ctx, s.EmbedModel)
	return st, err
}

// --- re-embedding ---

// ReembedStatus is the progress of "Re-embed all".
type ReembedStatus struct {
	Running  bool
	Done     int
	Total    int
	Error    string
	Finished time.Time
}

// ReembedStatus returns the progress of the last re-embedding.
func (m *Memory) ReembedStatus() ReembedStatus {
	m.reembedMu.Lock()
	defer m.reembedMu.Unlock()
	return m.reembed
}

func (m *Memory) setReembed(f func(*ReembedStatus)) {
	m.reembedMu.Lock()
	f(&m.reembed)
	m.reembedMu.Unlock()
}

// StartReembed recomputes every fact's vector with the current embedding
// model in the background (after the model was changed). It returns false
// when one is already running.
func (m *Memory) StartReembed() bool {
	m.reembedMu.Lock()
	if m.reembed.Running {
		m.reembedMu.Unlock()
		return false
	}
	m.reembed = ReembedStatus{Running: true}
	m.reembedMu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		err := m.Reembed(ctx)
		m.setReembed(func(r *ReembedStatus) {
			r.Running, r.Finished = false, time.Now()
			if err != nil {
				r.Error = errType(err)
			}
		})
	}()
	return true
}

// Reembed recomputes every fact's vector with the current embedding model.
func (m *Memory) Reembed(ctx context.Context) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	s, err := m.loadSettings(ctx)
	if err != nil {
		return err
	}
	if s.EmbedModel == "" {
		return ErrNotConfigured
	}
	type item struct{ id, expert, text string }
	rows, err := m.db.QueryContext(ctx, `SELECT id, expert, text FROM memory_facts ORDER BY rowid`)
	if err != nil {
		return err
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.expert, &it.text); err != nil {
			rows.Close()
			return err
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	m.setReembed(func(r *ReembedStatus) { r.Total = len(items) })
	ctx = logs.WithPurpose(ctx, logs.PurposeReembed)
	const batch = 32
	for i := 0; i < len(items); i += batch {
		part := items[i:min(i+batch, len(items))]
		texts := make([]string, len(part))
		for k, it := range part {
			texts[k] = it.text
		}
		vecs, err := m.embed(ctx, s, texts)
		if err != nil {
			return err
		}
		for k, it := range part {
			if _, err := m.db.ExecContext(ctx, `UPDATE memory_facts SET embedding = ?, embed_model = ? WHERE id = ?`,
				encodeVec(vecs[k]), s.EmbedModel, it.id); err != nil {
				return err
			}
		}
		m.setReembed(func(r *ReembedStatus) { r.Done = i + len(part) })
	}
	m.cacheMu.Lock()
	m.cache = map[string][]vecEntry{}
	m.cacheMu.Unlock()
	return nil
}
