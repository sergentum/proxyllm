package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The built-in "admin" MCP server lets a model manage memory for the user:
// read the settings and experts, change the memory settings (all but the
// zero-data-retention policy), switch memory on or off, create experts and
// edit them. It cannot delete experts or facts, touch API keys, providers or
// MCP servers, or choose a model outside the providers already added. Every
// change is logged in memory.db with the state before and after, and can be
// reverted in the UI: a prompt injection that rewrites an expert's chat
// prompt (which goes into every chat) stays visible and is undone in one
// click.

// AdminToolPrefix starts the names of the admin MCP tools.
const AdminToolPrefix = "admin-"

// AdminModel is a model the admin tools offer for memory.
type AdminModel struct {
	ID       string `json:"id"`
	Kind     string `json:"kind,omitempty" jsonschema:"chat or embedding, when the provider says"`
	Provider string `json:"provider"`
	Context  int    `json:"context,omitempty"`
}

// AdminDeps is what the admin tools need from outside memory.
type AdminDeps struct {
	// Models lists the models memory may use: available models of enabled
	// providers.
	Models func(ctx context.Context) ([]AdminModel, error)
	// KeysOf names the API keys of each expert.
	KeysOf func(ctx context.Context) (map[string][]string, error)
	// Providers lists the names of the enabled providers, for the "via"
	// settings.
	Providers func(ctx context.Context) ([]string, error)
}

// --- the change log ---

// AdminChange is one change made through the admin tools.
type AdminChange struct {
	ID       int64
	At       time.Time
	Key      string // the API key the model used
	Target   string // "settings" or "expert:<name>"
	Before   string // JSON of the state before; "" when the target was created
	After    string // JSON of the state after
	Reverted bool
}

// Summary names what changed, field by field.
func (c AdminChange) Summary() string {
	var before, after map[string]any
	_ = json.Unmarshal([]byte(c.Before), &before)
	_ = json.Unmarshal([]byte(c.After), &after)
	if before == nil {
		return "created"
	}
	var fields []string
	for k, v := range after {
		if fmt.Sprint(before[k]) != fmt.Sprint(v) && k != "Created" {
			fields = append(fields, k)
		}
	}
	slices.Sort(fields)
	if len(fields) == 0 {
		return "no change"
	}
	return strings.Join(fields, ", ")
}

func (m *Memory) logChange(ctx context.Context, key, target string, before, after any) (int64, error) {
	var b []byte
	if before != nil {
		b, _ = json.Marshal(before)
	}
	a, _ := json.Marshal(after)
	res, err := m.db.ExecContext(ctx, `INSERT INTO memory_admin_log(at, key_name, target, before, after) VALUES(?, ?, ?, ?, ?)`,
		m.now().Unix(), key, target, string(b), string(a))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// AdminChanges lists the latest changes made through the admin tools.
func (m *Memory) AdminChanges(ctx context.Context, limit int) ([]AdminChange, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT id, at, key_name, target, before, after, reverted FROM memory_admin_log
		ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AdminChange
	for rows.Next() {
		var c AdminChange
		var at int64
		if err := rows.Scan(&c.ID, &at, &c.Key, &c.Target, &c.Before, &c.After, &c.Reverted); err != nil {
			return nil, err
		}
		c.At = time.Unix(at, 0)
		out = append(out, c)
	}
	return out, rows.Err()
}

// RevertChange restores the state before a change: the expert's previous
// settings, or the previous memory settings. Reverting the creation of an
// expert deletes it, but only while it has no facts.
func (m *Memory) RevertChange(ctx context.Context, id int64) error {
	var c AdminChange
	err := m.db.QueryRowContext(ctx, `SELECT target, before, reverted FROM memory_admin_log WHERE id = ?`, id).
		Scan(&c.Target, &c.Before, &c.Reverted)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if c.Reverted {
		return errors.New("already reverted")
	}
	switch {
	case c.Target == "settings":
		var s Settings
		if err := json.Unmarshal([]byte(c.Before), &s); err != nil {
			return err
		}
		if err := m.SaveSettings(ctx, s); err != nil {
			return err
		}
	case strings.HasPrefix(c.Target, "expert:"):
		name := strings.TrimPrefix(c.Target, "expert:")
		if c.Before == "" {
			counts, err := m.FactCounts(ctx)
			if err != nil {
				return err
			}
			if counts[name] > 0 {
				return fmt.Errorf("expert %s already has facts; delete it on its page if it should go", name)
			}
			if err := m.DeleteExpert(ctx, name); err != nil {
				return err
			}
			break
		}
		var e Expert
		if err := json.Unmarshal([]byte(c.Before), &e); err != nil {
			return err
		}
		if err := m.UpdateExpert(ctx, e); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown change target %q", c.Target)
	}
	_, err = m.db.ExecContext(ctx, `UPDATE memory_admin_log SET reverted = 1 WHERE id = ?`, id)
	return err
}

// --- the tools ---

type adminOut struct {
	OK       bool   `json:"ok"`
	ChangeID int64  `json:"change_id,omitempty" jsonschema:"the change in the log; the user can revert it in ProxyLLM (Memory → Settings)"`
	Message  string `json:"message,omitempty"`
	Error    string `json:"error,omitempty"`
}

type adminExpert struct {
	Name          string   `json:"name"`
	Description   string   `json:"description"`
	Facts         int      `json:"facts"`
	ForNewKeys    bool     `json:"for_new_keys" jsonschema:"ticked for API keys created from now on"`
	UsedBy        []string `json:"used_by" jsonschema:"API keys whose chats this expert reads and learns from"`
	ChatPrompt    string   `json:"chat_prompt,omitempty"`
	ExtractPrompt string   `json:"extract_prompt,omitempty"`
	UpdatePrompt  string   `json:"update_prompt,omitempty"`
	MinChars      int      `json:"min_chars,omitempty"`
	TopK          int      `json:"top_k,omitempty"`
	CoreMax       int      `json:"core_max,omitempty"`
	RecentN       int      `json:"recent_n,omitempty"`
}

type adminSettings struct {
	Enabled          bool    `json:"enabled"`
	ExtractModel     string  `json:"extract_model"`
	EmbedModel       string  `json:"embed_model"`
	ExtractVia       string  `json:"extract_via" jsonschema:"provider whose key the extraction calls use; empty: the model's own provider"`
	EmbedVia         string  `json:"embed_via" jsonschema:"the same for embedding calls"`
	ZDR              bool    `json:"zdr" jsonschema:"OpenRouter zero-data-retention only; changed only in the ProxyLLM UI"`
	QueryInstruction string  `json:"query_instruction"`
	MinRelevance     float64 `json:"min_relevance"`
	BatchSize        int     `json:"batch_size"`
	BatchIdleSeconds float64 `json:"batch_idle_seconds"`
	MaxChars         int     `json:"max_chars"`
	MaxCodeShare     float64 `json:"max_code_share"`
	MaxAttempts      int     `json:"max_attempts"`
}

type statusOut struct {
	Settings adminSettings `json:"settings"`
	Experts  []adminExpert `json:"experts"`
	Note     string        `json:"note"`
}

type nameIn struct {
	Name string `json:"name" jsonschema:"the expert's name"`
}

type listModelsIn struct {
	Kind  string `json:"kind,omitempty" jsonschema:"chat (for extraction) or embedding; empty for both"`
	Query string `json:"query,omitempty" jsonschema:"part of the model id"`
	Limit int    `json:"limit,omitempty" jsonschema:"at most this many (default 50)"`
}

type modelsOut struct {
	Models []AdminModel `json:"models"`
}

type expertIn struct {
	Name          string  `json:"name" jsonschema:"the expert's name: a-z, 0-9, _ -"`
	Description   *string `json:"description,omitempty" jsonschema:"what the expert keeps, one line"`
	ChatPrompt    *string `json:"chat_prompt,omitempty" jsonschema:"text put before the expert's facts in every chat's system prompt"`
	ExtractPrompt *string `json:"extract_prompt,omitempty" jsonschema:"what to extract from the user's messages (the input and answer format is appended by ProxyLLM)"`
	UpdatePrompt  *string `json:"update_prompt,omitempty" jsonschema:"how to merge new facts with stored ones (the answer format is appended by ProxyLLM)"`
	MinChars      *int    `json:"min_chars,omitempty" jsonschema:"shorter messages are not remembered (1-1000)"`
	TopK          *int    `json:"top_k,omitempty" jsonschema:"relevant facts added to a chat, at most (0-50)"`
	CoreMax       *int    `json:"core_max,omitempty" jsonschema:"core facts added to every chat, at most (0-200)"`
	RecentN       *int    `json:"recent_n,omitempty" jsonschema:"newest facts added to every chat (0-50)"`
	ForNewKeys    *bool   `json:"for_new_keys,omitempty" jsonschema:"tick the expert for API keys created from now on"`
}

func (in expertIn) apply(e *Expert) {
	set := func(dst *string, v *string) {
		if v != nil {
			*dst = *v
		}
	}
	seti := func(dst *int, v *int) {
		if v != nil {
			*dst = *v
		}
	}
	set(&e.Description, in.Description)
	set(&e.ChatPrompt, in.ChatPrompt)
	set(&e.ExtractPrompt, in.ExtractPrompt)
	set(&e.UpdatePrompt, in.UpdatePrompt)
	seti(&e.MinChars, in.MinChars)
	seti(&e.TopK, in.TopK)
	seti(&e.CoreMax, in.CoreMax)
	seti(&e.RecentN, in.RecentN)
	if in.ForNewKeys != nil {
		e.ForNewKeys = *in.ForNewKeys
	}
}

type settingsIn struct {
	ExtractModel     *string  `json:"extract_model,omitempty" jsonschema:"model id from admin-list_models (kind chat, answers in JSON)"`
	EmbedModel       *string  `json:"embed_model,omitempty" jsonschema:"model id from admin-list_models (kind embedding); changing it needs a re-embed in the UI"`
	ExtractVia       *string  `json:"extract_via,omitempty" jsonschema:"provider name whose key extraction calls use (same base URL as the model's provider); empty string: the model's own"`
	EmbedVia         *string  `json:"embed_via,omitempty" jsonschema:"the same for embedding calls"`
	MinRelevance     *float64 `json:"min_relevance,omitempty" jsonschema:"facts less similar to the message are not added to chats (0-1)"`
	QueryInstruction *string  `json:"query_instruction,omitempty" jsonschema:"text put before search queries, for instruction-tuned embedders; empty string for none"`
	BatchSize        *int     `json:"batch_size,omitempty" jsonschema:"messages of one chat extracted together (1-20)"`
	BatchIdleSeconds *float64 `json:"batch_idle_seconds,omitempty" jsonschema:"or after this much silence in the chat (10-86400)"`
	MaxChars         *int     `json:"max_chars,omitempty" jsonschema:"longer messages are not remembered (100-20000)"`
	MaxCodeShare     *float64 `json:"max_code_share,omitempty" jsonschema:"messages that are more code than this share are not remembered (0-1)"`
	MaxAttempts      *int     `json:"max_attempts,omitempty" jsonschema:"tries of a failing batch before it is dropped (1-20)"`
}

func (in settingsIn) apply(s *Settings) {
	if in.ExtractModel != nil {
		s.ExtractModel = strings.TrimSpace(*in.ExtractModel)
	}
	if in.EmbedModel != nil {
		s.EmbedModel = strings.TrimSpace(*in.EmbedModel)
	}
	if in.ExtractVia != nil {
		s.ExtractVia = strings.TrimSpace(*in.ExtractVia)
	}
	if in.EmbedVia != nil {
		s.EmbedVia = strings.TrimSpace(*in.EmbedVia)
	}
	if in.MinRelevance != nil {
		s.MinRelevance = *in.MinRelevance
	}
	if in.QueryInstruction != nil {
		s.QueryInstruction = *in.QueryInstruction
	}
	if in.BatchSize != nil {
		s.BatchSize = *in.BatchSize
	}
	if in.BatchIdleSeconds != nil {
		s.BatchIdleSeconds = *in.BatchIdleSeconds
	}
	if in.MaxChars != nil {
		s.MaxChars = *in.MaxChars
	}
	if in.MaxCodeShare != nil {
		s.MaxCodeShare = *in.MaxCodeShare
	}
	if in.MaxAttempts != nil {
		s.MaxAttempts = *in.MaxAttempts
	}
}

type emptyIn struct{}

const adminLimits = " Changes are logged and the user can revert them in ProxyLLM (Memory → Settings). Not available here: deleting experts or facts, the zero-data-retention policy, API keys, providers, MCP servers."

// AddAdminTools adds the admin tools to an MCP server; key names the API key
// in the change log.
func (m *Memory) AddAdminTools(srv *mcp.Server, key string, deps AdminDeps, log *slog.Logger) {
	fail := func(err error) (*mcp.CallToolResult, adminOut, error) {
		return nil, adminOut{Error: err.Error()}, nil
	}
	done := func(id int64, msg string) (*mcp.CallToolResult, adminOut, error) {
		return nil, adminOut{OK: true, ChangeID: id, Message: msg}, nil
	}
	// checkModels makes sure memory's models exist for memory and answer.
	checkModels := func(ctx context.Context, s Settings) error {
		if deps.Models == nil {
			return m.Check(ctx, s)
		}
		ms, err := deps.Models(ctx)
		if err != nil {
			return err
		}
		known := func(id string) bool {
			return slices.ContainsFunc(ms, func(x AdminModel) bool { return x.ID == id })
		}
		for _, id := range []string{s.ExtractModel, s.EmbedModel} {
			if id != "" && !known(id) {
				return fmt.Errorf("model %q is not offered by any enabled provider; see admin-list_models", id)
			}
		}
		if deps.Providers != nil {
			ps, err := deps.Providers(ctx)
			if err != nil {
				return err
			}
			for _, v := range []string{s.ExtractVia, s.EmbedVia} {
				if v != "" && !slices.Contains(ps, v) {
					return fmt.Errorf("no enabled provider named %q", v)
				}
			}
		}
		return m.Check(ctx, s)
	}

	mcp.AddTool(srv, &mcp.Tool{Name: AdminToolPrefix + "memory_status",
		Description: "Show the memory settings and the experts (what each keeps, its facts count, which API keys use it)." + adminLimits},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyIn) (*mcp.CallToolResult, statusOut, error) {
			s, err := m.loadSettings(ctx)
			if err != nil {
				return nil, statusOut{}, err
			}
			out := statusOut{Settings: adminSettings(s), Experts: []adminExpert{},
				Note: "Use admin-get_expert for an expert's prompts."}
			experts, err := m.Experts(ctx)
			if err != nil {
				return nil, out, err
			}
			counts, _ := m.FactCounts(ctx)
			var keysOf map[string][]string
			if deps.KeysOf != nil {
				keysOf, _ = deps.KeysOf(ctx)
			}
			for _, e := range experts {
				used := keysOf[e.Name]
				if used == nil {
					used = []string{}
				}
				out.Experts = append(out.Experts, adminExpert{Name: e.Name, Description: e.Description, Facts: counts[e.Name],
					ForNewKeys: e.ForNewKeys, UsedBy: used})
			}
			return nil, out, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: AdminToolPrefix + "list_models",
		Description: "List the models memory may use: chat models for extraction, embedding models for search."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in listModelsIn) (*mcp.CallToolResult, modelsOut, error) {
			out := modelsOut{Models: []AdminModel{}}
			if deps.Models == nil {
				return nil, out, nil
			}
			ms, err := deps.Models(ctx)
			if err != nil {
				return nil, out, err
			}
			q := strings.ToLower(strings.TrimSpace(in.Query))
			for _, x := range ms {
				if (in.Kind != "" && x.Kind != in.Kind) || (q != "" && !strings.Contains(strings.ToLower(x.ID), q)) {
					continue
				}
				out.Models = append(out.Models, x)
				if len(out.Models) >= clamp(in.Limit, 50, 500) {
					break
				}
			}
			return nil, out, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: AdminToolPrefix + "get_expert",
		Description: "Show an expert in full: description, prompts and numbers. The input and answer formats ProxyLLM appends to the prompts are not shown and cannot be changed."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in nameIn) (*mcp.CallToolResult, adminExpert, error) {
			e, err := m.Expert(ctx, in.Name)
			if err != nil {
				return nil, adminExpert{}, fmt.Errorf("no expert %q", in.Name)
			}
			counts, _ := m.FactCounts(ctx)
			var used []string
			if deps.KeysOf != nil {
				keysOf, _ := deps.KeysOf(ctx)
				used = keysOf[e.Name]
			}
			if used == nil {
				used = []string{}
			}
			return nil, adminExpert{Name: e.Name, Description: e.Description, Facts: counts[e.Name], ForNewKeys: e.ForNewKeys, UsedBy: used,
				ChatPrompt: e.ChatPrompt, ExtractPrompt: e.ExtractPrompt, UpdatePrompt: e.UpdatePrompt,
				MinChars: e.MinChars, TopK: e.TopK, CoreMax: e.CoreMax, RecentN: e.RecentN}, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: AdminToolPrefix + "create_expert",
		Description: "Create an expert: a helper with its own memory and prompts (e.g. one for the user's health or car). Fields left out get the defaults of a general-facts expert. API keys get the expert on the ProxyLLM Access page, or automatically for new keys with for_new_keys." + adminLimits},
		func(ctx context.Context, _ *mcp.CallToolRequest, in expertIn) (*mcp.CallToolResult, adminOut, error) {
			e := DefaultExpertValues(strings.TrimSpace(in.Name))
			in.apply(&e)
			if err := m.CreateExpert(ctx, e); err != nil {
				return fail(err)
			}
			created, _ := m.Expert(ctx, e.Name)
			id, err := m.logChange(ctx, key, "expert:"+e.Name, nil, created)
			if err != nil {
				log.Warn("admin change log", "err", err)
			}
			return done(id, "expert "+e.Name+" created")
		})

	mcp.AddTool(srv, &mcp.Tool{Name: AdminToolPrefix + "update_expert",
		Description: "Change an expert: give its name and only the fields to change. To change what it remembers, rewrite extract_prompt (and update_prompt for how it merges); to change how its facts are presented in chats, chat_prompt. Read it first with admin-get_expert and keep what the user did not ask to change." + adminLimits},
		func(ctx context.Context, _ *mcp.CallToolRequest, in expertIn) (*mcp.CallToolResult, adminOut, error) {
			before, err := m.Expert(ctx, in.Name)
			if err != nil {
				return fail(fmt.Errorf("no expert %q", in.Name))
			}
			after := before
			in.apply(&after)
			if err := m.UpdateExpert(ctx, after); err != nil {
				return fail(err)
			}
			id, err := m.logChange(ctx, key, "expert:"+before.Name, before, after)
			if err != nil {
				log.Warn("admin change log", "err", err)
			}
			return done(id, "expert "+before.Name+" saved")
		})

	mcp.AddTool(srv, &mcp.Tool{Name: AdminToolPrefix + "update_memory_settings",
		Description: "Change memory settings: give only the fields to change. When memory is on and the models or the keys they are called with change, both models are checked first; if either does not answer, nothing changes." + adminLimits},
		func(ctx context.Context, _ *mcp.CallToolRequest, in settingsIn) (*mcp.CallToolResult, adminOut, error) {
			before, err := m.loadSettings(ctx)
			if err != nil {
				return fail(err)
			}
			after := before
			in.apply(&after)
			if err := after.Validate(); err != nil {
				return fail(err)
			}
			callsChanged := after.ExtractModel != before.ExtractModel || after.EmbedModel != before.EmbedModel ||
				after.ExtractVia != before.ExtractVia || after.EmbedVia != before.EmbedVia
			if callsChanged && after.Enabled {
				if err := checkModels(ctx, after); err != nil {
					return fail(fmt.Errorf("not saved: %w", err))
				}
			}
			if err := m.SaveSettings(ctx, after); err != nil {
				return fail(err)
			}
			_ = m.EndAutoSetup(ctx)
			id, err := m.logChange(ctx, key, "settings", before, after)
			if err != nil {
				log.Warn("admin change log", "err", err)
			}
			msg := "memory settings saved"
			if after.EmbedModel != before.EmbedModel {
				msg += "; the embedding model changed: stored facts need Re-embed all in ProxyLLM (Memory → Settings) to be found again"
			}
			return done(id, msg)
		})

	mcp.AddTool(srv, &mcp.Tool{Name: AdminToolPrefix + "memory_on",
		Description: "Switch memory on. Both memory models are checked first; it stays off if either does not answer." + adminLimits},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyIn) (*mcp.CallToolResult, adminOut, error) {
			before, err := m.loadSettings(ctx)
			if err != nil {
				return fail(err)
			}
			if before.Enabled {
				return done(0, "memory is already on")
			}
			if err := checkModels(ctx, before); err != nil {
				return fail(fmt.Errorf("memory stays off: %w", err))
			}
			after := before
			after.Enabled = true
			if err := m.SaveSettings(ctx, after); err != nil {
				return fail(err)
			}
			_ = m.EndAutoSetup(ctx)
			id, _ := m.logChange(ctx, key, "settings", before, after)
			return done(id, "memory is on")
		})

	mcp.AddTool(srv, &mcp.Tool{Name: AdminToolPrefix + "memory_off",
		Description: "Switch memory off: chats are neither remembered nor given facts. Stored facts are kept." + adminLimits},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyIn) (*mcp.CallToolResult, adminOut, error) {
			before, err := m.loadSettings(ctx)
			if err != nil {
				return fail(err)
			}
			if !before.Enabled {
				return done(0, "memory is already off")
			}
			after := before
			after.Enabled = false
			if err := m.SaveSettings(ctx, after); err != nil {
				return fail(err)
			}
			_ = m.EndAutoSetup(ctx)
			id, _ := m.logChange(ctx, key, "settings", before, after)
			return done(id, "memory is off; facts are kept")
		})
}
