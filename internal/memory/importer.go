package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"proxyllm/internal/logs"
)

// Import from memory-svc (the Python service ProxyLLM 0.x used) through its
// admin REST API.

// ImportResult is what an import did.
type ImportResult struct {
	Facts    int // imported
	Skipped  int // already present (same id)
	Core     int
	History  int // history rows
	Settings int // memory-svc settings carried over
}

type memsvcClient struct {
	base, token string
	http        *http.Client
}

func (c memsvcClient) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("memory-svc %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("memory-svc %s: status %d", path, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// parseMemsvcTime reads mem0's history timestamps (ISO 8601, with or
// without a zone; without one it is taken as UTC).
func parseMemsvcTime(s string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999", "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// ImportMemsvc copies the facts (with core marks and history) of memory-svc
// at baseURL into expert, embedding them with the current embedding model. The
// expert is created if needed and gets memory-svc's prompts and numbers;
// memory-wide queue settings and the query instruction (when empty) are taken
// from memory-svc too. Facts already present (same id) are skipped. Nothing is
// written when the embedding fails.
func (m *Memory) ImportMemsvc(ctx context.Context, baseURL, token, expert string) (ImportResult, error) {
	var res ImportResult
	c := memsvcClient{base: strings.TrimRight(baseURL, "/"), token: token, http: &http.Client{Timeout: time.Minute}}
	s, err := m.loadSettings(ctx)
	if err != nil {
		return res, err
	}
	if s.EmbedModel == "" {
		return res, fmt.Errorf("set the embedding model in Memory → Settings first")
	}

	var facts []struct {
		ID   string `json:"id"`
		Text string `json:"text"`
		Date string `json:"date"`
		Core bool   `json:"core"`
	}
	if err := c.get(ctx, "/facts?limit=1000", &facts); err != nil {
		return res, err
	}
	var knobs struct {
		Settings []struct {
			Name  string          `json:"name"`
			Value json.RawMessage `json:"value"`
		} `json:"settings"`
	}
	if err := c.get(ctx, "/settings", &knobs); err != nil {
		return res, err
	}
	type histRow struct {
		Event string  `json:"event"`
		Old   *string `json:"old"`
		New   *string `json:"new"`
		At    string  `json:"at"`
	}
	history := map[string][]histRow{}
	for _, f := range facts {
		var h struct {
			Events []histRow `json:"events"`
		}
		if err := c.get(ctx, "/facts/"+url.PathEscape(f.ID)+"/history", &h); err != nil {
			return res, err
		}
		history[f.ID] = h.Events
	}

	texts := make([]string, len(facts))
	for i, f := range facts {
		texts[i] = f.Text
	}
	var vecs [][]float32
	ectx := logs.WithExperts(logs.WithPurpose(ctx, logs.PurposeImport), expert)
	for i := 0; i < len(texts); i += 32 {
		part, err := m.embed(ectx, s, texts[i:min(i+32, len(texts))])
		if err != nil {
			return res, fmt.Errorf("embedding with %s: %w", s.EmbedModel, err)
		}
		vecs = append(vecs, part...)
	}

	b, err := m.Expert(ctx, expert)
	if err == ErrNotFound {
		b = DefaultExpertValues(expert)
		if err := m.CreateExpert(ctx, b); err != nil {
			return res, err
		}
	} else if err != nil {
		return res, err
	}
	b.ChatPrompt, b.ExtractPrompt, b.UpdatePrompt = MemsvcChatPrompt, MemsvcExtractPrompt, MemsvcUpdatePrompt
	for _, k := range knobs.Settings {
		var v float64
		if json.Unmarshal(k.Value, &v) != nil {
			continue
		}
		res.Settings++
		switch k.Name {
		case "top_k":
			b.TopK = int(v)
		case "min_relevance":
			s.MinRelevance = v
		case "core_max":
			b.CoreMax = int(v)
		case "min_chars":
			b.MinChars = int(v)
		case "batch_size":
			s.BatchSize = int(v)
		case "batch_idle_seconds":
			s.BatchIdleSeconds = v
		case "max_chars":
			s.MaxChars = int(v)
		case "max_code_share":
			s.MaxCodeShare = v
		case "max_attempts":
			s.MaxAttempts = int(v)
		default:
			res.Settings--
		}
	}
	if s.QueryInstruction == "" {
		s.QueryInstruction = MemsvcQueryInstruction
	}
	if err := m.UpdateExpert(ctx, b); err != nil {
		return res, err
	}
	if err := m.SaveSettings(ctx, s); err != nil {
		return res, err
	}
	_ = m.EndAutoSetup(ctx)

	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer tx.Rollback()
	for i, f := range facts {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_facts WHERE id = ?`, f.ID).Scan(&n); err != nil {
			return res, err
		}
		if n > 0 {
			res.Skipped++
			continue
		}
		created, _ := parseMemsvcTime(f.Date)
		updated := created
		rows := history[f.ID]
		for k, h := range rows {
			if t, ok := parseMemsvcTime(h.At); ok {
				if k == 0 {
					created = t
				}
				updated = t
			}
		}
		if created.IsZero() {
			created, updated = m.now(), m.now()
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO memory_facts(id, expert, text, core, embedding, embed_model, created, updated)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?)`, f.ID, expert, f.Text, f.Core, encodeVec(vecs[i]), s.EmbedModel, created.Unix(), updated.Unix()); err != nil {
			return res, err
		}
		for _, h := range rows {
			at, _ := parseMemsvcTime(h.At)
			deref := func(p *string) string {
				if p == nil {
					return ""
				}
				return *p
			}
			if err := addHistory(ctx, tx, f.ID, expert, strings.ToUpper(h.Event), deref(h.Old), deref(h.New), at); err != nil {
				return res, err
			}
			res.History++
		}
		res.Facts++
		if f.Core {
			res.Core++
		}
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	m.dropCache(expert)
	return res, nil
}
