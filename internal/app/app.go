// Package app wires ProxyLLM together: configuration, opening the databases,
// first-start seeding, upgrades of older databases, routes and API-key
// authentication.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"proxyllm/internal/auth"
	"proxyllm/internal/llm"
	"proxyllm/internal/logs"
	"proxyllm/internal/mcpgw"
	"proxyllm/internal/memory"
	"proxyllm/internal/providers"
	"proxyllm/internal/store"
	"proxyllm/internal/ui"
)

// Version is the build version, shown in the UI and to MCP clients.
var Version = "dev"

// Config is read from the environment; everything else is set in the UI.
type Config struct {
	Listen  string // PROXYLLM_LISTEN, default :4000
	DataDir string // PROXYLLM_DATA_DIR, default /data: proxyllm.db, memory.db and logs.db
}

// ConfigFromEnv reads Config from the environment.
func ConfigFromEnv() Config {
	get := func(name, def string) string {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return v
		}
		return def
	}
	return Config{Listen: get("PROXYLLM_LISTEN", ":4000"), DataDir: get("PROXYLLM_DATA_DIR", "/data")}
}

// App is ProxyLLM's components.
type App struct {
	Store     *store.Store
	Providers *providers.Service
	Memory    *memory.Memory
	Calls     *logs.Log
	Log       *slog.Logger
}

// Open opens the databases, seeds an empty one and upgrades older ones.
func Open(cfg Config, log *slog.Logger, memOpts memory.Options) (*App, error) {
	st, err := store.Open(filepath.Join(cfg.DataDir, "proxyllm.db"))
	if err != nil {
		return nil, err
	}
	calls, err := logs.Open(filepath.Join(cfg.DataDir, "logs.db"), log)
	if err != nil {
		st.Close()
		return nil, err
	}
	ps := providers.New(st)
	ps.Calls = calls
	mem, err := memory.Open(filepath.Join(cfg.DataDir, "memory.db"), ps, log, memOpts)
	if err != nil {
		calls.Close()
		st.Close()
		return nil, err
	}
	a := &App{Store: st, Providers: ps, Memory: mem, Calls: calls, Log: log}
	ctx := context.Background()
	if err := Seed(ctx, st, log); err != nil {
		a.Close()
		return nil, err
	}
	if err := a.upgrade(ctx); err != nil {
		a.Close()
		return nil, err
	}
	return a, nil
}

// Close closes the databases.
func (a *App) Close() {
	a.Memory.Close()
	a.Calls.Close()
	a.Store.Close()
}

// Start runs the background work until ctx ends: the memory queue, and a
// first model fetch for providers that never had one (e.g. right after an
// upgrade from 0.x).
func (a *App) Start(ctx context.Context) {
	go a.Memory.Run(ctx)
	go func() {
		ps, err := a.Store.Providers(ctx)
		if err != nil {
			return
		}
		for _, p := range ps {
			if p.Enabled && p.FetchedAt.IsZero() {
				res := a.Providers.Refresh(ctx, p.ID)
				a.Log.Info("fetched models", "result", res.Summary())
			}
		}
	}()
}

// upgrade carries 0.x settings over: the models of the memory aliases
// (memory-extract, memory-embed) become the memory models, then the aliases
// table is dropped. The OpenRouter key was moved into a provider by the store.
func (a *App) upgrade(ctx context.Context) error {
	aliases, err := a.Store.LegacyAliases(ctx)
	if err != nil || aliases == nil {
		return err
	}
	has, err := a.Memory.HasSettings(ctx)
	if err != nil {
		return err
	}
	fresh, err := a.Memory.Fresh(ctx)
	if err != nil {
		return err
	}
	if !has || fresh {
		s := memory.DefaultSettings()
		s.ExtractModel = aliases["memory-extract"]
		s.EmbedModel = aliases["memory-embed"]
		if err := a.Memory.SaveSettings(ctx, s); err != nil {
			return err
		}
		if err := a.Memory.EndAutoSetup(ctx); err != nil {
			return err
		}
		a.Log.Info("memory models taken from the 0.x aliases; memory stays off until enabled in the UI")
	}
	return a.Store.DropLegacyAliases(ctx)
}

// ResetAdmin sets a UI user's password to the default ("admin") with the
// must-change mark, creating the user if needed, and ends their sessions.
// For recovering access: proxyllm reset-admin [username].
func ResetAdmin(ctx context.Context, st *store.Store, username string) error {
	hash, err := auth.HashDefaultPassword()
	if err != nil {
		return err
	}
	u, err := st.UserByName(ctx, username)
	if errors.Is(err, store.ErrNotFound) {
		return st.CreateUser(ctx, username, hash, true)
	}
	if err != nil {
		return err
	}
	return st.SetPassword(ctx, u.ID, hash, true)
}

// Seed creates the first UI user, admin/admin, when there is none; the UI
// lets nothing else happen until the password is changed.
func Seed(ctx context.Context, st *store.Store, log *slog.Logger) error {
	n, err := st.CountUsers(ctx)
	if err != nil || n > 0 {
		return err
	}
	hash, err := auth.HashDefaultPassword()
	if err != nil {
		return err
	}
	if err := st.CreateUser(ctx, auth.DefaultAdmin, hash, true); err != nil {
		return err
	}
	log.Warn("created the first UI user admin/admin; the password must be changed at the first login")
	return nil
}

// Handler returns ProxyLLM's HTTP handler.
func (a *App) Handler() http.Handler {
	keys := auth.NewKeys(a.Store)
	proxy := llm.New(a.Store, a.Providers, a.Memory, a.Calls, a.Log)
	gw := mcpgw.New(a.Store, a.Memory, a.Log, Version)
	admin := ui.New(a.Store, a.Providers, a.Memory, a.Calls, a.Log, ui.Hooks{
		KeysChanged:    keys.Invalidate,
		ServersChanged: gw.Invalidate,
		Probe:          gw.Probe,
		Tools:          gw.Tools,
	}, Version)

	api := func(h http.Handler) http.Handler { return requireKey(keys, a.Log, h) }

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/ui", http.StatusSeeOther)
	})
	for _, prefix := range []string{"/v1", ""} {
		mux.Handle("POST "+prefix+"/chat/completions", api(http.HandlerFunc(proxy.ChatCompletions)))
		mux.Handle("POST "+prefix+"/embeddings", api(http.HandlerFunc(proxy.Embeddings)))
		mux.Handle("GET "+prefix+"/models", api(http.HandlerFunc(proxy.Models)))
	}
	mux.Handle("/mcp", api(gw))
	mux.Handle("/mcp/", api(gw))

	uiMux := http.NewServeMux()
	admin.Register(uiMux)
	// Rejects cross-site form posts (CSRF) using Sec-Fetch-Site / Origin.
	mux.Handle("/ui", http.NewCrossOriginProtection().Handler(uiMux))
	mux.Handle("/ui/", http.NewCrossOriginProtection().Handler(uiMux))
	return mux
}

// requireKey admits requests carrying an enabled API key and puts the key in
// the request context.
func requireKey(keys *auth.Keys, log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, err := keys.Resolve(r.Context(), auth.BearerToken(r.Header.Get("Authorization")))
		if err != nil {
			if !errors.Is(err, auth.ErrBadKey) {
				log.Error("resolve API key", "err", err)
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": "invalid API key", "type": "unauthorized"}})
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithKey(r.Context(), key)))
	})
}

// ImportMemsvc runs `proxyllm import-memsvc`.
func (a *App) ImportMemsvc(ctx context.Context, url, token, expert string) (memory.ImportResult, error) {
	ictx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	return a.Memory.ImportMemsvc(ictx, url, token, expert)
}
