package memory

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"proxyllm/internal/logs"
)

// ToolPrefix starts the names of the memory MCP tools ("memory-list_facts"),
// like the tools of external servers behind the gateway.
const ToolPrefix = "memory-"

// FactOut is a fact as the MCP tools return it.
type FactOut struct {
	ID     string   `json:"id"`
	Text   string   `json:"text"`
	Date   string   `json:"date" jsonschema:"when the fact was stored or last changed (YYYY-MM-DD)"`
	Core   bool     `json:"core" jsonschema:"core facts are added to every chat"`
	Expert string   `json:"expert"`
	Score  *float64 `json:"score,omitempty" jsonschema:"similarity to the query (search only)"`
}

func factOut(f Fact, withScore bool) FactOut {
	o := FactOut{ID: f.ID, Text: f.Text, Date: f.Date(), Core: f.Core, Expert: f.Expert}
	if withScore {
		s := f.Score
		o.Score = &s
	}
	return o
}

type listIn struct {
	Expert   string `json:"expert,omitempty" jsonschema:"only this expert's facts (default: all experts)"`
	CoreOnly bool   `json:"core_only,omitempty" jsonschema:"list only core facts"`
	Limit    int    `json:"limit,omitempty" jsonschema:"at most this many facts (default 100)"`
}

type searchIn struct {
	Expert string `json:"expert,omitempty" jsonschema:"search only this expert (default: all experts)"`
	Query  string `json:"query" jsonschema:"what to look for"`
	Limit  int    `json:"limit,omitempty" jsonschema:"at most this many facts (default 10)"`
}

type saveIn struct {
	Expert string `json:"expert,omitempty" jsonschema:"the expert that remembers it (needed when there are several)"`
	Text   string `json:"text" jsonschema:"the fact to remember, 1-1500 characters"`
	Core   bool   `json:"core,omitempty" jsonschema:"also make it a core fact, added to every chat"`
}

type idIn struct {
	FactID string `json:"fact_id" jsonschema:"fact id: from list_facts or search_facts, or the short id in parentheses after a note in the memory block of the system prompt"`
}

type editIn struct {
	FactID string `json:"fact_id" jsonschema:"fact id: from list_facts or search_facts, or the short id in parentheses after a note in the memory block of the system prompt"`
	Text   string `json:"text" jsonschema:"the whole new text of the fact, 1-1500 characters, phrased like the other facts (\"The user …\")"`
}

type coreIn struct {
	FactID string `json:"fact_id" jsonschema:"fact id: from list_facts or search_facts, or the short id in parentheses after a note in the memory block of the system prompt"`
	Core   bool   `json:"core" jsonschema:"true to mark as core, false to remove the mark"`
}

// FactsOut is a list of facts.
type FactsOut struct {
	Facts []FactOut `json:"facts"`
}

// ChangeOut is one change made by save_fact.
type ChangeOut struct {
	Event string `json:"event"`
	ID    string `json:"id"`
	Text  string `json:"text"`
}

// SavedOut is what save_fact changed.
type SavedOut struct {
	OK      bool        `json:"ok"`
	Changes []ChangeOut `json:"changes"`
	Error   string      `json:"error,omitempty"`
}

// ResultOut is the outcome of delete_fact and set_core.
type ResultOut struct {
	OK    bool   `json:"ok"`
	ID    string `json:"id"`
	Error string `json:"error,omitempty"`
}

func clamp(v, def, hi int) int {
	if v <= 0 {
		return def
	}
	return min(v, hi)
}

// AddTools adds the memory tools, working on the given experts, to an MCP
// server. Each expert keeps its own kind of facts (its prompts decide which);
// the tools name the expert of every fact.
func (m *Memory) AddTools(srv *mcp.Server, experts []string, key logs.Attr, log *slog.Logger) {
	var about []string
	for _, name := range experts {
		e, err := m.Expert(context.Background(), name)
		if err != nil {
			continue
		}
		if e.Description != "" {
			about = append(about, name+" ("+e.Description+")")
		} else {
			about = append(about, name)
		}
	}
	if len(about) == 0 {
		return
	}
	experts = slices.Clone(experts)
	who := " Experts: " + strings.Join(about, ", ") + "."
	// pick resolves the optional expert argument: one of the key's experts,
	// or all of them when empty.
	pick := func(name string) ([]string, error) {
		if name == "" {
			return experts, nil
		}
		if !slices.Contains(experts, name) {
			return nil, fmt.Errorf("no expert %q here; use one of: %s", name, strings.Join(experts, ", "))
		}
		return []string{name}, nil
	}
	// owned finds a fact of one of the key's experts by its id or short id.
	owned := func(ctx context.Context, ref string) (Fact, bool) {
		f, err := m.FindFact(ctx, experts, ref)
		return f, err == nil
	}

	mcp.AddTool(srv, &mcp.Tool{Name: ToolPrefix + "list_facts",
		Description: "List remembered facts about the user, newest first (use it for \"what do you know about me\"). core_only=true lists only core facts." + who},
		func(ctx context.Context, _ *mcp.CallToolRequest, in listIn) (*mcp.CallToolResult, FactsOut, error) {
			out := FactsOut{Facts: []FactOut{}}
			names, err := pick(in.Expert)
			if err != nil {
				return nil, out, err
			}
			limit := clamp(in.Limit, 100, 1000)
			var facts []Fact
			for _, name := range names {
				fs, err := m.Facts(ctx, name, in.CoreOnly, limit)
				if err != nil {
					return nil, out, err
				}
				facts = append(facts, fs...)
			}
			sort.SliceStable(facts, func(i, j int) bool { return facts[i].Updated.After(facts[j].Updated) })
			for _, f := range facts[:min(len(facts), limit)] {
				out.Facts = append(out.Facts, factOut(f, false))
			}
			return nil, out, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: ToolPrefix + "search_facts",
		Description: "Find remembered facts about the user by meaning; returns facts with similarity scores, best first." + who},
		func(ctx context.Context, _ *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, FactsOut, error) {
			out := FactsOut{Facts: []FactOut{}}
			names, err := pick(in.Expert)
			if err != nil {
				return nil, out, err
			}
			facts, err := m.Search(logs.WithCall(ctx, logs.Attr{Purpose: logs.PurposeSearch, KeyID: key.KeyID, KeyName: key.KeyName, Experts: names}), names, in.Query, clamp(in.Limit, 10, 100), -1)
			for _, f := range facts {
				out.Facts = append(out.Facts, factOut(f, true))
			}
			if err != nil {
				log.Warn("memory tool search failed", "err", errType(err))
				return nil, out, errors.New("memory search is unavailable, try again later")
			}
			return nil, out, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: ToolPrefix + "save_fact",
		Description: "Remember a fact about the user — only when the user explicitly asks you to remember or save something. Everything the user says in the chat is remembered automatically after each message: do not call this on your own initiative, or the same fact is stored twice. The text goes through the same extraction as chat messages: it is phrased as a fact about the user and merged with or replaces an existing fact on the same subject (no duplicates). core=true also makes it a core fact, added to every chat. Takes several seconds. expert names the expert that remembers it; it may be left out only when there is one." + who},
		func(ctx context.Context, _ *mcp.CallToolRequest, in saveIn) (*mcp.CallToolResult, SavedOut, error) {
			name := in.Expert
			if name == "" && len(experts) == 1 {
				name = experts[0]
			}
			if name == "" {
				return nil, SavedOut{Changes: []ChangeOut{}, Error: "say which expert remembers it: " + strings.Join(experts, ", ")}, nil
			}
			if _, err := pick(name); err != nil {
				return nil, SavedOut{Changes: []ChangeOut{}, Error: err.Error()}, nil
			}
			changes, err := m.Save(logs.WithCall(ctx, key), name, in.Text, in.Core)
			if err != nil {
				log.Warn("memory tool save failed", "err", errType(err))
				msg := "memory is unavailable, try again later"
				if errors.Is(err, ErrFormat) {
					msg = "the memory model gave an unusable answer, try again"
				}
				return nil, SavedOut{Changes: []ChangeOut{}, Error: msg}, nil
			}
			out := SavedOut{OK: true, Changes: []ChangeOut{}}
			for _, c := range changes {
				out.Changes = append(out.Changes, ChangeOut{Event: c.Event, ID: c.ID, Text: c.Text})
			}
			return nil, out, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: ToolPrefix + "update_fact",
		Description: "Replace the text of a remembered fact, exactly as given — to correct it or add a detail when the user asks. Give the whole new text, not only the change. The fact stays with its expert."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in editIn) (*mcp.CallToolResult, ResultOut, error) {
			f, ok := owned(ctx, in.FactID)
			if !ok {
				return nil, ResultOut{ID: in.FactID, Error: "no such fact"}, nil
			}
			if err := m.EditFact(logs.WithCall(ctx, key), f.Expert, f.ID, in.Text); err != nil {
				log.Warn("memory tool update failed", "err", errType(err))
				msg := "memory is unavailable, try again later"
				if strings.Contains(err.Error(), "1-1500") {
					msg = err.Error()
				}
				return nil, ResultOut{ID: f.ID, Error: msg}, nil
			}
			return nil, ResultOut{OK: true, ID: f.ID}, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: ToolPrefix + "delete_fact",
		Description: "Delete a remembered fact by its id — when the user asks to forget it."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, ResultOut, error) {
			f, ok := owned(ctx, in.FactID)
			if !ok {
				return nil, ResultOut{ID: in.FactID, Error: "no such fact"}, nil
			}
			if err := m.DeleteFact(ctx, f.Expert, f.ID); err != nil {
				return nil, ResultOut{ID: in.FactID, Error: "no such fact"}, nil
			}
			return nil, ResultOut{OK: true, ID: in.FactID}, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: ToolPrefix + "set_core",
		Description: "Mark a fact as core (always added to chats) with core=true, or remove the mark with core=false."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in coreIn) (*mcp.CallToolResult, ResultOut, error) {
			f, ok := owned(ctx, in.FactID)
			if !ok {
				return nil, ResultOut{ID: in.FactID, Error: "no such fact"}, nil
			}
			if err := m.SetCore(ctx, f.Expert, f.ID, in.Core); err != nil {
				return nil, ResultOut{ID: in.FactID, Error: "no such fact"}, nil
			}
			return nil, ResultOut{OK: true, ID: in.FactID}, nil
		})
}
