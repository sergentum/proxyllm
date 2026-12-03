package memory

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
)

// Experts with the prompts of 1.3.0, never edited, get the current defaults on
// start; an edited prompt is left as it is.
func TestUpgradePrompts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.db")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m, err := Open(path, nil, log, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, q := range []struct{ sql, a, b string }{
		{`UPDATE memory_experts SET extract_prompt = ?, update_prompt = ? WHERE name = 'general'`, legacyDefaultExtractPrompt130, legacyDefaultUpdatePrompt130},
		{`UPDATE memory_experts SET update_prompt = ?, extract_prompt = ? WHERE name = 'psychology'`, legacyPsychologyUpdatePrompt130, "MY OWN PROMPT"},
		{`UPDATE memory_experts SET update_prompt = ?, chat_prompt = ? WHERE name = 'finance'`, legacyFinanceUpdatePrompt130 + " edited", FinanceChatPrompt},
	} {
		if _, err := m.db.ExecContext(ctx, q.sql, q.a, q.b); err != nil {
			t.Fatal(err)
		}
	}
	m.Close()

	m, err = Open(path, nil, log, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	g, _ := m.Expert(ctx, "general")
	p, _ := m.Expert(ctx, PsychologyExpert)
	f, _ := m.Expert(ctx, FinanceExpert)
	if g.ExtractPrompt != DefaultExtractPrompt || g.UpdatePrompt != DefaultUpdatePrompt {
		t.Fatal("general kept the old default prompts")
	}
	if p.UpdatePrompt != PsychologyUpdatePrompt || p.ExtractPrompt != "MY OWN PROMPT" {
		t.Fatalf("psychology: update upgraded=%v, extract %q", p.UpdatePrompt == PsychologyUpdatePrompt, p.ExtractPrompt)
	}
	if f.UpdatePrompt != legacyFinanceUpdatePrompt130+" edited" {
		t.Fatal("an edited prompt was replaced")
	}
}

// The update prompt asks for the changes only, so a large memory fits into the answer.
func TestUpdatePromptAsksForChangesOnly(t *testing.T) {
	p := buildUpdatePrompt(DefaultUpdatePrompt, []oldMemory{{ID: "0", Text: "The user's cat is Barsik"}}, []string{"The user's cat is 8"})
	for _, want := range []string{"Return only the changes", "leave out every stored entry that stays as it is", `{"memory": []}`} {
		if !strings.Contains(p, want) {
			t.Fatalf("update prompt lacks %q", want)
		}
	}
}
