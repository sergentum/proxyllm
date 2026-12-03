// Package ui is ProxyLLM's admin pages: login, setup overview, providers and
// their models, API keys, MCP servers, the optional memory and UI users.
// Server-rendered pages with a little inline JavaScript (dialogs, the model
// table's filters and sorting); no build step.
package ui

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"proxyllm/internal/auth"
	"proxyllm/internal/logs"
	"proxyllm/internal/mcpgw"
	"proxyllm/internal/memory"
	"proxyllm/internal/providers"
	"proxyllm/internal/store"
)

//go:embed templates/*.html
var files embed.FS

const (
	cookieName = "proxyllm_session"
	sessionTTL = 7 * 24 * time.Hour
)

// Hooks lets the UI tell other components that settings changed.
type Hooks struct {
	KeysChanged    func()
	ServersChanged func()
	Probe          func(ctx context.Context, s store.MCPServer) (int, error)
	// Tools lists a server's tools for the tool filter of its dialog.
	Tools func(ctx context.Context, s store.MCPServer) ([]mcpgw.ToolInfo, error)
}

// UI serves /ui.
type UI struct {
	store     *store.Store
	providers *providers.Service
	mem       *memory.Memory
	calls     *logs.Log
	log       *slog.Logger
	hooks     Hooks
	version   string
	pages     map[string]*template.Template
}

var pageNames = []string{"login", "password", "overview", "providers", "models", "access", "servers",
	"memsettings", "experts", "expert", "facts", "fact", "logs", "costs"}

// New returns the admin UI.
func New(st *store.Store, ps *providers.Service, mem *memory.Memory, calls *logs.Log, log *slog.Logger, hooks Hooks, version string) *UI {
	funcs := template.FuncMap{
		"shortID": memory.ShortID,
		"usd":     usd,
		"money":   money,
		"ms":      ms,
		"join":    strings.Join,
		"stamp":   func(t time.Time) string { return t.Local().Format("2006-01-02 15:04:05") },
		"has":     slices.Contains[[]int64],
		"hasStr":  slices.Contains[[]string],
		"when": func(t time.Time) string {
			if t.Unix() <= 0 {
				return "—"
			}
			return t.Local().Format("2006-01-02 15:04")
		},
		"dur":       func(d time.Duration) string { return d.Round(time.Second).String() },
		"score":     func(f float64) string { return strconv.FormatFloat(f, 'f', 3, 64) },
		"price":     pricePerMillion,
		"ctxLen":    contextLength,
		"num":       func(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) },
		"addQuery":  addQuery,
		"icon":      icon,
		"mask":      store.MaskSecret,
		"priceNum":  priceNum,
		"hasPrefix": strings.HasPrefix,
		"sub":       func(a, b int) int { return a - b },
		"mods":      func(csv string) string { return strings.ReplaceAll(csv, ",", ", ") },
		"dict": func(kv ...any) map[string]any {
			m := map[string]any{}
			for i := 0; i+1 < len(kv); i += 2 {
				m[kv[i].(string)] = kv[i+1]
			}
			return m
		},
	}
	u := &UI{store: st, providers: ps, mem: mem, calls: calls, log: log, hooks: hooks, version: version, pages: map[string]*template.Template{}}
	for _, p := range pageNames {
		u.pages[p] = template.Must(template.New("layout.html").Funcs(funcs).
			ParseFS(files, "templates/layout.html", "templates/"+p+".html"))
	}
	return u
}

// pricePerMillion renders a per-token USD price (OpenRouter) per million tokens.
func pricePerMillion(perToken string) string {
	if perToken == "" {
		return "—"
	}
	f, err := strconv.ParseFloat(perToken, 64)
	if err != nil || f < 0 {
		return "—"
	}
	if f == 0 {
		return "free"
	}
	return "$" + strconv.FormatFloat(math.Round(f*1e6*1e4)/1e4, 'f', -1, 64)
}

// priceNum is a per-token price per million tokens for sorting and
// filtering (-1 when unknown).
func priceNum(perToken string) float64 {
	f, err := strconv.ParseFloat(perToken, 64)
	if perToken == "" || err != nil || f < 0 {
		return -1
	}
	return math.Round(f*1e6*1e4) / 1e4
}

func contextLength(n int) string {
	switch {
	case n <= 0:
		return "—"
	case n >= 1000000 && n%1000000 == 0:
		return strconv.Itoa(n/1000000) + "M"
	case n >= 1000:
		return strconv.Itoa((n+500)/1000) + "K"
	}
	return strconv.Itoa(n)
}

// addQuery appends an encoded query string to a path.
func addQuery(path, query string) string {
	if query == "" {
		return path
	}
	return path + "?" + query
}

// Register adds the UI routes to mux.
func (u *UI) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /ui/login", u.loginPage)
	mux.HandleFunc("POST /ui/login", u.login)
	mux.HandleFunc("POST /ui/logout", u.logout)

	mux.Handle("GET /ui", u.authed(u.overviewPage))
	mux.Handle("GET /ui/{$}", u.authed(u.overviewPage))
	mux.Handle("GET /ui/overview/status", u.authed(u.overviewStatus))
	mux.Handle("GET /ui/password", u.authed(u.passwordPage))
	mux.Handle("POST /ui/password", u.authed(u.changeOwnPassword))

	mux.Handle("GET /ui/providers", u.authed(u.providersPage))
	mux.Handle("POST /ui/providers", u.authed(u.saveProvider))
	mux.Handle("POST /ui/providers/refresh", u.authed(u.refreshAll))
	mux.Handle("POST /ui/providers/{id}/refresh", u.authed(u.refreshProvider))
	mux.Handle("POST /ui/providers/{id}/toggle", u.authed(u.toggleProvider))
	mux.Handle("POST /ui/providers/{id}/delete", u.authed(u.deleteProvider))

	mux.Handle("GET /ui/models", u.authed(u.modelsPage))
	mux.Handle("POST /ui/models/bulk", u.authed(u.bulkModels))
	mux.Handle("POST /ui/models/{id}/toggle", u.authed(u.toggleModel))

	mux.Handle("GET /ui/access", u.authed(u.accessPage))
	mux.Handle("GET /ui/keys", http.HandlerFunc(toAccess))
	mux.Handle("GET /ui/users", http.HandlerFunc(toAccess))
	mux.Handle("POST /ui/keys", u.authed(u.createKey))
	mux.Handle("POST /ui/keys/{id}/access", u.authed(u.setKeyAccess))
	mux.Handle("POST /ui/keys/{id}/toggle", u.authed(u.toggleKey))
	mux.Handle("POST /ui/keys/{id}/delete", u.authed(u.deleteKey))

	mux.Handle("GET /ui/servers", u.authed(u.serversPage))
	mux.Handle("POST /ui/servers", u.authed(u.saveServer))
	mux.Handle("POST /ui/servers/{id}/toggle", u.authed(u.toggleServer))
	mux.Handle("POST /ui/servers/{id}/delete", u.authed(u.deleteServer))
	mux.Handle("POST /ui/servers/{id}/probe", u.authed(u.probeServer))
	mux.Handle("GET /ui/servers/{id}/tools", u.authed(u.serverTools))

	mux.Handle("GET /ui/memory", u.authed(u.memoryPage))
	mux.Handle("POST /ui/memory/enable", u.authed(u.enableMemory))
	mux.Handle("POST /ui/memory/disable", u.authed(u.disableMemory))
	mux.Handle("POST /ui/memory/reembed", u.authed(u.reembed))
	mux.Handle("GET /ui/memory/settings", u.authed(u.memSettingsPage))
	mux.Handle("POST /ui/memory/settings", u.authed(u.saveMemSettings))
	mux.Handle("GET /ui/memory/experts", u.authed(u.expertsPage))
	mux.Handle("POST /ui/memory/experts", u.authed(u.createExpert))
	mux.Handle("GET /ui/memory/experts/{name}", u.authed(u.expertPage))
	mux.Handle("POST /ui/memory/experts/{name}", u.authed(u.saveExpert))
	mux.Handle("POST /ui/memory/experts/{name}/delete", u.authed(u.deleteExpert))
	mux.Handle("GET /ui/memory/facts", u.authed(u.factsPage))
	mux.Handle("POST /ui/memory/facts", u.authed(u.saveFact))
	mux.Handle("GET /ui/memory/facts/{id}", u.authed(u.factPage))
	mux.Handle("POST /ui/memory/facts/{id}/core", u.authed(u.setFactCore))
	mux.Handle("POST /ui/memory/facts/{id}/delete", u.authed(u.deleteFact))
	mux.Handle("POST /ui/memory/facts/{id}/edit", u.authed(u.editFact))
	mux.Handle("POST /ui/memory/changes/{id}/revert", u.authed(u.revertChange))

	mux.Handle("GET /ui/logs", u.authed(u.logsPage))
	mux.Handle("POST /ui/logs/settings", u.authed(u.saveLogSettings))
	mux.Handle("POST /ui/logs/texts/delete", u.authed(u.deleteLogTexts))
	mux.Handle("GET /ui/costs", u.authed(u.costsPage))

	mux.Handle("POST /ui/users", u.authed(u.createUser))
	mux.Handle("POST /ui/users/{id}/password", u.authed(u.setPassword))
	mux.Handle("POST /ui/users/{id}/delete", u.authed(u.deleteUser))
}

// --- session handling ---

type authedHandler func(http.ResponseWriter, *http.Request, store.User)

// authed requires a live session; otherwise it sends the browser to login.
func (u *UI) authed(h authedHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(cookieName)
		if err == nil && c.Value != "" {
			user, err := u.store.SessionUser(r.Context(), auth.Hash(c.Value))
			if err == nil {
				w.Header().Set("Cache-Control", "no-store")
				if user.MustChange && r.URL.Path != "/ui/password" {
					// Nothing else until the default password is replaced.
					if r.Method == http.MethodGet {
						http.Redirect(w, r, "/ui/password", http.StatusSeeOther)
					} else {
						http.Error(w, "set a new password first", http.StatusForbidden)
					}
					return
				}
				h(w, r, user)
				return
			}
			if !errors.Is(err, store.ErrNotFound) {
				u.fail(w, err)
				return
			}
		}
		if r.Method == http.MethodGet {
			http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
			return
		}
		http.Error(w, "session expired", http.StatusUnauthorized)
	})
}

func (u *UI) loginPage(w http.ResponseWriter, r *http.Request) {
	// The admin/admin hint only while that default password is still in place.
	admin, err := u.store.UserByName(r.Context(), "admin")
	firstStart := err == nil && admin.MustChange
	u.render(w, "login", map[string]any{"Error": r.URL.Query().Get("err"), "Msg": r.URL.Query().Get("msg"), "Version": u.version,
		"FirstStart": firstStart})
}

func (u *UI) login(w http.ResponseWriter, r *http.Request) {
	name, password := strings.TrimSpace(r.FormValue("username")), r.FormValue("password")
	user, err := u.store.UserByName(r.Context(), name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		u.fail(w, err)
		return
	}
	if err != nil || !auth.CheckPassword(user.PasswordHash, password) {
		time.Sleep(time.Second) // slows down guessing
		u.log.Warn("UI login failed", "remote", r.RemoteAddr)
		http.Redirect(w, r, "/ui/login?err="+url.QueryEscape("Wrong username or password"), http.StatusSeeOther)
		return
	}
	token := auth.RandomToken(32)
	if err := u.store.CreateSession(r.Context(), auth.Hash(token), user.ID, time.Now().Add(sessionTTL)); err != nil {
		u.fail(w, err)
		return
	}
	_ = u.store.PurgeSessions(r.Context())
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: token, Path: "/ui", MaxAge: int(sessionTTL.Seconds()),
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil,
	})
	http.Redirect(w, r, "/ui", http.StatusSeeOther)
}

func (u *UI) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		_ = u.store.DeleteSession(r.Context(), auth.Hash(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/ui", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
}

// --- own password (forced after the default one) ---

func (u *UI) passwordPage(w http.ResponseWriter, r *http.Request, user store.User) {
	u.render(w, "password", u.data(r, user, map[string]any{"MinLen": auth.MinPasswordLen, "Forced": user.MustChange}))
}

func (u *UI) changeOwnPassword(w http.ResponseWriter, r *http.Request, user store.User) {
	password := r.FormValue("password")
	if password != r.FormValue("confirm") {
		u.back(w, r, "/ui/password", "", "The passwords do not match")
		return
	}
	if password == auth.DefaultAdmin || auth.CheckPassword(user.PasswordHash, password) {
		u.back(w, r, "/ui/password", "", "The new password must differ from the current one")
		return
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		u.back(w, r, "/ui/password", "", err.Error())
		return
	}
	if err := u.store.SetPassword(r.Context(), user.ID, hash, false); err != nil {
		u.fail(w, err)
		return
	}
	// SetPassword ended every session of this user: log in with the new password.
	http.Redirect(w, r, "/ui/login?msg="+url.QueryEscape("Password changed — log in with the new password"), http.StatusSeeOther)
}

// --- overview ---

// --- providers ---

func (u *UI) providersPage(w http.ResponseWriter, r *http.Request, user store.User) {
	ctx := r.Context()
	ps, err := u.store.Providers(ctx)
	if err != nil {
		u.fail(w, err)
		return
	}
	counts, err := u.store.CountModelsByProvider(ctx)
	if err != nil {
		u.fail(w, err)
		return
	}
	u.render(w, "providers", u.data(r, user, map[string]any{"Providers": ps, "Counts": counts,
		"OpenRouterURL": store.OpenRouterURL}))
}

func (u *UI) saveProvider(w http.ResponseWriter, r *http.Request, _ store.User) {
	id, _ := strconv.ParseInt(r.FormValue("id"), 10, 64)
	dialog := "add-provider"
	if id != 0 {
		dialog = "edit-provider-" + strconv.FormatInt(id, 10)
	}
	p := store.Provider{
		ID:               id,
		Name:             strings.TrimSpace(r.FormValue("name")),
		Type:             r.FormValue("type"),
		BaseURL:          strings.TrimSpace(r.FormValue("base_url")),
		APIKey:           strings.TrimSpace(r.FormValue("api_key")),
		ModelPrefix:      strings.Trim(strings.TrimSpace(r.FormValue("model_prefix")), "/"),
		Enabled:          id == 0 || r.FormValue("enabled") == "1",
		NewModelsEnabled: r.FormValue("new_models_enabled") == "1",
	}

	if p.Type == store.ProviderOpenRouter && p.BaseURL == "" {
		p.BaseURL = store.OpenRouterURL
	}
	if id == 0 && p.Type == store.ProviderOpenAI && r.FormValue("model_prefix") == "" {
		p.ModelPrefix = p.Name // keeps local model names apart from other providers'
	}
	saved, err := u.store.SaveProvider(r.Context(), p, r.FormValue("clear_key") == "1")
	if err != nil {
		u.backOpen(w, r, "/ui/providers", dialog, "", "Not saved: "+err.Error())
		return
	}
	// Fetch the models right away, so they are on the Models page.
	res := u.providers.Refresh(r.Context(), saved)
	if res.Err != nil {
		u.back(w, r, "/ui/providers", "Provider saved", "Fetching models failed — "+res.Summary())
		return
	}
	msg := "Provider saved. Models — " + res.Summary()
	// A fresh install switches memory on with its default models as soon as
	// a provider serves them.
	if on, err := u.mem.AutoSetup(r.Context()); err != nil {
		u.log.Warn("memory auto setup", "err", err)
	} else if on {
		msg += ". Memory is on with the default models — see Memory → Settings"
	}
	u.back(w, r, "/ui/models", msg, "")
}

func (u *UI) refreshProvider(w http.ResponseWriter, r *http.Request, _ store.User) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res := u.providers.Refresh(r.Context(), id)
	if res.Err != nil {
		u.back(w, r, "/ui/providers", "", res.Summary())
		return
	}
	u.back(w, r, "/ui/providers", res.Summary(), "")
}

func (u *UI) refreshAll(w http.ResponseWriter, r *http.Request, _ store.User) {
	var ok, bad []string
	for _, res := range u.providers.RefreshAll(r.Context()) {
		if res.Err != nil {
			bad = append(bad, res.Summary())
		} else {
			ok = append(ok, res.Summary())
		}
	}
	if len(ok)+len(bad) == 0 {
		ok = []string{"No enabled providers"}
	}
	u.back(w, r, "/ui/providers", strings.Join(ok, " · "), strings.Join(bad, " · "))
}

func (u *UI) toggleProvider(w http.ResponseWriter, r *http.Request, _ store.User) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := u.store.SetProviderEnabled(r.Context(), id, r.FormValue("enabled") == "1"); err != nil {
		u.fail(w, err)
		return
	}
	u.back(w, r, "/ui/providers", "Provider updated", "")
}

func (u *UI) deleteProvider(w http.ResponseWriter, r *http.Request, _ store.User) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := u.store.DeleteProvider(r.Context(), id); err != nil {
		u.fail(w, err)
		return
	}
	u.back(w, r, "/ui/providers", "Provider and its models deleted", "")
}

// --- models ---

// modelsPage lists every model; filtering and sorting happen in the browser.
// ?provider=<id>, ?q= and ?state= preset the filters.
func (u *UI) modelsPage(w http.ResponseWriter, r *http.Request, user store.User) {
	ctx := r.Context()
	models, err := u.store.Models(ctx, store.ModelFilter{})
	if err != nil {
		u.fail(w, err)
		return
	}
	ps, err := u.store.Providers(ctx)
	if err != nil {
		u.fail(w, err)
		return
	}
	counts, err := u.store.CountModels(ctx)
	if err != nil {
		u.fail(w, err)
		return
	}
	var kinds, inMods, outMods []string
	addUniq := func(list *[]string, csv string) {
		for _, v := range strings.Split(csv, ",") {
			if v != "" && !slices.Contains(*list, v) {
				*list = append(*list, v)
			}
		}
	}
	for _, m := range models {
		addUniq(&kinds, m.Kind)
		addUniq(&inMods, m.InputMods)
		addUniq(&outMods, m.OutputMods)
	}
	slices.Sort(kinds)
	slices.Sort(inMods)
	slices.Sort(outMods)
	q := r.URL.Query()
	provider := ""
	for _, p := range ps {
		if strconv.FormatInt(p.ID, 10) == q.Get("provider") {
			provider = p.Name
		}
	}
	u.render(w, "models", u.data(r, user, map[string]any{
		"Models": models, "Providers": ps, "Kinds": kinds, "InMods": inMods, "OutMods": outMods, "Counts": counts,
		"PresetProvider": provider, "PresetQuery": q.Get("q"), "PresetState": q.Get("state"),
	}))
}

// wantsJSON tells the model table's fetch calls from plain form posts.
func wantsJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/json")
}

func (u *UI) writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (u *UI) toggleModel(w http.ResponseWriter, r *http.Request, _ store.User) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	enabled := r.FormValue("enabled") == "1"
	if err := u.store.SetModelEnabled(r.Context(), id, enabled); err != nil {
		u.fail(w, err)
		return
	}
	if wantsJSON(r) {
		counts, err := u.store.CountModels(r.Context())
		if err != nil {
			u.fail(w, err)
			return
		}
		u.writeJSON(w, map[string]any{"enabled": enabled, "usable": counts.Usable, "total": counts.Total})
		return
	}
	u.back(w, r, "/ui/models", "", "")
}

// bulkModels switches the listed models (ids, comma-separated) or, with
// scope=all, every model.
func (u *UI) bulkModels(w http.ResponseWriter, r *http.Request, _ store.User) {
	enable := r.FormValue("action") == "enable"
	var n int
	var err error
	if r.FormValue("scope") == "all" {
		n, err = u.store.SetModelsEnabled(r.Context(), store.ModelFilter{}, enable)
	} else {
		var ids []int64
		for _, v := range strings.Split(r.FormValue("ids"), ",") {
			if id, e := strconv.ParseInt(strings.TrimSpace(v), 10, 64); e == nil {
				ids = append(ids, id)
			}
		}
		n, err = u.store.SetModelsEnabledByID(r.Context(), ids, enable)
	}
	if err != nil {
		u.fail(w, err)
		return
	}
	verb := "Disabled"
	if enable {
		verb = "Enabled"
	}
	if wantsJSON(r) {
		counts, err := u.store.CountModels(r.Context())
		if err != nil {
			u.fail(w, err)
			return
		}
		u.writeJSON(w, map[string]any{"changed": n, "usable": counts.Usable, "total": counts.Total})
		return
	}
	u.back(w, r, "/ui/models", fmt.Sprintf("%s %d models", verb, n), "")
}

// --- API keys ---

// toAccess: API keys and UI users share the Access page (old addresses).
func toAccess(w http.ResponseWriter, r *http.Request) {
	target := "/ui/access"
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// accessPage shows who may use ProxyLLM: client API keys and UI users.
func (u *UI) accessPage(w http.ResponseWriter, r *http.Request, user store.User) {
	u.accessView(w, r, user, "")
}

func (u *UI) accessView(w http.ResponseWriter, r *http.Request, user store.User, newKey string) {
	ctx := r.Context()
	keys, err := u.store.APIKeys(ctx)
	if err != nil {
		u.fail(w, err)
		return
	}
	servers, err := u.store.MCPServers(ctx)
	if err != nil {
		u.fail(w, err)
		return
	}
	experts, err := u.mem.Experts(ctx)
	if err != nil {
		u.fail(w, err)
		return
	}
	users, err := u.store.Users(ctx)
	if err != nil {
		u.fail(w, err)
		return
	}
	u.render(w, "access", u.data(r, user, map[string]any{"Keys": keys, "Servers": servers, "NewKey": newKey, "Experts": experts,
		"Users": users, "MinLen": auth.MinPasswordLen}))
}

func (u *UI) createKey(w http.ResponseWriter, r *http.Request, user store.User) {
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		u.back(w, r, "/ui/access", "", "Enter a key name")
		return
	}
	key := auth.NewAPIKey()
	id, err := u.store.CreateAPIKey(r.Context(), name, auth.Hash(key), auth.Hint(key))
	if err != nil {
		u.fail(w, err)
		return
	}
	// The experts marked "for new keys" are ticked for it.
	experts, err := u.mem.Experts(r.Context())
	if err != nil {
		u.fail(w, err)
		return
	}
	var ticked []string
	for _, e := range experts {
		if e.ForNewKeys {
			ticked = append(ticked, e.Name)
		}
	}
	if len(ticked) > 0 {
		if err := u.store.SetAPIKeyMemory(r.Context(), id, ticked, false); err != nil {
			u.fail(w, err)
			return
		}
	}
	u.changedKeys()
	// Shown once, never stored in clear: rendered directly, not via redirect.
	u.accessView(w, r, user, key)
}

func (u *UI) setKeyAccess(w http.ResponseWriter, r *http.Request, _ store.User) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	var ids []int64
	for _, v := range r.Form["server"] {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			ids = append(ids, n)
		}
	}
	var experts []string
	for _, e := range r.Form["memory_expert"] {
		if !u.mem.ExpertExists(r.Context(), e) {
			u.back(w, r, "/ui/access", "", "No such memory expert: "+e)
			return
		}
		experts = append(experts, e)
	}
	tools := len(experts) > 0 && r.FormValue("memory_tools") == "1"
	if err := u.store.SetAPIKeyAdmin(r.Context(), id, r.FormValue("admin_tools") == "1"); err != nil {
		u.fail(w, err)
		return
	}
	if err := u.store.SetAPIKeyServers(r.Context(), id, ids); err != nil {
		u.fail(w, err)
		return
	}
	if err := u.store.SetAPIKeyMemory(r.Context(), id, experts, tools); err != nil {
		u.fail(w, err)
		return
	}
	u.changedKeys()
	u.back(w, r, "/ui/access", "Key access saved", "")
}

func (u *UI) toggleKey(w http.ResponseWriter, r *http.Request, _ store.User) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := u.store.SetAPIKeyEnabled(r.Context(), id, r.FormValue("enabled") == "1"); err != nil {
		u.fail(w, err)
		return
	}
	u.changedKeys()
	u.back(w, r, "/ui/access", "Key updated", "")
}

func (u *UI) deleteKey(w http.ResponseWriter, r *http.Request, _ store.User) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := u.store.DeleteAPIKey(r.Context(), id); err != nil {
		u.fail(w, err)
		return
	}
	u.changedKeys()
	u.back(w, r, "/ui/access", "Key deleted", "")
}

// --- MCP servers ---

func (u *UI) serversPage(w http.ResponseWriter, r *http.Request, user store.User) {
	servers, err := u.store.MCPServers(r.Context())
	if err != nil {
		u.fail(w, err)
		return
	}
	u.render(w, "servers", u.data(r, user, map[string]any{"Servers": servers}))
}

func (u *UI) saveServer(w http.ResponseWriter, r *http.Request, _ store.User) {
	id, _ := strconv.ParseInt(r.FormValue("id"), 10, 64)
	s := store.MCPServer{
		ID:      id,
		Name:    strings.TrimSpace(r.FormValue("name")),
		URL:     strings.TrimSpace(r.FormValue("url")),
		Token:   strings.TrimSpace(r.FormValue("token")),
		Enabled: r.FormValue("enabled") == "1",
	}
	dialog := "add-server"
	if id != 0 {
		dialog = "edit-server-" + strconv.FormatInt(id, 10)
	}
	if pu, err := url.Parse(s.URL); err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
		u.backOpen(w, r, "/ui/servers", dialog, "", "The URL must be http(s)://…")
		return
	}
	saved, err := u.store.SaveMCPServer(r.Context(), s)
	if err != nil {
		u.backOpen(w, r, "/ui/servers", dialog, "", "Not saved: "+err.Error())
		return
	}
	if id != 0 && s.Token == "" && r.FormValue("clear_token") == "1" {
		if err := u.store.ClearMCPServerToken(r.Context(), saved); err != nil {
			u.fail(w, err)
			return
		}
	}
	// The tool table, once fetched in the dialog, lists every tool ("tool")
	// and the ticked ones ("tool_on"); without it the stored choice stays.
	if id != 0 && r.FormValue("tools_listed") == "1" {
		on := r.Form["tool_on"]
		var off []string
		for _, t := range r.Form["tool"] {
			if !slices.Contains(on, t) {
				off = append(off, t)
			}
		}
		if err := u.store.SetMCPServerDisabledTools(r.Context(), saved, off); err != nil {
			u.fail(w, err)
			return
		}
	}
	u.changedServers()
	u.back(w, r, "/ui/servers", "Server saved", "")
}

func (u *UI) toggleServer(w http.ResponseWriter, r *http.Request, _ store.User) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := u.store.SetMCPServerEnabled(r.Context(), id, r.FormValue("enabled") == "1"); err != nil {
		u.fail(w, err)
		return
	}
	u.changedServers()
	u.back(w, r, "/ui/servers", "Server updated", "")
}

func (u *UI) deleteServer(w http.ResponseWriter, r *http.Request, _ store.User) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := u.store.DeleteMCPServer(r.Context(), id); err != nil {
		u.fail(w, err)
		return
	}
	u.changedServers()
	u.changedKeys()
	u.back(w, r, "/ui/servers", "Server deleted", "")
}

func (u *UI) probeServer(w http.ResponseWriter, r *http.Request, _ store.User) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	s, err := u.store.MCPServer(r.Context(), id)
	if err != nil {
		u.back(w, r, "/ui/servers", "", "No such server")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	n, err := u.hooks.Probe(ctx, s)
	if err != nil {
		reason := err.Error()
		if ctx.Err() != nil {
			reason = "no answer within 10 s"
		}
		u.reply(w, r, "/ui/servers", false, s.Name+": unreachable — "+reason)
		return
	}
	u.reply(w, r, "/ui/servers", true, fmt.Sprintf("%s: connected, %d tools", s.Name, n))
}

// serverTools answers the tool table of a server's dialog: its tools now,
// each with whether the gateway shows it, as JSON {ok, message, tools}.
func (u *UI) serverTools(w http.ResponseWriter, r *http.Request, _ store.User) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	s, err := u.store.MCPServer(r.Context(), id)
	if err != nil {
		u.writeJSON(w, map[string]any{"ok": false, "message": "No such server"})
		return
	}
	if u.hooks.Tools == nil {
		u.writeJSON(w, map[string]any{"ok": false, "message": "Tool listing is not available"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	tools, err := u.hooks.Tools(ctx, s)
	if err != nil {
		reason := err.Error()
		if ctx.Err() != nil {
			reason = "no answer within 10 s"
		}
		u.writeJSON(w, map[string]any{"ok": false, "message": s.Name + ": unreachable — " + reason})
		return
	}
	u.writeJSON(w, map[string]any{"ok": true, "message": fmt.Sprintf("%s: %d tools", s.Name, len(tools)), "tools": tools})
}

// --- users ---

func (u *UI) createUser(w http.ResponseWriter, r *http.Request, _ store.User) {
	name := strings.TrimSpace(r.FormValue("username"))
	if name == "" {
		u.backOpen(w, r, "/ui/access", "add-user", "", "Enter a username")
		return
	}
	hash, err := auth.HashPassword(r.FormValue("password"))
	if err != nil {
		u.backOpen(w, r, "/ui/access", "add-user", "", err.Error())
		return
	}
	if err := u.store.CreateUser(r.Context(), name, hash, false); err != nil {
		u.backOpen(w, r, "/ui/access", "add-user", "", "Not created (username taken?)")
		return
	}
	u.back(w, r, "/ui/access", "User created", "")
}

func (u *UI) setPassword(w http.ResponseWriter, r *http.Request, current store.User) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	hash, err := auth.HashPassword(r.FormValue("password"))
	if err != nil {
		u.backOpen(w, r, "/ui/access", "password-"+strconv.FormatInt(id, 10), "", err.Error())
		return
	}
	if err := u.store.SetPassword(r.Context(), id, hash, false); err != nil {
		u.fail(w, err)
		return
	}
	if id == current.ID {
		http.Redirect(w, r, "/ui/login", http.StatusSeeOther) // own sessions ended
		return
	}
	u.back(w, r, "/ui/access", "Password changed", "")
}

func (u *UI) deleteUser(w http.ResponseWriter, r *http.Request, current store.User) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if id == current.ID {
		u.back(w, r, "/ui/access", "", "You cannot delete yourself")
		return
	}
	if err := u.store.DeleteUser(r.Context(), id); err != nil {
		u.fail(w, err)
		return
	}
	u.back(w, r, "/ui/access", "User deleted", "")
}

// --- helpers ---

func (u *UI) changedKeys() {
	if u.hooks.KeysChanged != nil {
		u.hooks.KeysChanged()
	}
}

func (u *UI) changedServers() {
	if u.hooks.ServersChanged != nil {
		u.hooks.ServersChanged()
	}
}

func (u *UI) data(r *http.Request, user store.User, extra map[string]any) map[string]any {
	extra["User"] = user.Username
	extra["Msg"] = r.URL.Query().Get("msg")
	extra["Error"] = r.URL.Query().Get("err")
	extra["Path"] = r.URL.Path
	extra["Open"] = r.URL.Query().Get("open")
	extra["Version"] = u.version
	extra["MemoryOn"] = u.mem.Enabled(r.Context())
	extra["Nav"] = u.navCounts(r.Context())
	return extra
}

// navCounts are the numbers shown next to the navigation tabs.
type navCounts struct {
	Providers, Models, Servers, Facts, Keys, Users int
}

func (u *UI) navCounts(ctx context.Context) navCounts {
	var n navCounts
	if ps, err := u.store.Providers(ctx); err == nil {
		n.Providers = len(ps)
	}
	if c, err := u.store.CountModels(ctx); err == nil {
		n.Models = c.Usable
	}
	if ss, err := u.store.MCPServers(ctx); err == nil {
		n.Servers = len(ss)
	}
	if fc, err := u.mem.FactCounts(ctx); err == nil {
		for _, c := range fc {
			n.Facts += c
		}
	}
	if ks, err := u.store.APIKeys(ctx); err == nil {
		n.Keys = len(ks)
	}
	if us, err := u.store.Users(ctx); err == nil {
		n.Users = len(us)
	}
	return n
}

func (u *UI) render(w http.ResponseWriter, page string, data map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := u.pages[page].Execute(w, data); err != nil {
		u.log.Error("render page", "page", page, "err", err)
	}
}

func (u *UI) back(w http.ResponseWriter, r *http.Request, path, msg, errMsg string) {
	u.backQuery(w, r, path, "", msg, errMsg)
}

// reply answers a page's fetch call with {"ok", "message"} (shown as a
// toast), or a plain form post with a redirect to path.
func (u *UI) reply(w http.ResponseWriter, r *http.Request, path string, ok bool, message string) {
	if wantsJSON(r) {
		u.writeJSON(w, map[string]any{"ok": ok, "message": message})
		return
	}
	if ok {
		u.back(w, r, path, message, "")
	} else {
		u.back(w, r, path, "", message)
	}
}

// backOpen redirects to path and reopens the dialog with that id, e.g. to
// show an error next to the form that caused it.
func (u *UI) backOpen(w http.ResponseWriter, r *http.Request, path, dialog, msg, errMsg string) {
	u.backQuery(w, r, path, "open="+url.QueryEscape(dialog), msg, errMsg)
}

// backQuery redirects to path with an extra (encoded) query plus the message
// and error.
func (u *UI) backQuery(w http.ResponseWriter, r *http.Request, path, query, msg, errMsg string) {
	path, own, _ := strings.Cut(path, "?")
	q, _ := url.ParseQuery(query)
	if o, err := url.ParseQuery(own); err == nil {
		for k, v := range o {
			q[k] = v
		}
	}
	if msg != "" {
		q.Set("msg", msg)
	}
	if errMsg != "" {
		q.Set("err", errMsg)
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

func (u *UI) fail(w http.ResponseWriter, err error) {
	u.log.Error("UI request failed", "err", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return 0, false
	}
	return id, true
}
