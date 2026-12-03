// Package providers talks to the upstream model APIs: it fetches each
// provider's model list into the store, resolves the model name a client
// sends to a provider and its model id, and makes requests to providers.
//
// Two provider types exist: OpenRouter (model list with prices and context
// length, embedding models listed separately, a zero-data-retention routing
// policy for memory calls) and OpenAI-compatible (anything serving GET
// /models, POST /chat/completions and POST /embeddings: Ollama, LM Studio,
// vLLM, OpenAI…).
package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"proxyllm/internal/logs"
	"proxyllm/internal/store"
)

// Errors of Resolve.
var (
	ErrUnknownModel  = errors.New("unknown model")
	ErrModelDisabled = errors.New("model is disabled")
)

// Service fetches model lists and calls providers.
type Service struct {
	store  *store.Store
	client *http.Client // no overall timeout: streams can be long
	// Calls records ProxyLLM's own model calls (nil: not recorded).
	Calls *logs.Log
}

// New returns the provider service over st.
func New(st *store.Store) *Service {
	return &Service{store: st, client: &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 10 * time.Minute,
		TLSHandshakeTimeout:   10 * time.Second,
	}}}
}

// Route is where a model request goes.
type Route struct {
	Model    store.Model
	Provider store.Provider
}

// Resolve finds the model clients call by exposed. With checkEnabled a
// disabled model gives ErrModelDisabled; the memory engine resolves its own
// models without that check (the filter is for clients). A model of a
// disabled provider, or one the provider no longer lists, is unknown.
func (s *Service) Resolve(ctx context.Context, exposed string, checkEnabled bool) (Route, error) {
	m, err := s.store.ModelByExposed(ctx, exposed)
	if errors.Is(err, store.ErrNotFound) {
		return Route{}, ErrUnknownModel
	}
	if err != nil {
		return Route{}, err
	}
	if !m.Available || !m.ProviderOn {
		return Route{}, ErrUnknownModel
	}
	if checkEnabled && !m.Enabled {
		return Route{}, ErrModelDisabled
	}
	p, err := s.store.Provider(ctx, m.ProviderID)
	if err != nil {
		return Route{}, err
	}
	return Route{Model: m, Provider: p}, nil
}

// Request sends body to path (e.g. "/chat/completions") of the route's
// provider, with the provider's key unless apiKey overrides it. The caller
// closes the response body.
func (s *Service) Request(ctx context.Context, rt Route, path string, body []byte, apiKey, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rt.Provider.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if apiKey == "" {
		apiKey = rt.Provider.APIKey
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	req.Header.Set("Content-Type", "application/json")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	return s.client.Do(req)
}

// --- model lists ---

// RefreshResult is the outcome of fetching one provider's models.
type RefreshResult struct {
	Provider string
	store.SyncResult
	Err error
}

// Summary is a one-line English description of the result.
func (r RefreshResult) Summary() string {
	if r.Err != nil {
		return r.Provider + ": " + r.Err.Error()
	}
	s := fmt.Sprintf("%s: %d new, %d updated", r.Provider, r.Added, r.Updated)
	if r.Unavailable > 0 {
		s += fmt.Sprintf(", %d no longer listed", r.Unavailable)
	}
	if len(r.Conflicts) > 0 {
		show := r.Conflicts
		if len(show) > 5 {
			show = show[:5]
		}
		s += fmt.Sprintf("; %d skipped because another provider already has the same name (%s%s) — set a model prefix",
			len(r.Conflicts), strings.Join(show, ", "), map[bool]string{true: ", …", false: ""}[len(r.Conflicts) > 5])
	}
	return s
}

// Refresh fetches a provider's models into the store.
func (s *Service) Refresh(ctx context.Context, id int64) RefreshResult {
	p, err := s.store.Provider(ctx, id)
	if err != nil {
		return RefreshResult{Err: err}
	}
	res := RefreshResult{Provider: p.Name}
	fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	fetched, err := s.fetch(fctx, p)
	if err != nil {
		res.Err = err
		_ = s.store.SetProviderError(ctx, p.ID, err.Error())
		return res
	}
	res.SyncResult, res.Err = s.store.SyncModels(ctx, p, fetched)
	return res
}

// RefreshAll fetches the models of every enabled provider.
func (s *Service) RefreshAll(ctx context.Context) []RefreshResult {
	ps, err := s.store.Providers(ctx)
	if err != nil {
		return []RefreshResult{{Provider: "providers", Err: err}}
	}
	var out []RefreshResult
	for _, p := range ps {
		if p.Enabled {
			out = append(out, s.Refresh(ctx, p.ID))
		}
	}
	return out
}

func (s *Service) fetch(ctx context.Context, p store.Provider) ([]store.FetchedModel, error) {
	models, err := s.list(ctx, p, "/models")
	if err != nil {
		return nil, err
	}
	// OpenRouter lists embedding models separately. An OpenAI-compatible entry
	// may point at OpenRouter (or a server with the same list) too: there the
	// list is optional, and a server without it (Ollama: 404) is fine.
	emb, err := s.list(ctx, p, "/embeddings/models")
	if err != nil {
		if p.Type == store.ProviderOpenRouter {
			return nil, err
		}
		emb = nil
	}
	for i := range emb {
		emb[i].Kind = "embedding"
	}
	return append(models, emb...), nil
}

type listedModel struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	ContextLength int    `json:"context_length"`
	Pricing       struct {
		Prompt     string `json:"prompt"`
		Completion string `json:"completion"`
	} `json:"pricing"`
	Architecture struct {
		InputModalities  []string `json:"input_modalities"`
		OutputModalities []string `json:"output_modalities"`
	} `json:"architecture"`
}

func (s *Service) list(ctx context.Context, p store.Provider, path string) ([]store.FetchedModel, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.BaseURL+path, nil)
	if err != nil {
		return nil, err
	}
	if p.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.APIKey)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach %s: %s", p.BaseURL, ErrType(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: status %d", path, resp.StatusCode)
	}
	var list struct {
		Data []listedModel `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&list); err != nil {
		return nil, fmt.Errorf("GET %s: not an OpenAI-style model list", path)
	}
	out := make([]store.FetchedModel, 0, len(list.Data))
	for _, m := range list.Data {
		f := store.FetchedModel{UpstreamID: m.ID, Name: m.Name, ContextLength: m.ContextLength,
			PricePrompt: m.Pricing.Prompt, PriceCompletion: m.Pricing.Completion}
		// OpenRouter (also behind an OpenAI-compatible entry) describes the
		// modalities; plain OpenAI-style lists do not.
		inMods, outMods := m.Architecture.InputModalities, m.Architecture.OutputModalities
		f.InputMods, f.OutputMods = strings.Join(inMods, ","), strings.Join(outMods, ",")
		if p.Type == store.ProviderOpenRouter || len(outMods) > 0 {
			f.Kind = "chat"
			if slices.Contains(outMods, "embeddings") {
				f.Kind = "embedding"
			}
		}
		out = append(out, f)
	}
	return out, nil
}

// ErrType names an error without its message, which may carry content.
func ErrType(err error) string {
	var ne interface{ Timeout() bool }
	switch {
	case errors.As(err, &ne) && ne.Timeout(), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	var oe interface{ Unwrap() error }
	if errors.As(err, &oe) && strings.Contains(err.Error(), "connection refused") {
		return "connection refused"
	}
	if strings.Contains(err.Error(), "no such host") {
		return "unknown host"
	}
	return fmt.Sprintf("%T", err)
}

// Ping checks that a provider answers and takes its key, without touching
// the stored models. OpenRouter serves its model list to anyone, so for
// OpenRouter's URL it asks GET /key, which needs a valid key; other servers
// get GET /models.
func (s *Service) Ping(ctx context.Context, p store.Provider) error {
	path := "/models"
	if strings.TrimRight(p.BaseURL, "/") == store.OpenRouterURL {
		path = "/key"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(p.BaseURL, "/")+path, nil)
	if err != nil {
		return err
	}
	if p.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.APIKey)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach %s: %s", p.BaseURL, ErrType(err))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("the key was refused (status %d)", resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("GET %s: status %d", path, resp.StatusCode)
	}
	return nil
}
