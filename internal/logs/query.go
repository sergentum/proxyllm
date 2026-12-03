package logs

import (
	"context"
	"database/sql"
	"sort"
	"strings"
	"time"
)

// Filter selects calls; zero values select everything.
type Filter struct {
	Chat       string
	Key        string // a key name; "-" for calls without a key (system)
	Purpose    string
	Model      string
	Since      time.Time
	ErrorsOnly bool
	Before     int64 // calls with a smaller id (paging)
	Limit      int
}

func (f Filter) where() (string, []any) {
	var conds []string
	var args []any
	add := func(cond string, arg any) {
		conds = append(conds, cond)
		args = append(args, arg)
	}
	if f.Chat != "" {
		add("c.chat_id = ?", f.Chat)
	}
	switch f.Key {
	case "":
	case "-":
		conds = append(conds, "c.key_id = 0")
	default:
		add("c.key_name = ?", f.Key)
	}
	if f.Purpose != "" {
		add("c.purpose = ?", f.Purpose)
	}
	if f.Model != "" {
		add("c.model = ?", f.Model)
	}
	if !f.Since.IsZero() {
		add("c.start_ms >= ?", f.Since.UnixMilli())
	}
	if f.ErrorsOnly {
		conds = append(conds, "(c.error != '' OR c.status < 200 OR c.status > 299)")
	}
	if f.Before > 0 {
		add("c.id < ?", f.Before)
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

const callCols = `c.id, c.start_ms, c.duration_ms, c.ttfb_ms, c.purpose, c.endpoint, c.key_id, c.key_name, c.chat_id, c.experts,
	c.model, c.provider, c.upstream, c.stream, c.status, c.error, c.prompt_tokens, c.completion_tokens, c.cost, c.cost_source`

func scanCall(sc interface{ Scan(...any) error }, extra ...any) (Call, error) {
	var c Call
	var start, dur, ttfb int64
	var experts string
	dest := []any{&c.ID, &start, &dur, &ttfb, &c.Purpose, &c.Endpoint, &c.KeyID, &c.KeyName, &c.ChatID, &experts,
		&c.Model, &c.Provider, &c.Upstream, &c.Stream, &c.Status, &c.Error, &c.PromptTokens, &c.CompletionTokens, &c.Cost, &c.CostSource}
	if err := sc.Scan(append(dest, extra...)...); err != nil {
		return c, err
	}
	c.Start = time.UnixMilli(start)
	c.Duration = time.Duration(dur) * time.Millisecond
	c.TTFB = time.Duration(ttfb) * time.Millisecond
	if experts != "" {
		c.Experts = strings.Split(experts, ",")
	}
	return c, nil
}

// List returns the newest calls matching f; with texts, their request and
// response too.
func (l *Log) List(ctx context.Context, f Filter, texts bool) ([]Call, error) {
	where, args := f.where()
	if f.Limit <= 0 {
		f.Limit = 50
	}
	q := `SELECT ` + callCols + `, b.call_id IS NOT NULL`
	if texts {
		q += `, b.request, b.response`
	}
	q += ` FROM llm_calls c LEFT JOIN llm_call_bodies b ON b.call_id = c.id` + where + ` ORDER BY c.id DESC LIMIT ?`
	rows, err := l.db.QueryContext(ctx, q, append(args, f.Limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Call
	for rows.Next() {
		var has bool
		var req, resp []byte
		extra := []any{&has}
		if texts {
			extra = append(extra, &req, &resp)
		}
		c, err := scanCall(rows, extra...)
		if err != nil {
			return nil, err
		}
		c.HasText = has
		if has && texts {
			c.Request, c.Response = unpack(req), unpack(resp)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Get returns one call with its texts.
func (l *Log) Get(ctx context.Context, id int64) (Call, error) {
	var req, resp []byte
	var has bool
	c, err := scanCall(l.db.QueryRowContext(ctx, `SELECT `+callCols+`, b.call_id IS NOT NULL, COALESCE(b.request, x''), COALESCE(b.response, x'')
		FROM llm_calls c LEFT JOIN llm_call_bodies b ON b.call_id = c.id WHERE c.id = ?`, id), &has, &req, &resp)
	if err != nil {
		return c, err
	}
	c.HasText = has
	if has {
		c.Request, c.Response = unpack(req), unpack(resp)
	}
	return c, nil
}

// Row is one line of a summary.
type Row struct {
	Name    string
	Calls   int
	Tokens  int
	Cost    float64
	Unknown int // calls without a known cost
}

// Summary is what calls cost, by key, expert, model role and model.
type Summary struct {
	Total    Row
	ByKey    []Row
	ByExpert []Row // memory calls only; a call of several experts is split equally
	ByRole   []Row
	ByModel  []Row
}

// Summarize sums the calls matching f (paging ignored).
func (l *Log) Summarize(ctx context.Context, f Filter) (Summary, error) {
	f.Before, f.Limit = 0, 0
	where, args := f.where()
	rows, err := l.db.QueryContext(ctx, `SELECT c.purpose, c.endpoint, c.key_id, c.key_name, c.experts, c.model,
		COUNT(*), SUM(c.prompt_tokens + c.completion_tokens), SUM(c.cost), SUM(c.cost_source = '')
		FROM llm_calls c`+where+` GROUP BY 1, 2, 3, 4, 5, 6`, args...)
	if err != nil {
		return Summary{}, err
	}
	defer rows.Close()
	byKey, byExpert, byRole, byModel := map[string]*Row{}, map[string]*Row{}, map[string]*Row{}, map[string]*Row{}
	var s Summary
	s.Total.Name = "Total"
	bump := func(m map[string]*Row, name string, calls, tokens int, cost float64, unknown int) {
		r := m[name]
		if r == nil {
			r = &Row{Name: name}
			m[name] = r
		}
		r.Calls += calls
		r.Tokens += tokens
		r.Cost += cost
		r.Unknown += unknown
	}
	for rows.Next() {
		var c Call
		var experts string
		var calls, tokens, unknown int
		var cost sql.NullFloat64
		if err := rows.Scan(&c.Purpose, &c.Endpoint, &c.KeyID, &c.KeyName, &experts, &c.Model, &calls, &tokens, &cost, &unknown); err != nil {
			return s, err
		}
		key := c.KeyName
		if c.KeyID == 0 {
			key = "system"
		}
		bump(byKey, key, calls, tokens, cost.Float64, unknown)
		bump(byRole, c.Role(), calls, tokens, cost.Float64, unknown)
		bump(byModel, c.Model, calls, tokens, cost.Float64, unknown)
		s.Total.Calls += calls
		s.Total.Tokens += tokens
		s.Total.Cost += cost.Float64
		s.Total.Unknown += unknown
		if c.Role() != RoleMain && experts != "" {
			names := strings.Split(experts, ",")
			n := float64(len(names))
			for _, e := range names {
				// Calls and tokens of a shared call count for each expert; the cost is split.
				bump(byExpert, e, calls, tokens, cost.Float64/n, unknown)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return s, err
	}
	sorted := func(m map[string]*Row) []Row {
		out := make([]Row, 0, len(m))
		for _, r := range m {
			out = append(out, *r)
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].Cost != out[j].Cost {
				return out[i].Cost > out[j].Cost
			}
			return out[i].Name < out[j].Name
		})
		return out
	}
	s.ByKey, s.ByExpert, s.ByModel = sorted(byKey), sorted(byExpert), sorted(byModel)
	for _, role := range []string{RoleMain, RoleEmbedding, RoleExtraction} {
		if r := byRole[role]; r != nil {
			s.ByRole = append(s.ByRole, *r)
		} else {
			s.ByRole = append(s.ByRole, Row{Name: role})
		}
	}
	return s, nil
}

// Choices are the values seen in the record, for filters.
type Choices struct {
	Keys   []string
	Models []string
}

// Choices returns the key names and models that occur in the record.
func (l *Log) Choices(ctx context.Context) (Choices, error) {
	var ch Choices
	for _, q := range []struct {
		sql string
		out *[]string
	}{
		{`SELECT DISTINCT key_name FROM llm_calls WHERE key_id != 0 ORDER BY 1`, &ch.Keys},
		{`SELECT DISTINCT model FROM llm_calls ORDER BY 1`, &ch.Models},
	} {
		rows, err := l.db.QueryContext(ctx, q.sql)
		if err != nil {
			return ch, err
		}
		for rows.Next() {
			var s string
			if rows.Scan(&s) == nil {
				*q.out = append(*q.out, s)
			}
		}
		rows.Close()
	}
	return ch, nil
}
