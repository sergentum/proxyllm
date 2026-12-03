package ui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"proxyllm/internal/logs"
	"proxyllm/internal/store"
)

// periods of the logs and costs pages.
var periods = []struct{ ID, Label string }{
	{"today", "Today"}, {"7d", "7 days"}, {"30d", "30 days"}, {"all", "All time"},
}

func periodSince(p string, now time.Time) time.Time {
	switch p {
	case "today":
		y, m, d := now.Date()
		return time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	case "7d":
		return now.Add(-7 * 24 * time.Hour)
	case "30d":
		return now.Add(-30 * 24 * time.Hour)
	}
	return time.Time{}
}

// callFilter reads the filter of the logs and costs pages from the query.
func callFilter(r *http.Request, defPeriod string) (logs.Filter, string) {
	q := r.URL.Query()
	period := q.Get("period")
	if period == "" {
		period = defPeriod
	}
	f := logs.Filter{
		Chat:       strings.TrimSpace(q.Get("chat")),
		Key:        q.Get("key"),
		Purpose:    q.Get("purpose"),
		Model:      q.Get("model"),
		Since:      periodSince(period, time.Now()),
		ErrorsOnly: q.Get("errors") == "1",
	}
	f.Before, _ = strconv.ParseInt(q.Get("before"), 10, 64)
	return f, period
}

// filterQuery is the page's query without paging, for links.
func filterQuery(r *http.Request) url.Values {
	q := url.Values{}
	for k, v := range r.URL.Query() {
		if k != "before" && k != "msg" && k != "err" && k != "id" && len(v) > 0 && v[0] != "" {
			q.Set(k, v[0])
		}
	}
	return q
}

// msgView is one message of a request or a response.
type msgView struct {
	Role string
	Text string
}

// callView is a call with its texts laid out for the page.
type callView struct {
	logs.Call
	In     []msgView
	Params string // the rest of the request
	Out    []msgView
}

func viewCall(c logs.Call) callView {
	v := callView{Call: c}
	if !c.HasText {
		return v
	}
	v.In, v.Params = viewRequest(c.Request)
	v.Out = viewResponse(c.Response)
	return v
}

// viewRequest splits a request body into its messages (or embedding
// inputs) and its other parameters.
func viewRequest(body string) ([]msgView, string) {
	var req map[string]json.RawMessage
	if json.Unmarshal([]byte(body), &req) != nil {
		return []msgView{{Role: "raw", Text: body}}, ""
	}
	var out []msgView
	if raw, ok := req["messages"]; ok {
		var msgs []json.RawMessage
		_ = json.Unmarshal(raw, &msgs)
		for _, m := range msgs {
			out = append(out, viewMessage(m))
		}
		delete(req, "messages")
	}
	if raw, ok := req["input"]; ok {
		var one string
		var many []string
		switch {
		case json.Unmarshal(raw, &one) == nil:
			out = append(out, msgView{Role: "input", Text: one})
		case json.Unmarshal(raw, &many) == nil:
			for i, s := range many {
				out = append(out, msgView{Role: fmt.Sprintf("input %d", i+1), Text: s})
			}
		default:
			out = append(out, msgView{Role: "input", Text: string(raw)})
		}
		delete(req, "input")
	}
	return out, pretty(req)
}

// viewMessage reads a chat message: its text (text parts joined, other
// parts as JSON), tool calls and the tool call it answers.
func viewMessage(raw json.RawMessage) msgView {
	var m struct {
		Role       string          `json:"role"`
		Name       string          `json:"name"`
		Content    json.RawMessage `json:"content"`
		Reasoning  string          `json:"reasoning"`
		ToolCalls  json.RawMessage `json:"tool_calls"`
		ToolCallID string          `json:"tool_call_id"`
	}
	if json.Unmarshal(raw, &m) != nil {
		return msgView{Role: "?", Text: string(raw)}
	}
	v := msgView{Role: m.Role}
	if m.Name != "" {
		v.Role += " · " + m.Name
	}
	if m.ToolCallID != "" {
		v.Role += " · " + m.ToolCallID
	}
	var parts []string
	if m.Reasoning != "" {
		parts = append(parts, "[reasoning]\n"+m.Reasoning)
	}
	if t := contentText(m.Content); t != "" {
		parts = append(parts, t)
	}
	if len(m.ToolCalls) > 0 && string(m.ToolCalls) != "null" {
		parts = append(parts, "[tool calls]\n"+toolCalls(m.ToolCalls))
	}
	v.Text = strings.Join(parts, "\n\n")
	return v
}

// contentText is a message content: a string, or the parts of a list.
func contentText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []map[string]json.RawMessage
	if json.Unmarshal(raw, &parts) != nil {
		return string(raw)
	}
	var out []string
	for _, p := range parts {
		var typ, text string
		_ = json.Unmarshal(p["type"], &typ)
		switch {
		case typ == "text" && json.Unmarshal(p["text"], &text) == nil:
			out = append(out, text)
		case typ == "image_url":
			var img struct {
				URL string `json:"url"`
			}
			_ = json.Unmarshal(p["image_url"], &img)
			out = append(out, img.URL)
		default:
			b, _ := json.Marshal(p)
			out = append(out, string(b))
		}
	}
	return strings.Join(out, "\n")
}

// toolCalls renders OpenAI tool calls as "name(arguments)" lines.
func toolCalls(raw json.RawMessage) string {
	var calls []struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Args     string `json:"arguments"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &calls) != nil {
		return string(raw)
	}
	var out []string
	for _, c := range calls {
		name, args := c.Function.Name, c.Function.Arguments
		if name == "" {
			name, args = c.Name, c.Args
		}
		out = append(out, name+"("+args+")")
	}
	return strings.Join(out, "\n")
}

// viewResponse reads a response: a chat completion, an assembled stream, an
// embeddings summary, or anything else as JSON or text.
func viewResponse(body string) []msgView {
	var r map[string]json.RawMessage
	if json.Unmarshal([]byte(body), &r) != nil {
		return []msgView{{Role: "raw", Text: body}}
	}
	var out []msgView
	if raw, ok := r["choices"]; ok {
		var choices []struct {
			Message      json.RawMessage `json:"message"`
			FinishReason string          `json:"finish_reason"`
		}
		_ = json.Unmarshal(raw, &choices)
		for _, c := range choices {
			m := viewMessage(c.Message)
			if c.FinishReason != "" {
				m.Role += " · " + c.FinishReason
			}
			out = append(out, m)
		}
		delete(r, "choices")
	} else if _, ok := r["content"]; ok { // an assembled stream
		var a logs.Assembled
		_ = json.Unmarshal([]byte(body), &a)
		role := "assistant (stream)"
		if a.FinishReason != "" {
			role += " · " + a.FinishReason
		}
		var parts []string
		if a.Reasoning != "" {
			parts = append(parts, "[reasoning]\n"+a.Reasoning)
		}
		if a.Content != "" {
			parts = append(parts, a.Content)
		}
		for _, t := range a.ToolCalls {
			parts = append(parts, "[tool call] "+t.Name+"("+t.Arguments+")")
		}
		out = append(out, msgView{Role: role, Text: strings.Join(parts, "\n\n")})
		for _, k := range []string{"content", "reasoning", "tool_calls", "finish_reason"} {
			delete(r, k)
		}
	}
	if rest := pretty(r); rest != "" && rest != "{}" {
		role := "response"
		if len(out) > 0 {
			role = "details"
		}
		out = append(out, msgView{Role: role, Text: rest})
	}
	return out
}

func pretty(v map[string]json.RawMessage) string {
	if len(v) == 0 {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	var buf bytes.Buffer
	if json.Indent(&buf, b, "", "  ") != nil {
		return string(b)
	}
	return buf.String()
}

func (u *UI) logsPage(w http.ResponseWriter, r *http.Request, user store.User) {
	ctx := r.Context()
	f, period := callFilter(r, "all")
	f.Limit = 30
	var calls []logs.Call
	var err error
	if id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64); id > 0 {
		var c logs.Call
		if c, err = u.calls.Get(ctx, id); err == nil {
			calls = []logs.Call{c}
		}
	} else {
		calls, err = u.calls.List(ctx, f, true)
	}
	if err != nil {
		u.fail(w, err)
		return
	}
	views := make([]callView, len(calls))
	for i, c := range calls {
		views[i] = viewCall(c)
	}
	choices, err := u.calls.Choices(ctx)
	if err != nil {
		u.fail(w, err)
		return
	}
	enabled, days := u.calls.Settings()
	var next string
	if len(calls) == f.Limit {
		q := filterQuery(r)
		q.Set("before", strconv.FormatInt(calls[len(calls)-1].ID, 10))
		next = q.Encode()
	}
	u.render(w, "logs", u.data(r, user, map[string]any{"Calls": views, "Filter": f, "Period": period, "Periods": periods,
		"Purposes": logs.Purposes, "Choices": choices, "Enabled": enabled, "KeepDays": days, "Next": next,
		"Paged": f.Before > 0, "First": filterQuery(r).Encode(), "Single": r.URL.Query().Get("id") != ""}))
}

func (u *UI) saveLogSettings(w http.ResponseWriter, r *http.Request, _ store.User) {
	days := formInt(r, "keep_days")
	if days < 0 || days > 3650 {
		u.back(w, r, "/ui/logs", "", "Keep texts: 0 to 3650 days")
		return
	}
	enabled := r.FormValue("enabled") == "1"
	if err := u.calls.SetSettings(r.Context(), enabled, days); err != nil {
		u.fail(w, err)
		return
	}
	u.calls.Purge()
	msg := "Journal is off: only costs are recorded"
	if enabled && days > 0 {
		msg = fmt.Sprintf("Journal is on: texts are kept %d days", days)
	}
	u.back(w, r, "/ui/logs", msg, "")
}

func (u *UI) deleteLogTexts(w http.ResponseWriter, r *http.Request, _ store.User) {
	if err := u.calls.DeleteTexts(r.Context()); err != nil {
		u.fail(w, err)
		return
	}
	u.back(w, r, "/ui/logs", "All texts deleted; costs are kept", "")
}

func (u *UI) costsPage(w http.ResponseWriter, r *http.Request, user store.User) {
	ctx := r.Context()
	f, period := callFilter(r, "30d")
	sum, err := u.calls.Summarize(ctx, f)
	if err != nil {
		u.fail(w, err)
		return
	}
	f.Limit = 200
	calls, err := u.calls.List(ctx, f, false)
	if err != nil {
		u.fail(w, err)
		return
	}
	choices, err := u.calls.Choices(ctx)
	if err != nil {
		u.fail(w, err)
		return
	}
	var next string
	if len(calls) == f.Limit {
		q := filterQuery(r)
		q.Set("before", strconv.FormatInt(calls[len(calls)-1].ID, 10))
		next = q.Encode()
	}
	u.render(w, "costs", u.data(r, user, map[string]any{"Summary": sum, "Calls": calls, "Filter": f, "Period": period,
		"Periods": periods, "Purposes": logs.Purposes, "Choices": choices, "Next": next, "Paged": f.Before > 0,
		"First": filterQuery(r).Encode()}))
}

// usd renders a cost: "$0.0012", "—" when unknown.
func usd(c float64, source string) string {
	if source == "" && c == 0 {
		return "—"
	}
	s := money(c)
	if source == "estimate" {
		s = "≈" + s
	}
	return s
}

// money renders a sum of USD; small amounts keep two significant digits
// ($0.0000017), so they never show as $0.000000.
func money(c float64) string {
	switch {
	case c == 0:
		return "$0"
	case c >= 1:
		return "$" + strconv.FormatFloat(c, 'f', 2, 64)
	case c >= 0.01:
		return "$" + strconv.FormatFloat(c, 'f', 4, 64)
	}
	digits := 1 - int(math.Floor(math.Log10(c))) // two significant digits
	return "$" + strconv.FormatFloat(c, 'f', min(digits, 12), 64)
}

// ms renders a duration in milliseconds or seconds.
func ms(d time.Duration) string {
	if d < time.Second {
		return strconv.FormatInt(d.Milliseconds(), 10) + " ms"
	}
	return strconv.FormatFloat(d.Seconds(), 'f', 1, 64) + " s"
}
