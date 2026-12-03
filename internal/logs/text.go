package logs

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Clip cuts s to MaxText, saying how much was left out.
func Clip(s string) string {
	if len(s) <= MaxText {
		return s
	}
	cut := MaxText
	for cut > 0 && cut > MaxText-4 && !utf8Start(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n…[truncated, %d KB more]", (len(s)-cut+1023)/1024)
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// StripMedia returns a JSON body with inline files (data: URLs, as images
// are sent in chat messages) replaced by a short mark: "[image, 120 KB]".
// A body that is not JSON is returned as it is.
func StripMedia(body []byte) string {
	if !bytes.Contains(body, []byte(`"data:`)) {
		return string(body)
	}
	var v any
	if json.Unmarshal(body, &v) != nil {
		return string(body)
	}
	out, err := json.Marshal(strip(v))
	if err != nil {
		return string(body)
	}
	return string(out)
}

func strip(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			x[k] = strip(e)
		}
	case []any:
		for i, e := range x {
			x[i] = strip(e)
		}
	case string:
		if strings.HasPrefix(x, "data:") && len(x) > 256 {
			kind := "file"
			if strings.HasPrefix(x, "data:image/") {
				kind = "image"
			} else if strings.HasPrefix(x, "data:audio/") {
				kind = "audio"
			}
			return fmt.Sprintf("[%s, %d KB]", kind, (len(x)+1023)/1024)
		}
	}
	return v
}

// Usage is what a provider says a call used.
type Usage struct {
	Has        bool
	Prompt     int
	Completion int
	Cost       float64
	HasCost    bool
}

// ParseUsage reads an OpenAI-style usage object (OpenRouter adds cost).
func ParseUsage(raw json.RawMessage) Usage {
	var u struct {
		Prompt     *int     `json:"prompt_tokens"`
		Completion *int     `json:"completion_tokens"`
		Total      *int     `json:"total_tokens"`
		Cost       *float64 `json:"cost"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &u) != nil {
		return Usage{}
	}
	var out Usage
	if u.Prompt != nil {
		out.Has, out.Prompt = true, *u.Prompt
	} else if u.Total != nil {
		out.Has, out.Prompt = true, *u.Total
	}
	if u.Completion != nil {
		out.Has, out.Completion = true, *u.Completion
	}
	if u.Cost != nil {
		out.Cost, out.HasCost = *u.Cost, true
	}
	return out
}

// UsageOf reads the usage object of a JSON response body.
func UsageOf(body []byte) Usage {
	var r struct {
		Usage json.RawMessage `json:"usage"`
	}
	_ = json.Unmarshal(body, &r)
	return ParseUsage(r.Usage)
}

// Price sets the call's tokens and cost: the provider's cost when given,
// else tokens times the model's per-token prices ("" when unknown).
func (c *Call) Price(u Usage, pricePrompt, priceCompletion string) {
	c.PromptTokens, c.CompletionTokens = u.Prompt, u.Completion
	if u.HasCost {
		c.Cost, c.CostSource = u.Cost, "provider"
		return
	}
	if !u.Has {
		return
	}
	pp, err1 := strconv.ParseFloat(pricePrompt, 64)
	pc, err2 := strconv.ParseFloat(priceCompletion, 64)
	if err1 != nil || pp < 0 || (u.Completion > 0 && (err2 != nil || pc < 0)) {
		return
	}
	c.Cost = float64(u.Prompt)*pp + float64(u.Completion)*max(pc, 0)
	c.CostSource = "estimate"
}

// EmbeddingsText is an embeddings response without the vectors: how many,
// their size, and the rest of the body (usage, model).
func EmbeddingsText(body []byte) string {
	var r map[string]json.RawMessage
	if json.Unmarshal(body, &r) != nil {
		return string(body)
	}
	var data []struct {
		Embedding []json.RawMessage `json:"embedding"`
	}
	_ = json.Unmarshal(r["data"], &data)
	dims := 0
	if len(data) > 0 {
		dims = len(data[0].Embedding)
	}
	r["data"], _ = json.Marshal(fmt.Sprintf("[%d vectors × %d dimensions]", len(data), dims))
	out, _ := json.Marshal(r)
	return string(out)
}

// Assembled is a streamed chat response put back together.
type Assembled struct {
	Model        string          `json:"model,omitempty"`
	Content      string          `json:"content"`
	Reasoning    string          `json:"reasoning,omitempty"`
	ToolCalls    []ToolCall      `json:"tool_calls,omitempty"`
	FinishReason string          `json:"finish_reason,omitempty"`
	Error        json.RawMessage `json:"error,omitempty"`
	Usage        json.RawMessage `json:"usage,omitempty"`
}

// ToolCall is a tool call of a streamed response.
type ToolCall struct {
	ID        string `json:"id,omitempty"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Assemble puts a server-sent-events chat stream back together: the text,
// reasoning, tool calls, finish reason and usage of the first choice.
func Assemble(stream []byte) Assembled {
	var a Assembled
	var content, reasoning strings.Builder
	calls := map[int]*ToolCall{}
	var order []int
	sc := bufio.NewScanner(bytes.NewReader(stream))
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		data, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		data = bytes.TrimSpace(data)
		if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
			continue
		}
		var ch struct {
			Model   string          `json:"model"`
			Error   json.RawMessage `json:"error"`
			Usage   json.RawMessage `json:"usage"`
			Choices []struct {
				Index        int     `json:"index"`
				FinishReason *string `json:"finish_reason"`
				Delta        struct {
					Content          *string `json:"content"`
					Reasoning        *string `json:"reasoning"`
					ReasoningContent *string `json:"reasoning_content"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal(data, &ch) != nil {
			continue
		}
		if ch.Model != "" {
			a.Model = ch.Model
		}
		if len(ch.Error) > 0 && string(ch.Error) != "null" {
			a.Error = ch.Error
		}
		if len(ch.Usage) > 0 && string(ch.Usage) != "null" {
			a.Usage = ch.Usage
		}
		for _, c := range ch.Choices {
			if c.Index != 0 {
				continue
			}
			d := c.Delta
			if d.Content != nil {
				content.WriteString(*d.Content)
			}
			if d.Reasoning != nil {
				reasoning.WriteString(*d.Reasoning)
			} else if d.ReasoningContent != nil {
				reasoning.WriteString(*d.ReasoningContent)
			}
			for _, tc := range d.ToolCalls {
				t := calls[tc.Index]
				if t == nil {
					t = &ToolCall{}
					calls[tc.Index] = t
					order = append(order, tc.Index)
				}
				if tc.ID != "" {
					t.ID = tc.ID
				}
				t.Name += tc.Function.Name
				t.Arguments += tc.Function.Arguments
			}
			if c.FinishReason != nil && *c.FinishReason != "" {
				a.FinishReason = *c.FinishReason
			}
		}
	}
	a.Content, a.Reasoning = content.String(), reasoning.String()
	for _, i := range order {
		a.ToolCalls = append(a.ToolCalls, *calls[i])
	}
	return a
}

// JSON is the assembled response as JSON.
func (a Assembled) JSON() string {
	out, _ := json.Marshal(a)
	return string(out)
}
