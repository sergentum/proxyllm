package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"time"

	"proxyllm/internal/logs"
	"proxyllm/internal/store"
)

// CallOptions apply to ProxyLLM's own model calls (the memory engine).
type CallOptions struct {
	// Via sends the call through another provider (by name) with the same
	// base URL, i.e. with that provider's key; "" for the model's own provider.
	Via string
	// ZDR asks OpenRouter to route only to providers that neither store nor
	// train on the data (zero data retention). Ignored for other providers.
	ZDR bool
}

// Message is a chat message of an internal call.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// MaxJSONTokens caps the answer of an internal JSON call. The update step of
// a large memory lists every changed entry, so this leaves room well above
// what a normal answer needs.
const MaxJSONTokens = 8000

// ErrTruncated means the model stopped at the token limit: the answer is cut
// and asking again with the same input would cut it again.
var ErrTruncated = errors.New("model answer cut at the token limit")

// CallError is a failed internal call: unreachable provider or an error
// status. It never carries request or response content.
type CallError struct{ Msg string }

func (e *CallError) Error() string { return e.Msg }

// ChatJSON asks a model (by exposed id, enabled or not) for a JSON object
// answer and returns the message content.
func (s *Service) ChatJSON(ctx context.Context, exposed string, messages []Message, o CallOptions) (string, error) {
	rt, err := s.Resolve(ctx, exposed, false)
	if err != nil {
		return "", &CallError{Msg: fmt.Sprintf("model %s: %v", exposed, err)}
	}
	body := map[string]any{
		"model":           rt.Model.UpstreamID,
		"messages":        messages,
		"temperature":     0.1,
		"max_tokens":      MaxJSONTokens,
		"response_format": map[string]string{"type": "json_object"},
	}
	if o.ZDR && rt.Provider.Type == store.ProviderOpenRouter {
		body["provider"] = map[string]any{"data_collection": "deny", "zdr": true, "require_parameters": true}
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content *string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := s.call(ctx, rt, "/chat/completions", body, o, &out); err != nil {
		return "", err
	}
	if len(out.Choices) == 0 || out.Choices[0].Message.Content == nil {
		return "", nil // treated as an invalid answer by the caller
	}
	if out.Choices[0].FinishReason == "length" {
		return *out.Choices[0].Message.Content, ErrTruncated
	}
	return *out.Choices[0].Message.Content, nil
}

// Embed returns one vector per text from an embedding model (by exposed id).
func (s *Service) Embed(ctx context.Context, exposed string, texts []string, o CallOptions) ([][]float32, error) {
	rt, err := s.Resolve(ctx, exposed, false)
	if err != nil {
		return nil, &CallError{Msg: fmt.Sprintf("model %s: %v", exposed, err)}
	}
	body := map[string]any{"model": rt.Model.UpstreamID, "input": texts, "encoding_format": "float"}
	if o.ZDR && rt.Provider.Type == store.ProviderOpenRouter {
		body["provider"] = map[string]any{"data_collection": "deny", "zdr": true}
	}
	var out struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := s.call(ctx, rt, "/embeddings", body, o, &out); err != nil {
		return nil, err
	}
	if len(out.Data) != len(texts) {
		return nil, &CallError{Msg: fmt.Sprintf("embeddings: got %d vectors for %d texts", len(out.Data), len(texts))}
	}
	sort.SliceStable(out.Data, func(i, j int) bool { return out.Data[i].Index < out.Data[j].Index })
	vecs := make([][]float32, len(texts))
	for i, d := range out.Data {
		if len(d.Embedding) == 0 {
			return nil, &CallError{Msg: "embeddings: empty vector"}
		}
		vecs[i] = d.Embedding
	}
	return vecs, nil
}

func (s *Service) call(ctx context.Context, rt Route, path string, body any, o CallOptions, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	if o.Via != "" && o.Via != rt.Provider.Name {
		via, err := s.store.ProviderByName(ctx, o.Via)
		if err != nil {
			return &CallError{Msg: fmt.Sprintf("provider %s (key for memory calls) not found", o.Via)}
		}
		if via.BaseURL != rt.Provider.BaseURL {
			return &CallError{Msg: fmt.Sprintf("provider %s has another base URL than %s", via.Name, rt.Provider.Name)}
		}
		rt.Provider = via
	}
	rec := logs.Call{Start: time.Now(), Attr: logs.From(ctx), Endpoint: logs.EndpointChat,
		Model: rt.Model.ExposedID, Provider: rt.Provider.Name, Upstream: rt.Model.UpstreamID}
	if path == "/embeddings" {
		rec.Endpoint = logs.EndpointEmbeddings
	}
	if rec.Purpose == "" {
		rec.Purpose = logs.PurposeExtract
		if rec.Endpoint == logs.EndpointEmbeddings {
			rec.Purpose = logs.PurposeFactEmbed
		}
	}
	texts := s.Calls.TextsOn()
	if texts {
		rec.Request = string(data)
	}
	finish := func(raw []byte, err *CallError) error {
		rec.Duration = time.Since(rec.Start)
		if err != nil {
			rec.Error = err.Msg
		}
		if raw != nil {
			rec.Price(logs.UsageOf(raw), rt.Model.PricePrompt, rt.Model.PriceCompletion)
			if texts {
				if rec.Endpoint == logs.EndpointEmbeddings && rec.Status == http.StatusOK {
					rec.Response = logs.EmbeddingsText(raw)
				} else {
					rec.Response = string(raw)
				}
			}
		}
		s.Calls.Record(rec)
		if err != nil {
			return err
		}
		return nil
	}
	resp, err := s.Request(ctx, rt, path, data, "", "application/json")
	if err != nil {
		return finish(nil, &CallError{Msg: fmt.Sprintf("%s %s: %s", rt.Provider.Name, path, ErrType(err))})
	}
	defer resp.Body.Close()
	rec.Status = resp.StatusCode
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if rerr != nil {
		return finish(raw, &CallError{Msg: fmt.Sprintf("%s %s: %s", rt.Provider.Name, path, ErrType(rerr))})
	}
	if resp.StatusCode != http.StatusOK {
		return finish(raw, &CallError{Msg: fmt.Sprintf("%s %s: status %d", rt.Provider.Name, path, resp.StatusCode)})
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return finish(raw, &CallError{Msg: fmt.Sprintf("%s %s: unreadable response", rt.Provider.Name, path)})
	}
	return finish(raw, nil)
}
