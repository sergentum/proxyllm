package memory

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Checks applied to a user message before it may reach the extraction model
// (ported from memory-svc's filters.py).

var (
	// Go's \b is ASCII-only, so word boundaries around Cyrillic are spelled out.
	rememberRe  = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:запомни(?:те)?|remember)(?:$|[^\p{L}\p{N}_])`)
	fenceRe     = regexp.MustCompile("(?s)```.*?(?:```|$)")
	inlineRe    = regexp.MustCompile("`[^`\n]+`")
	codeLineRe  = regexp.MustCompile(`^\s*(?:(?:def|class|import|from\s+\S+\s+import|function|const|let|var|return|public|private|package|#include|using|fn|func|SELECT|INSERT|UPDATE\s+\S+\s+SET|DELETE\s+FROM|CREATE\s+TABLE)\b|[$>]\s|>>>\s|</?[\p{L}\p{N}_]+[\s>/]|[\p{L}\p{N}_.\[\]"']+\s*(?:=|:=|\+=|->|=>)\s*\S)`)
	codeLineEnd = regexp.MustCompile(`[;{}]\s*$`)
	// Replies that carry no fact even with the assistant's message as context.
	ackRe = regexp.MustCompile(`(?i)^(?:ок(?:ей)?|ok(?:ay)?|спасибо|спс|благодарю|понятно|ясно|хорошо|отлично|супер|класс|круто|ага|угу|thanks|thank you|got it|cool|nice|👍|🙏)[\s!.,)👍🙏]*$`)
)

// contextChars is how much of the assistant message a reply refers to is kept.
const contextChars = 500

// Verdict says whether to remember a message, and how.
type Verdict struct {
	Store      bool
	Importance string // "high" for explicit "remember" requests (core), else "normal"
	Reason     string // why not stored
}

// IsRememberRequest reports an explicit "remember"/"запомни" in text.
func IsRememberRequest(text string) bool { return rememberRe.MatchString(text) }

func nonSpace(s string) int {
	n := 0
	for _, r := range s {
		if !unicode.IsSpace(r) {
			n++
		}
	}
	return n
}

// CodeShare is the share of non-blank characters that look like code
// (fenced blocks, inline code, code-like lines).
func CodeShare(text string) float64 {
	total := nonSpace(text)
	if total == 0 {
		return 0
	}
	code := 0
	for _, b := range fenceRe.FindAllString(text, -1) {
		code += nonSpace(b)
	}
	rest := fenceRe.ReplaceAllString(text, "")
	for _, s := range inlineRe.FindAllString(rest, -1) {
		code += nonSpace(s)
	}
	rest = inlineRe.ReplaceAllString(rest, "")
	for _, line := range strings.Split(rest, "\n") {
		if codeLineRe.MatchString(line) || codeLineEnd.MatchString(line) {
			code += nonSpace(line)
		}
	}
	return min(float64(code)/float64(total), 1)
}

// TrimContext cuts the assistant message a user replies to to about
// contextChars characters, keeping head and tail: offered options tend to
// come first, the question a short "yes" answers tends to come last.
func TrimContext(context string) string {
	context = strings.TrimSpace(context)
	if utf8.RuneCountInString(context) <= contextChars {
		return context
	}
	r := []rune(context)
	half := (contextChars - 3) / 2
	return strings.TrimRightFunc(string(r[:half]), unicode.IsSpace) + " … " + strings.TrimLeftFunc(string(r[len(r)-half:]), unicode.IsSpace)
}

// Judge decides whether a user message goes to extraction. "Remember"
// requests skip the minimum length (they are intentional), and so does a reply
// to an assistant message ("I'll take the second", "yes"), unless it is a bare
// acknowledgement. The maximum length and the code check always apply.
func Judge(text string, minChars, maxChars int, maxCodeShare float64, hasContext bool) Verdict {
	s := strings.TrimSpace(text)
	remember := IsRememberRequest(s)
	n := utf8.RuneCountInString(s)
	switch {
	case s == "":
		return Verdict{Reason: "empty"}
	case n > maxChars:
		return Verdict{Reason: "too_long"}
	case ackRe.MatchString(s):
		return Verdict{Reason: "acknowledgement"}
	case !remember && !hasContext && n < minChars:
		return Verdict{Reason: "too_short"}
	case CodeShare(s) > maxCodeShare:
		return Verdict{Reason: "mostly_code"}
	}
	if remember {
		return Verdict{Store: true, Importance: "high"}
	}
	return Verdict{Store: true, Importance: "normal"}
}
