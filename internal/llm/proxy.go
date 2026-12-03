// Package llm is the OpenAI-compatible proxy: /v1/chat/completions,
// /v1/embeddings and /v1/models over the models of every enabled provider.
//
// A client sends a model's exposed name (the provider's model prefix plus the
// provider's model id). The proxy finds the provider, refuses disabled models
// (403) and unknown ones (404), puts the provider's own model id in the body
// and relays the request with the provider's key. Everything else in the body
// passes through untouched; streamed responses are relayed chunk by chunk.
//
// With memory switched on and memory experts for the request (the API key's
// experts, or the X-Memory-Expert header), each expert's memory is added to
// the system prompt and the user message is handed to every expert, which
// remembers what its prompts make relevant to it.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"proxyllm/internal/auth"
	"proxyllm/internal/logs"
	"proxyllm/internal/memory"
	"proxyllm/internal/providers"
	"proxyllm/internal/store"
)

// ChatIDHeader carries Open WebUI's chat id (with ENABLE_FORWARD_USER_INFO_HEADERS).
const ChatIDHeader = "X-OpenWebUI-Chat-Id"

// ExpertHeader chooses the memory experts of a request (comma-separated)
// instead of the key's experts.
const ExpertHeader = "X-Memory-Expert"

// skipPrefixes mark Open WebUI background tasks (titles, tags, follow-ups):
// not user messages, never enriched or remembered.
var skipPrefixes = []string{"### Task:"}

const maxBody = 32 << 20

// Proxy serves /v1/chat/completions, /v1/embeddings and /v1/models.
type Proxy struct {
	Store     *store.Store
	Providers *providers.Service
	Memory    *memory.Memory
	Calls     *logs.Log // records every call (nil: none)
	Log       *slog.Logger
}

// New returns the proxy.
func New(st *store.Store, ps *providers.Service, mem *memory.Memory, calls *logs.Log, log *slog.Logger) *Proxy {
	return &Proxy{Store: st, Providers: ps, Memory: mem, Calls: calls, Log: log}
}

// ChatCompletions handles POST /v1/chat/completions.
func (p *Proxy) ChatCompletions(w http.ResponseWriter, r *http.Request) {
	p.forward(w, r, "/chat/completions", true)
}

// Embeddings handles POST /v1/embeddings.
func (p *Proxy) Embeddings(w http.ResponseWriter, r *http.Request) {
	p.forward(w, r, "/embeddings", false)
}

func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, path string, chat bool) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		writeError(w, http.StatusBadRequest, "request body unreadable or too large")
		return
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		writeError(w, http.StatusBadRequest, "request body must be a JSON object")
		return
	}
	var name string
	if err := json.Unmarshal(body["model"], &name); err != nil || name == "" {
		writeError(w, http.StatusBadRequest, "model is required")
		return
	}
	rt, err := p.Providers.Resolve(r.Context(), name, true)
	switch {
	case errors.Is(err, providers.ErrUnknownModel):
		writeError(w, http.StatusNotFound, fmt.Sprintf("model %q does not exist", name))
		return
	case errors.Is(err, providers.ErrModelDisabled):
		writeError(w, http.StatusForbidden, fmt.Sprintf("model %q is disabled", name))
		return
	case err != nil:
		p.Log.Error("resolve model", "err", err)
		writeError(w, http.StatusInternalServerError, "cannot resolve model")
		return
	}
	body["model"], _ = json.Marshal(rt.Model.UpstreamID)
	key, _ := auth.KeyFrom(r.Context())
	rec := logs.Call{Start: time.Now(), Attr: logs.Attr{Purpose: logs.PurposeEmbeddings, KeyID: key.ID, KeyName: key.Name,
		ChatID: r.Header.Get(ChatIDHeader)}, Endpoint: logs.EndpointEmbeddings,
		Model: rt.Model.ExposedID, Provider: rt.Provider.Name, Upstream: rt.Model.UpstreamID}
	if chat {
		rec.Purpose, rec.Endpoint = logs.PurposeChat, logs.EndpointChat
		experts, status, msg := p.experts(r)
		if status != 0 {
			writeError(w, status, msg)
			return
		}
		rec.Experts = experts
		askUsage(body)
		if len(experts) > 0 {
			// The memory tools work on the key's experts: the block mentions
			// them only when they cover every expert of this chat.
			tools := key.MemoryTools
			for _, e := range experts {
				tools = tools && slices.Contains(key.MemoryExperts, e)
			}
			p.applyMemory(r, rec.Attr, memory.RecallOptions{Tools: tools}, body)
		}
	}
	out, err := json.Marshal(body)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "cannot encode request")
		return
	}
	if p.Calls.TextsOn() {
		rec.Request = logs.StripMedia(out)
	}
	p.relay(w, r, rt, path, out, rec)
}

// askUsage asks for token usage at the end of a stream
// (stream_options.include_usage) when the client did not say otherwise, so
// that streamed calls can be priced. Clients get one more chunk without
// choices, as the OpenAI API defines.
func askUsage(body map[string]json.RawMessage) {
	var stream bool
	if json.Unmarshal(body["stream"], &stream) != nil || !stream {
		return
	}
	opts := map[string]json.RawMessage{}
	if raw, ok := body["stream_options"]; ok && string(raw) != "null" {
		if json.Unmarshal(raw, &opts) != nil {
			return
		}
	}
	if _, ok := opts["include_usage"]; ok {
		return
	}
	opts["include_usage"] = json.RawMessage("true")
	body["stream_options"], _ = json.Marshal(opts)
}

// experts returns the memory experts of a chat request: X-Memory-Expert (a
// comma-separated list), else the key's experts; none when memory is off or
// the request has none. An unknown expert in the header is a client error;
// a key's expert that no longer exists is skipped.
func (p *Proxy) experts(r *http.Request) ([]string, int, string) {
	if p.Memory == nil || !p.Memory.Enabled(r.Context()) {
		return nil, 0, ""
	}
	if h := strings.TrimSpace(r.Header.Get(ExpertHeader)); h != "" {
		var out []string
		for _, name := range strings.Split(h, ",") {
			name = strings.TrimSpace(name)
			if name == "" || slices.Contains(out, name) {
				continue
			}
			if !p.Memory.ExpertExists(r.Context(), name) {
				return nil, http.StatusBadRequest, fmt.Sprintf("memory expert %q does not exist", name)
			}
			out = append(out, name)
		}
		return out, 0, ""
	}
	key, _ := auth.KeyFrom(r.Context())
	var out []string
	for _, name := range key.MemoryExperts {
		if p.Memory.ExpertExists(r.Context(), name) {
			out = append(out, name)
		}
	}
	return out, 0, ""
}

// applyMemory adds the experts' memory to the system prompt and hands the
// user message over to every expert to be remembered. Any memory failure is logged without content
// and the chat goes on without memory.
func (p *Proxy) applyMemory(r *http.Request, who logs.Attr, o memory.RecallOptions, body map[string]json.RawMessage) {
	experts := who.Experts
	defer func() {
		if rec := recover(); rec != nil {
			p.Log.Error("memory hook panicked", "panic", fmt.Sprint(rec))
		}
	}()
	var messages []json.RawMessage
	if err := json.Unmarshal(body["messages"], &messages); err != nil || len(messages) == 0 {
		return
	}
	last := parseMessage(messages[len(messages)-1])
	if last.Role != "user" {
		return // a tool result or assistant turn: this turn was already handled
	}
	query := strings.TrimSpace(last.Text)
	if query == "" {
		return
	}
	for _, s := range skipPrefixes {
		if strings.HasPrefix(query, s) {
			return
		}
	}

	recall := who
	recall.Purpose = logs.PurposeRecall
	ctx, cancel := context.WithTimeout(logs.WithCall(r.Context(), recall), 15*time.Second)
	block, err := p.Memory.Recall(ctx, experts, query, o)
	cancel()
	if err != nil {
		p.Log.Warn("memory recall failed", "err", err.Error())
	}
	if block != "" {
		if injected, err := inject(messages, block); err == nil {
			body["messages"] = injected
		}
	}

	chatID := who.ChatID
	var replyTo string
	if len(messages) >= 2 {
		if prev := parseMessage(messages[len(messages)-2]); prev.Role == "assistant" {
			replyTo = strings.TrimSpace(prev.Text)
		}
	}
	go func() {
		ctx, cancel := context.WithTimeout(logs.WithCall(context.Background(), who), 15*time.Second)
		defer cancel()
		for _, expert := range experts {
			if _, err := p.Memory.Remember(ctx, expert, query, chatID, replyTo); err != nil {
				p.Log.Warn("memory remember failed", "expert", expert, "err", err.Error())
			}
		}
	}()
}

type message struct {
	Role string
	Text string
}

// parseMessage reads a chat message's role and plain text (string content or
// the text parts of a list).
func parseMessage(raw json.RawMessage) message {
	var m struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &m) != nil {
		return message{}
	}
	var s string
	if json.Unmarshal(m.Content, &s) == nil {
		return message{Role: m.Role, Text: s}
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(m.Content, &parts) == nil {
		texts := make([]string, 0, len(parts))
		for _, part := range parts {
			if part.Type == "text" {
				texts = append(texts, part.Text)
			}
		}
		return message{Role: m.Role, Text: strings.Join(texts, "\n")}
	}
	return message{Role: m.Role}
}

// inject appends block to a leading system message with string content, or
// puts a new system message first.
func inject(messages []json.RawMessage, block string) (json.RawMessage, error) {
	var first map[string]json.RawMessage
	if json.Unmarshal(messages[0], &first) == nil {
		var role, content string
		if json.Unmarshal(first["role"], &role) == nil && role == "system" &&
			json.Unmarshal(first["content"], &content) == nil {
			first["content"], _ = json.Marshal(content + "\n\n" + block)
			updated, err := json.Marshal(first)
			if err != nil {
				return nil, err
			}
			out := append([]json.RawMessage{updated}, messages[1:]...)
			return json.Marshal(out)
		}
	}
	sys, err := json.Marshal(map[string]string{"role": "system", "content": block})
	if err != nil {
		return nil, err
	}
	return json.Marshal(append([]json.RawMessage{sys}, messages...))
}

// relay sends body to the route's provider and copies the response back,
// flushing every chunk so server-sent events arrive as they are produced.
// The response is also kept (up to a limit) to record the call.
func (p *Proxy) relay(w http.ResponseWriter, r *http.Request, rt providers.Route, path string, body []byte, rec logs.Call) {
	resp, err := p.Providers.Request(r.Context(), rt, path, body, "", r.Header.Get("Accept"))
	if err != nil {
		rec.Error = "provider unavailable: " + providers.ErrType(err)
		if r.Context().Err() != nil {
			rec.Error = "client went away"
		} else {
			p.Log.Warn("upstream request failed", "provider", rt.Provider.Name, "err", providers.ErrType(err))
			writeError(w, http.StatusBadGateway, "provider "+rt.Provider.Name+" unavailable")
		}
		rec.Duration = time.Since(rec.Start)
		p.Calls.Record(rec)
		return
	}
	defer resp.Body.Close()
	rec.Status = resp.StatusCode
	rec.Stream = strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
	var kept bytes.Buffer
	full := false
	defer func() {
		rec.Duration = time.Since(rec.Start)
		p.record(rt, &rec, kept.Bytes(), full)
	}()
	for _, h := range []string{"Content-Type", "Cache-Control"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 16<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if rec.TTFB == 0 && rec.Stream {
				rec.TTFB = time.Since(rec.Start)
			}
			if kept.Len()+n <= maxKept {
				kept.Write(buf[:n])
			} else {
				full = true
			}
			if _, werr := w.Write(buf[:n]); werr != nil {
				rec.Error = "client went away"
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && r.Context().Err() == nil {
				rec.Error = "stream broken: " + providers.ErrType(err)
				p.Log.Warn("upstream stream broken", "provider", rt.Provider.Name, "err", providers.ErrType(err))
			} else if !errors.Is(err, io.EOF) {
				rec.Error = "client went away"
			}
			return
		}
	}
}

// maxKept is how much of a response is kept to record the call.
const maxKept = 16 << 20

// record prices the relayed call from its response and records it.
func (p *Proxy) record(rt providers.Route, rec *logs.Call, resp []byte, full bool) {
	if p.Calls == nil {
		return
	}
	texts := p.Calls.TextsOn()
	var usage logs.Usage
	switch {
	case rec.Stream:
		a := logs.Assemble(resp)
		usage = logs.ParseUsage(a.Usage)
		if len(a.Error) > 0 && rec.Error == "" {
			rec.Error = "error in stream"
		}
		if texts {
			rec.Response = a.JSON()
		}
	default:
		usage = logs.UsageOf(resp)
		if texts {
			if rec.Endpoint == logs.EndpointEmbeddings && rec.Status == http.StatusOK {
				rec.Response = logs.EmbeddingsText(resp)
			} else {
				rec.Response = string(resp)
			}
		}
	}
	if full && texts {
		rec.Response += "\n…[response longer than 16 MB: the rest is not kept]"
	}
	rec.Price(usage, rt.Model.PricePrompt, rt.Model.PriceCompletion)
	p.Calls.Record(*rec)
}

// Models handles GET /v1/models: the enabled models of every enabled
// provider, owned_by naming the provider.
func (p *Proxy) Models(w http.ResponseWriter, r *http.Request) {
	models, err := p.Store.Models(r.Context(), store.ModelFilter{UsableOnly: true})
	if err != nil {
		p.Log.Error("list models", "err", err)
		writeError(w, http.StatusInternalServerError, "cannot list models")
		return
	}
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	data := make([]model, 0, len(models))
	for _, m := range models {
		data = append(data, model{ID: m.ExposedID, Object: "model", Created: m.FirstSeen.Unix(), OwnedBy: m.Provider})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}

// writeError writes an OpenAI-style error body.
func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": msg, "type": http.StatusText(status)}})
}

// WriteError is writeError for other packages.
func WriteError(w http.ResponseWriter, status int, msg string) { writeError(w, status, msg) }
