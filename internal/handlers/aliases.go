package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/zer0-router/zer0/internal/catalog"
	"github.com/zer0-router/zer0/internal/routing"
)

// AliasesHandler serves the alias API: GET/POST /api/aliases,
// GET/PUT/DELETE /api/aliases/{alias} and GET /api/catalog/providers (the
// alias editor's provider -> model pickers).
type AliasesHandler struct {
	repo   *catalog.Repository
	orgID  func(*http.Request) string
	userID func(*http.Request) string
}

// NewAliasesHandler builds the handler. orgID and userID extract the caller's
// org and user ids from the request (auth.OrgIDFromCtx / auth.UserIDFromCtx);
// an empty orgID yields 401, userID may return "". Role gating (owner/admin
// on POST, PUT and DELETE) is applied by the router via auth.RequireOrgRole.
func NewAliasesHandler(repo *catalog.Repository, orgID, userID func(*http.Request) string) *AliasesHandler {
	return &AliasesHandler{repo: repo, orgID: orgID, userID: userID}
}

// MaxAliasDescription bounds an alias description (characters).
const MaxAliasDescription = 500

type aliasStepJSON struct {
	Provider *string `json:"provider"` // null = any provider
	Model    string  `json:"model"`
	Weight   int     `json:"weight"`
}

type aliasOut struct {
	Alias          string          `json:"alias"`
	Description    string          `json:"description"`
	Capabilities   []string        `json:"capabilities"`
	Strategy       string          `json:"strategy"`
	Steps          []aliasStepJSON `json:"steps"`
	CanonicalModel string          `json:"canonical_model"` // first step's model (compatibility)
	CreatedAt      time.Time       `json:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
	Warnings       []string        `json:"warnings,omitempty"`
}

func toAliasOut(a catalog.Alias) aliasOut {
	o := aliasOut{Alias: a.Alias, Description: a.Description, Capabilities: a.Capabilities, Strategy: a.Strategy,
		CanonicalModel: a.CanonicalModel, CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt, Steps: []aliasStepJSON{}}
	if o.Capabilities == nil {
		o.Capabilities = []string{}
	}
	for _, st := range a.Steps {
		s := aliasStepJSON{Model: st.Model, Weight: st.Weight}
		if st.Provider != "" {
			p := st.Provider
			s.Provider = &p
		}
		o.Steps = append(o.Steps, s)
	}
	return o
}

func aliasJSON(as []catalog.Alias) []aliasOut {
	out := make([]aliasOut, 0, len(as))
	for _, a := range as {
		out = append(out, toAliasOut(a))
	}
	return out
}

func (h *AliasesHandler) org(w http.ResponseWriter, r *http.Request) string {
	org := h.orgID(r)
	if org == "" {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_token", "authentication required")
	}
	return org
}

// List handles GET /api/aliases.
func (h *AliasesHandler) List(w http.ResponseWriter, r *http.Request) {
	org := h.org(w, r)
	if org == "" {
		return
	}
	as, err := h.repo.ListAliases(r.Context(), org)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "internal_error", "failed to list aliases")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"aliases": aliasJSON(as)})
}

// Get handles GET /api/aliases/{alias}.
func (h *AliasesHandler) Get(w http.ResponseWriter, r *http.Request) {
	org := h.org(w, r)
	if org == "" {
		return
	}
	a, err := h.repo.GetAlias(r.Context(), org, chi.URLParam(r, "alias"))
	switch {
	case err != nil:
		writeError(w, http.StatusInternalServerError, "server_error", "internal_error", "failed to load alias")
	case a == nil:
		writeError(w, http.StatusNotFound, "invalid_request_error", "alias_not_found", "alias not found")
	default:
		writeJSON(w, http.StatusOK, toAliasOut(*a))
	}
}

type aliasBody struct {
	Alias          string          `json:"alias"`
	CanonicalModel string          `json:"canonical_model"` // legacy single-target body
	Description    string          `json:"description"`
	Capabilities   []string        `json:"capabilities"`
	Strategy       string          `json:"strategy"`
	Steps          []aliasStepBody `json:"steps"`
}

type aliasStepBody struct {
	Provider *string `json:"provider"`
	Model    string  `json:"model"`
	Weight   *int    `json:"weight"` // default 1
}

// spec validates everything that does not need the catalog and converts the
// body; CheckSteps does the rest.
func (b *aliasBody) spec() (catalog.AliasSpec, error) {
	sp := catalog.AliasSpec{Alias: b.Alias, Description: strings.TrimSpace(b.Description), Strategy: strings.TrimSpace(b.Strategy)}
	if len([]rune(sp.Description)) > MaxAliasDescription {
		return sp, &catalog.AliasError{Code: "invalid_description", Message: "description is at most 500 characters"}
	}
	caps, err := catalog.NormalizeCapabilities(b.Capabilities)
	if err != nil {
		return sp, err
	}
	sp.Capabilities = caps
	if sp.Strategy == "" {
		sp.Strategy = catalog.StrategyOrdered
	}
	if _, ok := routing.LookupStrategy(sp.Strategy); !ok {
		return sp, &catalog.AliasError{Code: "invalid_strategy", Message: "strategy must be one of " + strings.Join(routing.StrategyNames(), ", ")}
	}
	positive := false
	for _, st := range b.Steps {
		w := 1
		if st.Weight != nil {
			w = *st.Weight
		}
		positive = positive || w > 0
		s := catalog.AliasStep{Model: st.Model, Weight: w}
		if st.Provider != nil {
			s.Provider = strings.TrimSpace(*st.Provider)
		}
		sp.Steps = append(sp.Steps, s)
	}
	if sp.Strategy == catalog.StrategyWeighted && len(sp.Steps) > 0 && !positive {
		return sp, &catalog.AliasError{Code: "invalid_weight", Message: "a weighted alias needs at least one step with a positive weight"}
	}
	return sp, nil
}

// Create handles POST /api/aliases (owner/admin; gated by the router). The
// body is a full definition; the legacy {"alias","canonical_model"} body still
// creates a single any-provider step.
func (h *AliasesHandler) Create(w http.ResponseWriter, r *http.Request) {
	org := h.org(w, r)
	if org == "" {
		return
	}
	var body aliasBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", "invalid JSON body")
		return
	}
	uid := ""
	if h.userID != nil {
		uid = h.userID(r)
	}
	if body.Steps == nil && strings.TrimSpace(body.CanonicalModel) != "" {
		a, err := h.repo.CreateAlias(r.Context(), org, body.Alias, body.CanonicalModel, uid)
		if err != nil {
			writeAliasError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, toAliasOut(*a))
		return
	}
	h.save(w, r, org, uid, body, true)
}

// Replace handles PUT /api/aliases/{alias}: a full replace of description,
// capabilities, strategy and steps (owner/admin). The name is not changed.
func (h *AliasesHandler) Replace(w http.ResponseWriter, r *http.Request) {
	org := h.org(w, r)
	if org == "" {
		return
	}
	var body aliasBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", "invalid JSON body")
		return
	}
	name := catalog.NormalizeAlias(chi.URLParam(r, "alias"))
	if body.Alias != "" && catalog.NormalizeAlias(body.Alias) != name {
		writeError(w, http.StatusUnprocessableEntity, "invalid_request_error", "invalid_alias", "an alias cannot be renamed; create a new one and delete this one")
		return
	}
	body.Alias = name
	if cur, err := h.repo.GetAlias(r.Context(), org, name); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "internal_error", "failed to load alias")
		return
	} else if cur == nil {
		writeError(w, http.StatusNotFound, "invalid_request_error", "alias_not_found", "alias not found")
		return
	}
	uid := ""
	if h.userID != nil {
		uid = h.userID(r)
	}
	h.save(w, r, org, uid, body, false)
}

func (h *AliasesHandler) save(w http.ResponseWriter, r *http.Request, org, uid string, body aliasBody, create bool) {
	sp, err := body.spec()
	if err != nil {
		writeAliasError(w, err)
		return
	}
	chk, err := h.repo.CheckSteps(r.Context(), org, sp.Capabilities, sp.Steps)
	if err != nil {
		writeAliasError(w, err)
		return
	}
	sp.Steps = chk.Steps
	a, err := h.repo.SaveAlias(r.Context(), org, sp, uid, create)
	if err != nil {
		writeAliasError(w, err)
		return
	}
	out := toAliasOut(*a)
	out.Warnings = chk.Warnings
	if out.Warnings == nil {
		out.Warnings = []string{}
	}
	status := http.StatusOK
	if create {
		status = http.StatusCreated
	}
	writeJSON(w, status, out)
}

func writeAliasError(w http.ResponseWriter, err error) {
	var ae *catalog.AliasError
	switch {
	case errors.As(err, &ae):
		writeError(w, http.StatusUnprocessableEntity, "invalid_request_error", ae.Code, ae.Message)
	case errors.Is(err, catalog.ErrAliasExists):
		writeError(w, http.StatusConflict, "invalid_request_error", "alias_conflict", "alias already exists")
	case errors.Is(err, catalog.ErrAliasNotFound):
		writeError(w, http.StatusNotFound, "invalid_request_error", "alias_not_found", "alias not found")
	case errors.Is(err, catalog.ErrAliasShadows):
		writeError(w, http.StatusUnprocessableEntity, "invalid_request_error", "alias_shadows_model", "alias must not equal an existing model name")
	case errors.Is(err, catalog.ErrAliasInvalid):
		writeError(w, http.StatusUnprocessableEntity, "invalid_request_error", "invalid_alias",
			"alias must be 1-64 chars of a-z, 0-9, '.', '_', ':', '-', must not point at itself or at another alias, and needs a model")
	default:
		writeError(w, http.StatusInternalServerError, "server_error", "internal_error", "failed to save alias")
	}
}

// Delete handles DELETE /api/aliases/{alias} (owner/admin; gated by the router).
func (h *AliasesHandler) Delete(w http.ResponseWriter, r *http.Request) {
	org := h.org(w, r)
	if org == "" {
		return
	}
	err := h.repo.DeleteAlias(r.Context(), org, chi.URLParam(r, "alias"))
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, catalog.ErrAliasNotFound):
		writeError(w, http.StatusNotFound, "invalid_request_error", "alias_not_found", "alias not found")
	default:
		writeError(w, http.StatusInternalServerError, "server_error", "internal_error", "failed to delete alias")
	}
}

// ProviderModels handles GET /api/catalog/providers: per provider with an
// active key, its chat and embedding models (kind) with capability flags
// (true / false / null = unknown), plus the strategies and capabilities an alias can use.
func (h *AliasesHandler) ProviderModels(w http.ResponseWriter, r *http.Request) {
	org := h.org(w, r)
	if org == "" {
		return
	}
	byProv, provs, err := h.repo.ModelsByProvider(r.Context(), org)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "internal_error", "failed to load models")
		return
	}
	type modelOut struct {
		Kind            string           `json:"kind"` // chat | embedding
		Model           string           `json:"model"`
		ProviderModelID string           `json:"provider_model_id"`
		Available       bool             `json:"available"`
		Capabilities    map[string]*bool `json:"capabilities"`
	}
	type provOut struct {
		Provider string     `json:"provider"`
		Models   []modelOut `json:"models"`
	}
	out := []provOut{}
	for _, p := range provs {
		po := provOut{Provider: p, Models: []modelOut{}}
		for _, m := range byProv[p] {
			po.Models = append(po.Models, modelOut{Kind: m.Kind, Model: m.Canonical, ProviderModelID: m.ProviderModelID, Available: m.Available,
				Capabilities: map[string]*bool{catalog.CapVision: m.Caps.Vision, catalog.CapTools: m.Caps.Tools, catalog.CapJSON: m.Caps.JSON}})
		}
		out = append(out, po)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"providers": out, "strategies": routing.StrategyNames(), "capabilities": catalog.AllCapabilities,
	})
}
