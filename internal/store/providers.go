package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Provider types.
const (
	// ProviderOpenRouter is openrouter.ai: model list with prices and context
	// length, a separate list of embedding models, and the zero-data-retention
	// routing policy for memory calls.
	ProviderOpenRouter = "openrouter"
	// ProviderOpenAI is any OpenAI-compatible server: Ollama, LM Studio, vLLM,
	// OpenAI, Groq…: GET /models, POST /chat/completions, POST /embeddings.
	ProviderOpenAI = "openai"
)

// OpenRouterURL is OpenRouter's API base.
const OpenRouterURL = "https://openrouter.ai/api/v1"

// ProviderNameRe is the allowed provider name; it is also the default model
// name prefix of OpenAI-compatible providers.
var ProviderNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,31}$`)

// prefixRe is the allowed model name prefix ("" for none).
var prefixRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{0,32}$`)

// Provider is an upstream API that serves models.
type Provider struct {
	ID               int64
	Name             string
	Type             string // ProviderOpenRouter or ProviderOpenAI
	BaseURL          string
	APIKey           string // "" when the server needs none (local Ollama)
	ModelPrefix      string // clients see "<prefix>/<model id>"; "" for the bare id
	Enabled          bool
	NewModelsEnabled bool // models that appear after the first fetch start enabled
	FetchedAt        time.Time
	LastError        string // of the last model fetch, "" when it worked
}

// Model is one model of a provider.
type Model struct {
	ID              int64
	ProviderID      int64
	Provider        string // provider name (filled by queries that join it)
	ProviderOn      bool   // provider enabled (filled by queries that join it)
	UpstreamID      string // the id the provider knows
	ExposedID       string // the id clients use
	Name            string
	Kind            string // "chat", "embedding", or "" when the provider does not say
	InputMods       string // input modalities, comma-separated ("text,image"), "" when unknown
	OutputMods      string // output modalities, comma-separated
	ContextLength   int
	PricePrompt     string // USD per token, as the provider gives it ("" unknown)
	PriceCompletion string
	Enabled         bool
	Available       bool // false once the provider stopped listing it
	FirstSeen       time.Time
}

// ExposedID joins a provider's model prefix and a model id.
func ExposedID(prefix, upstreamID string) string {
	if prefix == "" {
		return upstreamID
	}
	return prefix + "/" + upstreamID
}

// Vendor is the part of a model id before the first "/" after the provider
// prefix ("deepseek" in "deepseek/deepseek-v4"), or "".
func (m Model) Vendor() string {
	if v, _, ok := strings.Cut(m.UpstreamID, "/"); ok {
		return v
	}
	return ""
}

// Usable reports whether clients may see and call the model.
func (m Model) Usable() bool { return m.Enabled && m.Available && m.ProviderOn }

// ValidateProvider checks a provider's fields before it is saved.
func ValidateProvider(p Provider) error {
	switch {
	case !ProviderNameRe.MatchString(p.Name):
		return fmt.Errorf("name must be 1-32 characters: a-z, 0-9, _ . - (starting with a letter or digit)")
	case p.Type != ProviderOpenRouter && p.Type != ProviderOpenAI:
		return fmt.Errorf("unknown provider type %q", p.Type)
	case !strings.HasPrefix(p.BaseURL, "http://") && !strings.HasPrefix(p.BaseURL, "https://"):
		return fmt.Errorf("base URL must start with http:// or https://")
	case !prefixRe.MatchString(p.ModelPrefix):
		return fmt.Errorf("model prefix may hold only letters, digits, _ . - (up to 32)")
	}
	return nil
}

const providerCols = `id, name, type, base_url, api_key, model_prefix, enabled, new_models_enabled, fetched_at, last_error`

func scanProvider(scan func(...any) error) (Provider, error) {
	var p Provider
	var fetched int64
	err := scan(&p.ID, &p.Name, &p.Type, &p.BaseURL, &p.APIKey, &p.ModelPrefix, &p.Enabled, &p.NewModelsEnabled, &fetched, &p.LastError)
	if fetched > 0 {
		p.FetchedAt = time.Unix(fetched, 0)
	}
	return p, err
}

// Providers lists all providers by name.
func (s *Store) Providers(ctx context.Context) ([]Provider, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+providerCols+` FROM providers ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Provider
	for rows.Next() {
		p, err := scanProvider(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Provider returns one provider by id.
func (s *Store) Provider(ctx context.Context, id int64) (Provider, error) {
	p, err := scanProvider(s.db.QueryRowContext(ctx, `SELECT `+providerCols+` FROM providers WHERE id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

// MaskSecret shows the first and last characters of a secret, enough to tell
// keys apart: "sk-or-v1…3f9a".
func MaskSecret(s string) string {
	switch {
	case s == "":
		return ""
	case len(s) < 12:
		return "…"
	case len(s) < 24:
		return s[:3] + "…" + s[len(s)-2:]
	}
	return s[:8] + "…" + s[len(s)-4:]
}

// ProviderByName returns one provider by its name.
func (s *Store) ProviderByName(ctx context.Context, name string) (Provider, error) {
	p, err := scanProvider(s.db.QueryRowContext(ctx, `SELECT `+providerCols+` FROM providers WHERE name = ?`, name).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

// SaveProvider inserts (ID 0) or updates a provider. An empty API key on
// update keeps the stored one unless clearKey is set.
func (s *Store) SaveProvider(ctx context.Context, p Provider, clearKey bool) (int64, error) {
	p.BaseURL = strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
	if err := ValidateProvider(p); err != nil {
		return 0, err
	}
	if p.ID == 0 {
		res, err := s.db.ExecContext(ctx, `INSERT INTO providers(name, type, base_url, api_key, model_prefix, enabled, new_models_enabled, created)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?)`, p.Name, p.Type, p.BaseURL, p.APIKey, p.ModelPrefix, p.Enabled, p.NewModelsEnabled, time.Now().Unix())
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return 0, fmt.Errorf("a provider named %q already exists", p.Name)
			}
			return 0, err
		}
		return res.LastInsertId()
	}
	q := `UPDATE providers SET name = ?, type = ?, base_url = ?, model_prefix = ?, enabled = ?, new_models_enabled = ?`
	args := []any{p.Name, p.Type, p.BaseURL, p.ModelPrefix, p.Enabled, p.NewModelsEnabled}
	if p.APIKey != "" || clearKey {
		q += `, api_key = ?`
		args = append(args, p.APIKey)
	}
	_, err := s.db.ExecContext(ctx, q+` WHERE id = ?`, append(args, p.ID)...)
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return 0, fmt.Errorf("a provider named %q already exists", p.Name)
	}
	return p.ID, err
}

// SetProviderEnabled switches a provider (and with it all its models) on or off.
func (s *Store) SetProviderEnabled(ctx context.Context, id int64, enabled bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE providers SET enabled = ? WHERE id = ?`, enabled, id)
	return err
}

// DeleteProvider removes a provider and its models.
func (s *Store) DeleteProvider(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM providers WHERE id = ?`, id)
	return err
}

// FetchedModel is a model as a provider lists it.
type FetchedModel struct {
	UpstreamID      string
	Name            string
	Kind            string
	InputMods       string
	OutputMods      string
	ContextLength   int
	PricePrompt     string
	PriceCompletion string
}

// SyncResult is what a model fetch changed.
type SyncResult struct {
	Added       int
	Updated     int
	Unavailable int      // models the provider no longer lists
	Conflicts   []string // exposed ids another provider already uses (skipped)
}

// SyncModels stores a provider's fetched model list: new models are added
// (all enabled on the provider's first fetch, later ones per
// NewModelsEnabled), known ones are refreshed and those no longer listed are
// marked unavailable. A model whose exposed id another provider already uses
// is skipped and reported as a conflict.
func (s *Store) SyncModels(ctx context.Context, p Provider, fetched []FetchedModel) (SyncResult, error) {
	var res SyncResult
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer tx.Rollback()

	known := map[string]int64{}
	rows, err := tx.QueryContext(ctx, `SELECT id, upstream_id FROM models WHERE provider_id = ?`, p.ID)
	if err != nil {
		return res, err
	}
	for rows.Next() {
		var id int64
		var up string
		if err := rows.Scan(&id, &up); err != nil {
			rows.Close()
			return res, err
		}
		known[up] = id
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}
	firstFetch := len(known) == 0
	now := time.Now().Unix()

	seen := map[string]bool{}
	for _, m := range fetched {
		if m.UpstreamID == "" || seen[m.UpstreamID] {
			continue
		}
		seen[m.UpstreamID] = true
		exposed := ExposedID(p.ModelPrefix, m.UpstreamID)
		var owner int64
		err := tx.QueryRowContext(ctx, `SELECT provider_id FROM models WHERE exposed_id = ?`, exposed).Scan(&owner)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return res, err
		}
		if err == nil && owner != p.ID {
			res.Conflicts = append(res.Conflicts, exposed)
			continue
		}
		if id, ok := known[m.UpstreamID]; ok {
			if _, err := tx.ExecContext(ctx, `UPDATE models SET exposed_id = ?, name = ?, kind = ?, input_modalities = ?, output_modalities = ?, context_length = ?,
				price_prompt = ?, price_completion = ?, available = 1, updated = ? WHERE id = ?`,
				exposed, m.Name, m.Kind, m.InputMods, m.OutputMods, m.ContextLength, m.PricePrompt, m.PriceCompletion, now, id); err != nil {
				return res, err
			}
			res.Updated++
			continue
		}
		enabled := firstFetch || p.NewModelsEnabled
		if _, err := tx.ExecContext(ctx, `INSERT INTO models(provider_id, upstream_id, exposed_id, name, kind, input_modalities, output_modalities, context_length,
			price_prompt, price_completion, enabled, available, first_seen, updated) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)`,
			p.ID, m.UpstreamID, exposed, m.Name, m.Kind, m.InputMods, m.OutputMods, m.ContextLength, m.PricePrompt, m.PriceCompletion, enabled, now, now); err != nil {
			return res, err
		}
		res.Added++
	}
	for up, id := range known {
		if seen[up] {
			continue
		}
		r, err := tx.ExecContext(ctx, `UPDATE models SET available = 0, updated = ? WHERE id = ? AND available = 1`, now, id)
		if err != nil {
			return res, err
		}
		if n, _ := r.RowsAffected(); n > 0 {
			res.Unavailable++
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE providers SET fetched_at = ?, last_error = '' WHERE id = ?`, now, p.ID); err != nil {
		return res, err
	}
	return res, tx.Commit()
}

// SetProviderError records a failed model fetch.
func (s *Store) SetProviderError(ctx context.Context, id int64, msg string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE providers SET last_error = ? WHERE id = ?`, msg, id)
	return err
}

const modelCols = `m.id, m.provider_id, p.name, p.enabled, m.upstream_id, m.exposed_id, m.name, m.kind, m.input_modalities, m.output_modalities, m.context_length,
	m.price_prompt, m.price_completion, m.enabled, m.available, m.first_seen`

func scanModel(scan func(...any) error) (Model, error) {
	var m Model
	var first int64
	err := scan(&m.ID, &m.ProviderID, &m.Provider, &m.ProviderOn, &m.UpstreamID, &m.ExposedID, &m.Name, &m.Kind, &m.InputMods, &m.OutputMods,
		&m.ContextLength, &m.PricePrompt, &m.PriceCompletion, &m.Enabled, &m.Available, &first)
	m.FirstSeen = time.Unix(first, 0)
	return m, err
}

// ModelFilter selects models for listing.
type ModelFilter struct {
	ProviderID int64  // 0: every provider
	Query      string // substring of exposed id or name, case-insensitive
	Vendor     string // the part of the id before "/"
	State      string // "", "enabled", "disabled", "unavailable"
	UsableOnly bool   // only what clients may use
}

func (f ModelFilter) where() (string, []any) {
	conds := []string{"1 = 1"}
	var args []any
	if f.ProviderID != 0 {
		conds = append(conds, "m.provider_id = ?")
		args = append(args, f.ProviderID)
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		conds = append(conds, "(m.exposed_id LIKE ? ESCAPE '\\' OR m.name LIKE ? ESCAPE '\\')")
		like := "%" + likeEscape(strings.ToLower(q)) + "%"
		args = append(args, like, like)
	}
	if f.Vendor != "" {
		conds = append(conds, "m.upstream_id LIKE ? ESCAPE '\\'")
		args = append(args, likeEscape(f.Vendor)+"/%")
	}
	switch f.State {
	case "enabled":
		conds = append(conds, "m.enabled = 1 AND m.available = 1")
	case "disabled":
		conds = append(conds, "m.enabled = 0 AND m.available = 1")
	case "unavailable":
		conds = append(conds, "m.available = 0")
	}
	if f.UsableOnly {
		conds = append(conds, "m.enabled = 1 AND m.available = 1 AND p.enabled = 1")
	}
	return strings.Join(conds, " AND "), args
}

func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// Models lists models matching f, ordered by exposed id.
func (s *Store) Models(ctx context.Context, f ModelFilter) ([]Model, error) {
	where, args := f.where()
	rows, err := s.db.QueryContext(ctx, `SELECT `+modelCols+` FROM models m JOIN providers p ON p.id = m.provider_id
		WHERE `+where+` ORDER BY m.exposed_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Model
	for rows.Next() {
		m, err := scanModel(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ModelByExposed returns the model clients call by this id.
func (s *Store) ModelByExposed(ctx context.Context, exposed string) (Model, error) {
	m, err := scanModel(s.db.QueryRowContext(ctx, `SELECT `+modelCols+` FROM models m JOIN providers p ON p.id = m.provider_id
		WHERE m.exposed_id = ?`, exposed).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}

// SetModelEnabled switches one model on or off.
func (s *Store) SetModelEnabled(ctx context.Context, id int64, enabled bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE models SET enabled = ? WHERE id = ?`, enabled, id)
	return err
}

// SetModelsEnabled switches every model matching f on or off and returns how
// many changed.
func (s *Store) SetModelsEnabled(ctx context.Context, f ModelFilter, enabled bool) (int, error) {
	where, args := f.where()
	res, err := s.db.ExecContext(ctx, `UPDATE models SET enabled = ? WHERE enabled != ? AND id IN
		(SELECT m.id FROM models m JOIN providers p ON p.id = m.provider_id WHERE `+where+`)`,
		append([]any{enabled, enabled}, args...)...)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// SetModelsEnabledByID switches the given models on or off (unavailable ones
// included) and returns how many changed.
func (s *Store) SetModelsEnabledByID(ctx context.Context, ids []int64, enabled bool) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	n := 0
	for _, id := range ids {
		res, err := tx.ExecContext(ctx, `UPDATE models SET enabled = ? WHERE id = ? AND enabled != ?`, enabled, id, enabled)
		if err != nil {
			return 0, err
		}
		c, _ := res.RowsAffected()
		n += int(c)
	}
	return n, tx.Commit()
}

// ModelCounts is how many models there are, and how many clients may use.
type ModelCounts struct {
	Total, Usable int
}

// CountModels counts all models and the usable ones.
func (s *Store) CountModels(ctx context.Context) (ModelCounts, error) {
	var c ModelCounts
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(m.enabled = 1 AND m.available = 1 AND p.enabled = 1), 0)
		FROM models m JOIN providers p ON p.id = m.provider_id`).Scan(&c.Total, &c.Usable)
	return c, err
}

// CountModelsByProvider counts each provider's models and its usable ones.
func (s *Store) CountModelsByProvider(ctx context.Context) (map[int64]ModelCounts, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT m.provider_id, COUNT(*), COALESCE(SUM(m.enabled = 1 AND m.available = 1 AND p.enabled = 1), 0)
		FROM models m JOIN providers p ON p.id = m.provider_id GROUP BY m.provider_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]ModelCounts{}
	for rows.Next() {
		var id int64
		var c ModelCounts
		if err := rows.Scan(&id, &c.Total, &c.Usable); err != nil {
			return nil, err
		}
		out[id] = c
	}
	return out, rows.Err()
}

// Vendors lists the distinct vendors of a provider's models (all providers
// when providerID is 0).
func (s *Store) Vendors(ctx context.Context, providerID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT substr(upstream_id, 1, instr(upstream_id, '/') - 1) FROM models
		WHERE instr(upstream_id, '/') > 0 AND (? = 0 OR provider_id = ?) ORDER BY 1`, providerID, providerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
