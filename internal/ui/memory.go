package ui

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"proxyllm/internal/logs"
	"proxyllm/internal/memory"
	"proxyllm/internal/store"
)

// --- memory: switch ---

// memoryPage: the first memory tab is Facts.
func (u *UI) memoryPage(w http.ResponseWriter, r *http.Request, _ store.User) {
	http.Redirect(w, r, "/ui/memory/facts", http.StatusSeeOther)
}

// enableMemory switches memory on only after both models answered.
func (u *UI) enableMemory(w http.ResponseWriter, r *http.Request, _ store.User) {
	_ = u.mem.EndAutoSetup(r.Context()) // set up by hand from now on
	s, err := u.mem.Settings(r.Context())
	if err != nil {
		u.fail(w, err)
		return
	}
	if err := u.mem.Check(r.Context(), s); err != nil {
		u.back(w, r, "/ui/memory/settings", "", "Memory stays off: "+err.Error())
		return
	}
	s.Enabled = true
	if err := u.mem.SaveSettings(r.Context(), s); err != nil {
		u.back(w, r, "/ui/memory/settings", "", err.Error())
		return
	}
	u.back(w, r, "/ui/memory/settings", "Both models answered — memory is on. Give API keys a memory expert on the Access page.", "")
}

func (u *UI) disableMemory(w http.ResponseWriter, r *http.Request, _ store.User) {
	_ = u.mem.EndAutoSetup(r.Context()) // set up by hand from now on
	s, err := u.mem.Settings(r.Context())
	if err != nil {
		u.fail(w, err)
		return
	}
	s.Enabled = false
	if err := u.mem.SaveSettings(r.Context(), s); err != nil {
		u.back(w, r, "/ui/memory/settings", "", err.Error())
		return
	}
	u.back(w, r, "/ui/memory/settings", "Memory is off. Facts are kept; chats get no memory until it is on again.", "")
}

func (u *UI) reembed(w http.ResponseWriter, r *http.Request, _ store.User) {
	if !u.mem.StartReembed() {
		u.back(w, r, "/ui/memory/settings", "", "Re-embedding is already running")
		return
	}
	u.back(w, r, "/ui/memory/settings", "Re-embedding started; reload this page to see the progress", "")
}

// --- memory: settings ---

// modelOption is a model in the memory settings' model lists; URL is its
// provider's base URL, which ties it to the provider entries that can call it.
type modelOption struct {
	ID, URL string
}

// modelChoices returns the usable models for memory: chat models (or
// unknown kind) and embedding models (or unknown kind).
func (u *UI) modelChoices(r *http.Request, ps []store.Provider) (chat, embed []modelOption, err error) {
	models, err := u.store.Models(r.Context(), store.ModelFilter{})
	if err != nil {
		return nil, nil, err
	}
	urls := map[int64]string{}
	for _, p := range ps {
		urls[p.ID] = p.BaseURL
	}
	for _, m := range models {
		if !m.Available || !m.ProviderOn {
			continue
		}
		o := modelOption{ID: m.ExposedID, URL: urls[m.ProviderID]}
		if m.Kind != "embedding" {
			chat = append(chat, o)
		}
		if m.Kind != "chat" {
			embed = append(embed, o)
		}
	}
	return chat, embed, nil
}

// callingProvider is the provider entry whose key a memory model is called
// with: the chosen one, else the model's own provider.
func (u *UI) callingProvider(r *http.Request, via, model string) string {
	if via != "" || model == "" {
		return via
	}
	if m, err := u.store.ModelByExposed(r.Context(), model); err == nil {
		return m.Provider
	}
	return ""
}

func (u *UI) memSettingsPage(w http.ResponseWriter, r *http.Request, user store.User) {
	s, err := u.mem.Settings(r.Context())
	if err != nil {
		u.fail(w, err)
		return
	}
	ps, err := u.store.Providers(r.Context())
	if err != nil {
		u.fail(w, err)
		return
	}
	chat, embed, err := u.modelChoices(r, ps)
	if err != nil {
		u.fail(w, err)
		return
	}
	st, err := u.mem.Status(r.Context())
	if err != nil {
		u.fail(w, err)
		return
	}
	changes, err := u.mem.AdminChanges(r.Context(), 50)
	if err != nil {
		u.fail(w, err)
		return
	}
	u.render(w, "memsettings", u.data(r, user, map[string]any{"Settings": s, "ChatModels": chat, "EmbedModels": embed,
		"Providers": ps, "Status": st, "Changes": changes,
		"ExtractProvider": u.callingProvider(r, s.ExtractVia, s.ExtractModel),
		"EmbedProvider":   u.callingProvider(r, s.EmbedVia, s.EmbedModel)}))
}

func formInt(r *http.Request, name string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(r.FormValue(name)))
	return n
}

func formFloat(r *http.Request, name string) float64 {
	f, _ := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(r.FormValue(name)), ",", "."), 64)
	return f
}

func (u *UI) saveMemSettings(w http.ResponseWriter, r *http.Request, _ store.User) {
	_ = u.mem.EndAutoSetup(r.Context()) // set up by hand from now on
	ctx := r.Context()
	old, err := u.mem.Settings(ctx)
	if err != nil {
		u.fail(w, err)
		return
	}
	s := old
	s.ExtractModel = strings.TrimSpace(r.FormValue("extract_model"))
	s.EmbedModel = strings.TrimSpace(r.FormValue("embed_model"))
	s.ExtractVia = strings.TrimSpace(r.FormValue("extract_via"))
	s.EmbedVia = strings.TrimSpace(r.FormValue("embed_via"))
	s.ZDR = r.FormValue("zdr") == "1"
	s.QueryInstruction = strings.ReplaceAll(r.FormValue("query_instruction"), `\n`, "\n")
	s.MinRelevance = formFloat(r, "min_relevance")
	s.BatchSize = formInt(r, "batch_size")
	s.BatchIdleSeconds = formFloat(r, "batch_idle_seconds")
	s.MaxChars = formInt(r, "max_chars")
	s.MaxCodeShare = formFloat(r, "max_code_share")
	s.MaxAttempts = formInt(r, "max_attempts")
	for _, c := range []struct{ model, via string }{{s.ExtractModel, s.ExtractVia}, {s.EmbedModel, s.EmbedVia}} {
		if c.model == "" {
			continue
		}
		mm, err := u.store.ModelByExposed(ctx, c.model)
		if err != nil || !mm.Available {
			u.back(w, r, "/ui/memory/settings", "", "Unknown model "+c.model+" — pick one from the list (Models page)")
			return
		}
		if c.via != "" && c.via != mm.Provider {
			own, err1 := u.store.Provider(ctx, mm.ProviderID)
			via, err2 := u.store.ProviderByName(ctx, c.via)
			if err1 != nil || err2 != nil || via.BaseURL != own.BaseURL {
				u.back(w, r, "/ui/memory/settings", "", "The key for "+c.model+" must be a provider with the same base URL as "+mm.Provider)
				return
			}
		}
	}
	if err := u.mem.SaveSettings(ctx, s); err != nil {
		u.back(w, r, "/ui/memory/settings", "", "Not saved: "+err.Error())
		return
	}
	msg := "Memory settings saved"
	if s.Enabled {
		// "On" means "works": a setting that breaks the models switches memory off.
		if err := u.mem.Check(ctx, s); err != nil {
			s.Enabled = false
			if err2 := u.mem.SaveSettings(ctx, s); err2 != nil {
				u.fail(w, err2)
				return
			}
			u.back(w, r, "/ui/memory/settings", "", "Saved, but memory is now off — "+err.Error())
			return
		}
		msg += "; both models answered"
	}
	if old.EmbedModel != "" && old.EmbedModel != s.EmbedModel {
		msg += ". The embedding model changed: run Re-embed all, until then stored facts are not found by search"
	}
	u.back(w, r, "/ui/memory/settings", msg, "")
}

// --- memory: experts ---

func (u *UI) expertsPage(w http.ResponseWriter, r *http.Request, user store.User) {
	ctx := r.Context()
	experts, err := u.mem.Experts(ctx)
	if err != nil {
		u.fail(w, err)
		return
	}
	counts, err := u.mem.FactCounts(ctx)
	if err != nil {
		u.fail(w, err)
		return
	}
	keys, err := u.store.APIKeys(ctx)
	if err != nil {
		u.fail(w, err)
		return
	}
	keysOf := map[string][]string{}
	for _, k := range keys {
		for _, e := range k.MemoryExperts {
			keysOf[e] = append(keysOf[e], k.Name)
		}
	}
	u.render(w, "experts", u.data(r, user, map[string]any{"Experts": experts, "Counts": counts, "KeysOf": keysOf}))
}

func (u *UI) createExpert(w http.ResponseWriter, r *http.Request, _ store.User) {
	b := memory.DefaultExpertValues(strings.TrimSpace(r.FormValue("name")))
	b.Description = strings.TrimSpace(r.FormValue("description"))
	if err := u.mem.CreateExpert(r.Context(), b); err != nil {
		u.back(w, r, "/ui/memory/experts", "", "Not created: "+err.Error())
		return
	}
	u.back(w, r, "/ui/memory/experts/"+url.PathEscape(b.Name), "Expert created with the default prompts", "")
}

func (u *UI) expertPage(w http.ResponseWriter, r *http.Request, user store.User) {
	ctx := r.Context()
	b, err := u.mem.Expert(ctx, r.PathValue("name"))
	if errors.Is(err, memory.ErrNotFound) {
		u.back(w, r, "/ui/memory/experts", "", "No such expert")
		return
	}
	if err != nil {
		u.fail(w, err)
		return
	}
	experts, err := u.mem.Experts(ctx)
	if err != nil {
		u.fail(w, err)
		return
	}
	counts, err := u.mem.FactCounts(ctx)
	if err != nil {
		u.fail(w, err)
		return
	}
	u.render(w, "expert", u.data(r, user, map[string]any{"Expert": b, "Experts": experts, "Facts": counts[b.Name],
		"ExtractFormat": memory.ExtractFormat, "UpdateFormat": memory.UpdateFormat}))
}

func (u *UI) saveExpert(w http.ResponseWriter, r *http.Request, _ store.User) {
	ctx := r.Context()
	b, err := u.mem.Expert(ctx, r.PathValue("name"))
	if err != nil {
		u.back(w, r, "/ui/memory/experts", "", "No such expert")
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	path := "/ui/memory/experts/" + url.PathEscape(b.Name)
	b.Description = strings.TrimSpace(r.FormValue("description"))
	b.ChatPrompt = r.FormValue("chat_prompt")
	b.ExtractPrompt = r.FormValue("extract_prompt")
	b.UpdatePrompt = r.FormValue("update_prompt")
	b.MinChars = formInt(r, "min_chars")
	b.TopK = formInt(r, "top_k")
	b.CoreMax = formInt(r, "core_max")
	b.RecentN = formInt(r, "recent_n")
	b.ForNewKeys = r.FormValue("for_new_keys") == "1"
	msg := "Expert saved"
	switch r.FormValue("reset") {
	case "chat":
		b.ChatPrompt, msg = memory.DefaultChatPrompt, "Chat prompt reset to the default"
	case "extract":
		b.ExtractPrompt, msg = memory.DefaultExtractPrompt, "Extraction prompt reset to the default"
	case "update":
		b.UpdatePrompt, msg = memory.DefaultUpdatePrompt, "Update prompt reset to the default"
	}
	if err := u.mem.UpdateExpert(ctx, b); err != nil {
		u.back(w, r, path, "", "Not saved: "+err.Error())
		return
	}
	u.back(w, r, path, msg, "")
}

func (u *UI) deleteExpert(w http.ResponseWriter, r *http.Request, _ store.User) {
	ctx := r.Context()
	name := r.PathValue("name")
	counts, err := u.mem.FactCounts(ctx)
	if err != nil {
		u.fail(w, err)
		return
	}
	if counts[name] > 0 && r.FormValue("confirm") != name {
		u.back(w, r, "/ui/memory/experts/"+url.PathEscape(name), "", "The expert has facts: type its name to confirm the deletion")
		return
	}
	if err := u.mem.DeleteExpert(ctx, name); err != nil {
		u.fail(w, err)
		return
	}
	if err := u.store.RemoveMemoryExpert(ctx, name); err != nil {
		u.fail(w, err)
		return
	}
	u.changedKeys()
	u.back(w, r, "/ui/memory/experts", "Expert "+name+" deleted and taken away from the keys that had it", "")
}

// --- memory: facts ---

func (u *UI) factsPage(w http.ResponseWriter, r *http.Request, user store.User) {
	ctx := r.Context()
	experts, err := u.mem.Experts(ctx)
	if err != nil {
		u.fail(w, err)
		return
	}
	expert := r.URL.Query().Get("expert")
	if expert == "" && len(experts) > 0 {
		expert = experts[0].Name
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	coreOnly := r.URL.Query().Get("core") == "1"
	data := u.data(r, user, map[string]any{"Experts": experts, "Expert": expert, "Query": q, "CoreOnly": coreOnly})
	var facts []memory.Fact
	if q != "" {
		facts, err = u.mem.Search(logs.WithCall(ctx, logs.Attr{Purpose: logs.PurposeSearch, Experts: []string{expert}}), []string{expert}, q, 50, -1)
		if err != nil {
			data["Error"] = "Search failed: " + err.Error()
		}
	} else {
		facts, err = u.mem.Facts(ctx, expert, coreOnly, 1000)
		if err != nil {
			u.fail(w, err)
			return
		}
	}
	data["Facts"] = facts
	u.render(w, "facts", data)
}

func factsPath(expert string) string { return "/ui/memory/facts?expert=" + url.QueryEscape(expert) }

func (u *UI) saveFact(w http.ResponseWriter, r *http.Request, _ store.User) {
	expert := r.FormValue("expert")
	changes, err := u.mem.Save(r.Context(), expert, r.FormValue("text"), r.FormValue("core") == "1")
	if err != nil {
		u.back(w, r, factsPath(expert), "", "Not saved: "+err.Error())
		return
	}
	var parts []string
	for _, c := range changes {
		parts = append(parts, c.Event+" “"+c.Text+"”")
	}
	if len(parts) == 0 {
		parts = []string{"no new facts extracted"}
	}
	u.back(w, r, factsPath(expert), "Saved: "+strings.Join(parts, "; "), "")
}

func (u *UI) factPage(w http.ResponseWriter, r *http.Request, user store.User) {
	ctx := r.Context()
	id := r.PathValue("id")
	f, err := u.mem.Fact(ctx, id)
	exists := err == nil
	if err != nil && !errors.Is(err, memory.ErrNotFound) {
		u.fail(w, err)
		return
	}
	events, expert, err := u.mem.History(ctx, id)
	if err != nil {
		u.fail(w, err)
		return
	}
	if !exists && len(events) == 0 {
		u.back(w, r, "/ui/memory/facts", "", "No such fact")
		return
	}
	if exists {
		expert = f.Expert
	}
	u.render(w, "fact", u.data(r, user, map[string]any{"ID": id, "Fact": f, "Exists": exists, "Events": events, "Expert": expert}))
}

func (u *UI) setFactCore(w http.ResponseWriter, r *http.Request, _ store.User) {
	core := r.FormValue("core") == "1"
	f, err := u.mem.Fact(r.Context(), r.PathValue("id"))
	if err != nil {
		u.back(w, r, "/ui/memory/facts", "", "No such fact")
		return
	}
	if err := u.mem.SetCore(r.Context(), "", f.ID, core); err != nil {
		u.fail(w, err)
		return
	}
	msg := "Fact is no longer core"
	if core {
		msg = "Fact marked as core"
	}
	u.back(w, r, factsPath(f.Expert), msg, "")
}

func (u *UI) revertChange(w http.ResponseWriter, r *http.Request, _ store.User) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := u.mem.RevertChange(r.Context(), id); err != nil {
		u.back(w, r, "/ui/memory/settings", "", fmt.Sprintf("Change #%d not reverted: %v", id, err))
		return
	}
	u.back(w, r, "/ui/memory/settings", fmt.Sprintf("Change #%d reverted", id), "")
}

func (u *UI) editFact(w http.ResponseWriter, r *http.Request, _ store.User) {
	id := r.PathValue("id")
	path := "/ui/memory/facts/" + url.PathEscape(id)
	if err := u.mem.EditFact(r.Context(), "", id, r.FormValue("text")); err != nil {
		u.back(w, r, path, "", "Not saved: "+err.Error())
		return
	}
	u.back(w, r, path, "Fact saved", "")
}

func (u *UI) deleteFact(w http.ResponseWriter, r *http.Request, _ store.User) {
	f, err := u.mem.Fact(r.Context(), r.PathValue("id"))
	if err != nil {
		u.back(w, r, "/ui/memory/facts", "", "No such fact")
		return
	}
	if err := u.mem.DeleteFact(r.Context(), "", f.ID); err != nil {
		u.fail(w, err)
		return
	}
	u.back(w, r, factsPath(f.Expert), "Fact deleted", "")
}
