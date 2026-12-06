package handlers

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"

	"github.com/zer0-router/zer0/internal/catalog"
	"github.com/zer0-router/zer0/internal/keys"
	"github.com/zer0-router/zer0/internal/providers"
	"github.com/zer0-router/zer0/internal/routing"
	"github.com/zer0-router/zer0/internal/tokens"
)

// resolveModel resolves a plain model name. With an alias source configured
// the handler has already ruled out aliases, so the resolver's own alias step
// is skipped when it offers ResolveModel.
func (h *InferenceHandler) resolveModel(ctx context.Context, orgID, name string) ([]catalog.Entry, error) {
	if mr, ok := h.resolver.(modelResolver); ok && h.aliases != nil {
		return mr.ResolveModel(ctx, orgID, name)
	}
	return h.resolver.Resolve(ctx, orgID, name)
}

// requestNeeds lists the capabilities a chat request needs, in the catalog's
// order: vision (an image_url part), tools (tools or legacy functions),
// json (response_format json_object or json_schema).
func requestNeeds(cr *chatRequest, base *providers.ChatRequest) []string {
	var needs []string
	for _, m := range base.Messages {
		vision := false
		for _, p := range m.Parts {
			vision = vision || p.Type == "image_url"
		}
		if vision {
			needs = append(needs, catalog.CapVision)
			break
		}
	}
	if fn := strings.TrimSpace(string(cr.Functions)); len(cr.Tools) > 0 || (fn != "" && fn != "null" && fn != "[]") {
		needs = append(needs, catalog.CapTools)
	}
	if rf, ok := cr.ResponseFormat.(map[string]any); ok {
		if t, _ := rf["type"].(string); t == "json_object" || t == "json_schema" {
			needs = append(needs, catalog.CapJSON)
		}
	}
	return needs
}

// aliasAllowed: a token with a model allowlist may use an alias when the alias
// name is on it, or (as before multi-step aliases) when every step's model is.
func aliasAllowed(p tokens.Policy, a *catalog.Alias) bool {
	if !p.Restricted() || p.Allows(a.Alias, a.Alias) {
		return true
	}
	for _, st := range a.Steps {
		if !p.Allows(st.Model, st.Model) {
			return false
		}
	}
	return len(a.Steps) > 0
}

// serveAlias routes a request for an org alias: capability gate, allowlist,
// strategy order, per-step expansion (skipping models that lack a needed
// capability), then the normal executor.
func (h *InferenceHandler) serveAlias(w http.ResponseWriter, r *http.Request, rs *reqState, cr *chatRequest,
	base *providers.ChatRequest, alias *catalog.Alias, policy tokens.Policy, override []string) {
	ctx := r.Context()
	rs.alias = alias.Alias
	rs.canonical = alias.CanonicalModel

	if alias.EmbeddingOnly() {
		h.failEarly(w, rs, http.StatusBadRequest, "invalid_request_error", "capability_not_supported",
			fmt.Sprintf("The alias '%s' is an embedding alias; it cannot serve chat completions.", alias.Alias), "model")
		return
	}
	needs := requestNeeds(cr, base)
	var missing []string
	for _, n := range needs {
		if !alias.Declares(n) {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		h.failEarly(w, rs, http.StatusBadRequest, "invalid_request_error", "capability_not_supported",
			fmt.Sprintf("The alias '%s' does not support %s (it declares: %s). Use a model or alias that declares it, or ask an org owner/admin to add the capability on the Aliases page.",
				alias.Alias, strings.Join(missing, ", "), strings.Join(declared(alias), ", ")), "model")
		return
	}
	if !aliasAllowed(policy, alias) {
		h.failEarly(w, rs, http.StatusForbidden, "invalid_request_error", "model_not_allowed",
			fmt.Sprintf("This service token may not use model %q. An org owner/admin can change its allowed models on the Tokens page.", cr.Model), "model")
		return
	}

	strat, ok := routing.LookupStrategy(alias.Strategy)
	if !ok {
		slog.Warn("unknown alias strategy, using ordered", "request_id", rs.id, "alias", alias.Alias, "strategy", alias.Strategy)
		strat = routing.Ordered{}
	}
	steps := make([]routing.Step, len(alias.Steps))
	for i, st := range alias.Steps {
		steps[i] = routing.Step{Index: i, Provider: st.Provider, Model: st.Model, Weight: st.Weight}
	}
	ordered := strat.Order(routing.AliasKey{OrgID: rs.orgID, Name: alias.Alias}, steps, routing.StrategyRequest{Needs: needs})
	if len(ordered) > 0 {
		rs.canonical = ordered[0].Model
	}

	var stepEntries []routing.StepEntries
	cache := map[string][]catalog.Entry{}
	served, lacking := 0, 0
	for _, st := range ordered {
		entries, done := cache[st.Model]
		if !done {
			var err error
			entries, err = h.resolveModel(ctx, rs.orgID, st.Model)
			if err != nil {
				slog.Error("catalog resolve failed", "request_id", rs.id, "alias", alias.Alias, "error", err.Error())
				h.failEarly(w, rs, http.StatusServiceUnavailable, "upstream_error", "router_unavailable", "Routing is temporarily unavailable", "")
				return
			}
			cache[st.Model] = entries
		}
		if st.Provider != "" {
			var mine []catalog.Entry
			for _, e := range entries {
				if providers.CanonicalName(e.Provider) == providers.CanonicalName(st.Provider) {
					mine = append(mine, e)
				}
			}
			entries = mine
		}
		kept := routing.WithoutLacking(entries, needs)
		if len(entries) > 0 {
			served++
			if len(kept) == 0 {
				lacking++
			}
		}
		stepEntries = append(stepEntries, routing.StepEntries{Step: st, Entries: kept})
	}

	order, err := h.priority.ProviderOrder(ctx, rs.orgID)
	if err != nil {
		slog.Error("provider order failed", "request_id", rs.id, "error", err.Error())
		h.failEarly(w, rs, http.StatusServiceUnavailable, "upstream_error", "router_unavailable", "Routing is temporarily unavailable", "")
		return
	}
	var provs []string
	for _, se := range stepEntries {
		for _, e := range se.Entries {
			provs = append(provs, e.Provider)
		}
	}
	keysBy, keyByID, err := h.loadKeys(ctx, rs, provs)
	if err != nil {
		h.failEarly(w, rs, http.StatusServiceUnavailable, "upstream_error", "router_unavailable", "Routing is temporarily unavailable", "")
		return
	}

	plan := routing.BuildAliasPlan(stepEntries, order, override, keysBy)
	if len(plan) == 0 {
		msg := fmt.Sprintf("No step of the alias '%s' is served by a provider key in this organization.", alias.Alias)
		switch {
		case served > 0 && lacking == served:
			msg = fmt.Sprintf("No step of the alias '%s' has a model that supports %s.", alias.Alias, strings.Join(needs, ", "))
		case len(override) > 0:
			msg = fmt.Sprintf("No step of the alias '%s' is offered by providers in %s (%s)", alias.Alias, providersHeader, strings.Join(override, ","))
		}
		h.failEarly(w, rs, http.StatusNotFound, "invalid_request_error", "model_not_found", msg, "model")
		return
	}
	rs.maxAttempts = routing.AliasMaxAttempts(h.exec.MaxAttempts(), len(alias.Steps))

	secret := func(c routing.Candidate) (string, error) {
		k := keyByID[c.KeyID]
		if k == nil {
			return "", fmt.Errorf("key not loaded")
		}
		return h.decrypt(k)
	}
	if cr.Stream {
		h.serveStream(w, r, rs, base, plan, secret, cr.StreamOptions != nil && cr.StreamOptions.IncludeUsage)
		return
	}
	h.serveBlocking(w, r, rs, base, plan, secret)
}

func declared(a *catalog.Alias) []string {
	var out []string
	for _, c := range catalog.AllCapabilities {
		if a.Declares(c) {
			out = append(out, c)
		}
	}
	return out
}

// loadKeys loads the active keys of each distinct provider once.
func (h *InferenceHandler) loadKeys(ctx context.Context, rs *reqState, provs []string) (map[string][]*keys.ProviderKey, map[string]*keys.ProviderKey, error) {
	keysBy := map[string][]*keys.ProviderKey{}
	keyByID := map[string]*keys.ProviderKey{}
	sort.Strings(provs)
	for _, p := range provs {
		prov := providers.CanonicalName(p)
		if _, done := keysBy[prov]; done {
			continue
		}
		ks, err := h.keys.ActiveByOrgProvider(ctx, rs.orgID, prov)
		if err != nil {
			slog.Error("load keys failed", "request_id", rs.id, "provider", prov, "error", err.Error())
			return nil, nil, err
		}
		keysBy[prov] = ks
		for _, k := range ks {
			keyByID[k.ID] = k
		}
	}
	return keysBy, keyByID, nil
}
