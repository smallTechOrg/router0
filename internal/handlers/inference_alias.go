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

// resolveModel resolves a plain model name of the request's kind (rs.kind;
// chat by default). With an alias source configured the handler has already
// ruled out aliases, so the resolver's own alias step is skipped when it
// offers ResolveModelKind.
func (h *InferenceHandler) resolveModel(ctx context.Context, rs *reqState, name string) ([]catalog.Entry, error) {
	kind := rs.kindOrChat()
	if mr, ok := h.resolver.(modelResolver); ok && h.aliases != nil {
		return mr.ResolveModelKind(ctx, rs.orgID, name, kind)
	}
	if kr, ok := h.resolver.(kindResolver); ok {
		return kr.ResolveKind(ctx, rs.orgID, name, kind)
	}
	entries, err := h.resolver.Resolve(ctx, rs.orgID, name)
	if err != nil {
		return nil, err
	}
	var out []catalog.Entry // a plain Resolver: keep entries of the wanted kind (no kind = chat)
	for _, e := range entries {
		k := e.Kind
		if k == "" {
			k = catalog.KindChat
		}
		if k == kind {
			out = append(out, e)
		}
	}
	return out, nil
}

// servable drops entries whose provider cannot serve the request's kind
// (embeddings need an adapter that implements providers.Embedder).
func servable(rs *reqState, entries []catalog.Entry) []catalog.Entry {
	if rs.kindOrChat() != catalog.KindEmbedding {
		return entries
	}
	var out []catalog.Entry
	for _, e := range entries {
		if providers.SupportsEmbeddings(e.Provider) {
			out = append(out, e)
		}
	}
	return out
}

// notFoundMessage is the model_not_found message for a plain model name; it
// says so when the name is a model of another kind.
func (h *InferenceHandler) notFoundMessage(ctx context.Context, rs *reqState, name string) string {
	kind := rs.kindOrChat()
	msg := fmt.Sprintf("The model '%s' is not available for this organization.", name)
	if oc, isOC := h.resolver.(otherKindChecker); isOC {
		if other, err := oc.OtherKind(ctx, rs.orgID, name, kind); err == nil && other {
			if kind == catalog.KindEmbedding {
				return fmt.Sprintf("The model '%s' is not an embedding model; /v1/embeddings needs an embedding model (GET /v1/models lists them with router0.kind \"embedding\").", name)
			}
			return fmt.Sprintf("The model '%s' is not a chat model (embedding models are served by POST /v1/embeddings).", name)
		}
	}
	return msg
}

type secretFunc = func(routing.Candidate) (string, error)

func (h *InferenceHandler) secretFor(keyByID map[string]*keys.ProviderKey) secretFunc {
	return func(c routing.Candidate) (string, error) {
		k := keyByID[c.KeyID]
		if k == nil {
			return "", fmt.Errorf("key not loaded")
		}
		return h.decrypt(k)
	}
}

// modelPlan resolves a plain model name (of rs.kind), checks the token's
// allowlist and builds the candidate plan. On failure it has written the
// error response and returns ok=false.
func (h *InferenceHandler) modelPlan(ctx context.Context, w http.ResponseWriter, rs *reqState, model string,
	policy tokens.Policy, override []string) ([]routing.Candidate, secretFunc, bool) {
	entries, err := h.resolveModel(ctx, rs, model)
	if err != nil {
		slog.Error("catalog resolve failed", "request_id", rs.id, "error", err.Error())
		h.failEarly(w, rs, http.StatusServiceUnavailable, "upstream_error", "router_unavailable", "Routing is temporarily unavailable", "")
		return nil, nil, false
	}
	if len(entries) == 0 {
		h.failEarly(w, rs, http.StatusNotFound, "invalid_request_error", "model_not_found", h.notFoundMessage(ctx, rs, model), "model")
		return nil, nil, false
	}
	rs.canonical = entries[0].Canonical
	if !policy.Allows(rs.canonical, model) {
		h.failEarly(w, rs, http.StatusForbidden, "invalid_request_error", "model_not_allowed",
			fmt.Sprintf("This service token may not use model %q. An org owner/admin can change its allowed models on the Tokens page.", model), "model")
		return nil, nil, false
	}
	entries = servable(rs, entries)

	order, err := h.priority.ProviderOrder(ctx, rs.orgID)
	if err != nil {
		slog.Error("provider order failed", "request_id", rs.id, "error", err.Error())
		h.failEarly(w, rs, http.StatusServiceUnavailable, "upstream_error", "router_unavailable", "Routing is temporarily unavailable", "")
		return nil, nil, false
	}
	provs := make([]string, 0, len(entries))
	for _, e := range entries {
		provs = append(provs, e.Provider)
	}
	keysBy, keyByID, err := h.loadKeys(ctx, rs, provs)
	if err != nil {
		h.failEarly(w, rs, http.StatusServiceUnavailable, "upstream_error", "router_unavailable", "Routing is temporarily unavailable", "")
		return nil, nil, false
	}

	plan := routing.BuildPlan(entries, order, override, keysBy)
	if len(plan) == 0 {
		msg := fmt.Sprintf("No provider key in this organization serves the model '%s'.", model)
		if len(entries) == 0 {
			msg = fmt.Sprintf("No provider in this organization that offers the model '%s' can serve embeddings through router0.", model)
		} else if len(override) > 0 {
			msg = fmt.Sprintf("The model '%s' is not offered by providers in %s (%s)", model, providersHeader, strings.Join(override, ","))
		}
		h.failEarly(w, rs, http.StatusNotFound, "invalid_request_error", "model_not_found", msg, "model")
		return nil, nil, false
	}
	return plan, h.secretFor(keyByID), true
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
			fmt.Sprintf("The alias '%s' is an embedding alias; it cannot serve chat completions (use POST /v1/embeddings).", alias.Alias), "model")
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

	plan, secret, ok := h.aliasPlan(ctx, w, rs, alias, needs, override)
	if !ok {
		return
	}
	if cr.Stream {
		h.serveStream(w, r, rs, base, plan, secret, cr.StreamOptions != nil && cr.StreamOptions.IncludeUsage)
		return
	}
	h.serveBlocking(w, r, rs, base, plan, secret)
}

// aliasPlan orders an alias's steps by its strategy, expands each step to the
// providers serving its model (of rs.kind; skipping models known to lack a
// needed capability) and builds the candidate plan. It also raises the
// request's attempt limit for multi-step aliases. On failure it has written
// the error response and returns ok=false.
func (h *InferenceHandler) aliasPlan(ctx context.Context, w http.ResponseWriter, rs *reqState, alias *catalog.Alias,
	needs, override []string) ([]routing.Candidate, secretFunc, bool) {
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
			entries, err = h.resolveModel(ctx, rs, st.Model)
			if err != nil {
				slog.Error("catalog resolve failed", "request_id", rs.id, "alias", alias.Alias, "error", err.Error())
				h.failEarly(w, rs, http.StatusServiceUnavailable, "upstream_error", "router_unavailable", "Routing is temporarily unavailable", "")
				return nil, nil, false
			}
			entries = servable(rs, entries)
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
		return nil, nil, false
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
		return nil, nil, false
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
		return nil, nil, false
	}
	rs.maxAttempts = routing.AliasMaxAttempts(h.exec.MaxAttempts(), len(alias.Steps))
	return plan, h.secretFor(keyByID), true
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
