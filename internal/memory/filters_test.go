package memory

import (
	"strings"
	"testing"
)

// Cases ported from memory-svc's filter tests.
func TestJudge(t *testing.T) {
	for _, c := range []struct {
		text       string
		context    bool
		store      bool
		importance string
		reason     string
	}{
		{"У меня есть кот Барсик, ему семь лет", false, true, "normal", ""},
		{"короткое", false, false, "", "too_short"},
		{"Беру второй", true, true, "normal", ""},
		{"да", true, true, "normal", ""},
		{"ок", true, false, "", "acknowledgement"},
		{"Спасибо!", true, false, "", "acknowledgement"},
		{"thanks 👍", true, false, "", "acknowledgement"},
		{"запомни: я не ем мясо", false, true, "high", ""},
		{"Запомните это", false, true, "high", ""},
		{"Remember that I live in Lisbon", false, true, "high", ""},
		{"напомни мне позже", false, false, "", "too_short"},
		{"   ", false, false, "", "empty"},
		{strings.Repeat("я люблю чай. ", 200), false, false, "", "too_long"},
		{"```python\ndef f(x):\n    return x * 2\n```\nпочему не работает", false, false, "", "mostly_code"},
		{"import os\nx = os.getcwd()\nprint(x);", false, false, "", "mostly_code"},
	} {
		v := Judge(c.text, 25, 1500, 0.5, c.context)
		if v.Store != c.store || v.Importance != c.importance || v.Reason != c.reason {
			t.Errorf("%q: got %+v", c.text, v)
		}
	}
}

func TestTrimContext(t *testing.T) {
	long := strings.Repeat("а", 300) + strings.Repeat("б", 300)
	got := TrimContext(long)
	if r := []rune(got); len(r) != 248*2+3 || !strings.HasPrefix(got, "ааа") || !strings.HasSuffix(got, "ббб") || !strings.Contains(got, " … ") {
		t.Fatalf("trim %d %q", len([]rune(got)), got[:20])
	}
	if TrimContext("  short  ") != "short" {
		t.Fatal("short context changed")
	}
}

func TestValidateAnswers(t *testing.T) {
	if f, ok := validateFacts(`{"facts": [{"fact": "A"}, " B ", ""]}`); !ok || len(f) != 2 || f[1] != "B" {
		t.Fatalf("facts %v %v", f, ok)
	}
	if _, ok := validateFacts(`{"facts": [1]}`); ok {
		t.Fatal("number fact accepted")
	}
	if f, ok := validateFacts("{\"facts\": [\"line\nbreak\"]}"); !ok || f[0] != "line\nbreak" {
		t.Fatalf("raw newline: %v %v", f, ok)
	}
	if a, ok := validateActions(`{"memory": [{"id": 0, "text": "x", "event": "update"}]}`); !ok || a[0].ID != "0" || a[0].Event != "UPDATE" {
		t.Fatalf("actions %+v %v", a, ok)
	}
	if _, ok := validateActions(`{"memory": [{"text": "x", "event": "DELETE"}]}`); ok {
		t.Fatal("DELETE without id accepted")
	}
	if _, ok := validateActions(`{"memory": [{"id": "1", "text": "x", "event": "MERGE"}]}`); ok {
		t.Fatal("unknown event accepted")
	}
}
