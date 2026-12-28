package catalog

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zer0-router/zer0/internal/providers"
)

// Alias errors returned by the alias repository methods.
var (
	ErrAliasExists    = errors.New("catalog: alias already exists")
	ErrAliasShadows   = errors.New("catalog: alias equals an existing model name")
	ErrAliasInvalid   = errors.New("catalog: invalid alias or target")
	ErrAliasNotFound  = errors.New("catalog: alias not found")
	ErrAliasMultiStep = errors.New("catalog: alias has several steps")
)

// AliasError is a validation failure of an alias definition with a stable
// code (the API's error code) and a message that names the offending field.
type AliasError struct{ Code, Message string }

func (e *AliasError) Error() string { return e.Message }

func aliasErr(code, format string, args ...any) *AliasError {
	return &AliasError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Capabilities an alias can declare. chat is implied unless the alias is an
// embedding alias. embedding (served by POST /v1/embeddings) excludes the chat
// capabilities: an alias routes either chat completions or embeddings.
const (
	CapChat      = "chat"
	CapVision    = "vision"
	CapTools     = "tools"
	CapJSON      = "json"
	CapEmbedding = "embedding"
)

// AllCapabilities lists the declarable capabilities in display order.
var AllCapabilities = []string{CapChat, CapVision, CapTools, CapJSON, CapEmbedding}

// ChatCapabilities are the capabilities the catalog tracks per model.
var ChatCapabilities = []string{CapVision, CapTools, CapJSON}

// Strategy names stored on an alias. The routing package owns the registry;
// these are the built-in names.
const (
	StrategyOrdered    = "ordered"
	StrategyRoundRobin = "round_robin"
	StrategyWeighted   = "weighted"
)

// MaxAliasSteps bounds an alias's step list.
const MaxAliasSteps = 10

// WebSearchName is the canonical name of POST /v1/search in headers, messages,
// allowlists and the request log. No alias may take it: allowing the alias
// would also allow paid searches.
const WebSearchName = "web-search"

// AliasStep is one routing step: call Model on Provider ("" = any provider in
// the org's provider order) with that provider's keys. Weight is used by the
// weighted strategy (0 = fallback only).
type AliasStep struct {
	Provider string
	Model    string // canonical model id
	Weight   int
}

// Alias is an org-level model alias.
type Alias struct {
	Alias          string
	Description    string
	Capabilities   []string
	Strategy       string
	Steps          []AliasStep
	CanonicalModel string // the first step's model (kept for older readers)
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// Declares reports whether the alias declares a capability. chat is implied
// unless the alias is embedding-only.
func (a *Alias) Declares(capability string) bool {
	for _, c := range a.Capabilities {
		if c == capability {
			return true
		}
	}
	return capability == CapChat && !a.EmbeddingOnly()
}

// Kind is the catalog kind the alias's steps route to: embedding for an
// embedding alias, else chat.
func (a *Alias) Kind() string {
	if a.EmbeddingOnly() {
		return KindEmbedding
	}
	return KindChat
}

// EmbeddingOnly reports whether the alias declares embedding but not chat
// (an embedding alias; NormalizeCapabilities refuses mixing them).
func (a *Alias) EmbeddingOnly() bool {
	chat, emb := false, false
	for _, c := range a.Capabilities {
		chat = chat || c == CapChat
		emb = emb || c == CapEmbedding
	}
	return emb && !chat
}

// AliasSpec is an alias definition as submitted (create or full replace).
type AliasSpec struct {
	Alias        string
	Description  string
	Capabilities []string
	Strategy     string
	Steps        []AliasStep
}

var aliasNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._:-]{0,63}$`)

// NormalizeAlias lowercases and trims an alias name.
func NormalizeAlias(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// NormalizeCapabilities validates and normalises a capability list: lowercased,
// de-duplicated, in AllCapabilities order, chat added unless embedding was
// asked for. embedding cannot be combined with chat, vision, tools or json.
// Unknown names are an error.
func NormalizeCapabilities(in []string) ([]string, error) {
	have := map[string]bool{}
	for _, c := range in {
		c = strings.ToLower(strings.TrimSpace(c))
		valid := false
		for _, k := range AllCapabilities {
			valid = valid || k == c
		}
		if !valid {
			return nil, aliasErr("invalid_capabilities", "unknown capability %q (allowed: %s)", c, strings.Join(AllCapabilities, ", "))
		}
		have[c] = true
	}
	if have[CapEmbedding] {
		var mixed []string
		for _, k := range AllCapabilities {
			if have[k] && k != CapEmbedding {
				mixed = append(mixed, k)
			}
		}
		if len(mixed) > 0 {
			return nil, aliasErr("invalid_capabilities", "embedding cannot be combined with %s: an alias serves either chat completions or embeddings", strings.Join(mixed, ", "))
		}
	} else {
		have[CapChat] = true
	}
	out := []string{}
	for _, k := range AllCapabilities {
		if have[k] {
			out = append(out, k)
		}
	}
	return out, nil
}

// ---- reads ----

const aliasCols = `a.alias, a.description, a.capabilities, a.strategy, a.canonical_model, a.created_at, a.updated_at`

// ListAliases returns the org's aliases (with steps) ordered by alias.
func (r *Repository) ListAliases(ctx context.Context, orgID string) ([]Alias, error) {
	return r.loadAliases(ctx, orgID, "")
}

// GetAlias returns one alias with its steps, or nil if absent. name is normalised.
func (r *Repository) GetAlias(ctx context.Context, orgID, name string) (*Alias, error) {
	name = NormalizeAlias(name)
	if name == "" {
		return nil, nil
	}
	as, err := r.loadAliases(ctx, orgID, name)
	if err != nil || len(as) == 0 {
		return nil, err
	}
	return &as[0], nil
}

// Alias is GetAlias under the name the inference handler's AliasSource uses.
func (r *Repository) Alias(ctx context.Context, orgID, name string) (*Alias, error) {
	return r.GetAlias(ctx, orgID, name)
}

func (r *Repository) loadAliases(ctx context.Context, orgID, only string) ([]Alias, error) {
	rows, err := r.pool.Query(ctx, `
SELECT `+aliasCols+`, s.position, s.provider, s.model, s.weight
  FROM org_model_aliases a
  LEFT JOIN org_model_alias_steps s ON s.org_id = a.org_id AND s.alias = a.alias
 WHERE a.org_id = $1 AND ($2 = '' OR a.alias = $2)
 ORDER BY a.alias, s.position`, orgID, only)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Alias{}
	for rows.Next() {
		var a Alias
		var pos, weight *int
		var prov, model *string
		if err := rows.Scan(&a.Alias, &a.Description, &a.Capabilities, &a.Strategy, &a.CanonicalModel, &a.CreatedAt, &a.UpdatedAt,
			&pos, &prov, &model, &weight); err != nil {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].Alias != a.Alias {
			if a.Capabilities == nil {
				a.Capabilities = []string{}
			}
			out = append(out, a)
		}
		if pos == nil || model == nil {
			continue
		}
		st := AliasStep{Model: *model}
		if prov != nil {
			st.Provider = *prov
		}
		if weight != nil {
			st.Weight = *weight
		}
		last := &out[len(out)-1]
		last.Steps = append(last.Steps, st)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// An alias row without steps (written by an older gateway during a rolling
	// deploy) behaves as one any-provider step on canonical_model.
	for i := range out {
		if len(out[i].Steps) == 0 && out[i].CanonicalModel != "" {
			out[i].Steps = []AliasStep{{Model: out[i].CanonicalModel, Weight: 1}}
		}
	}
	return out, nil
}

// AliasTarget returns the canonical model of an alias's first step (already
// normalised name), or "" if there is no such alias.
func (r *Repository) AliasTarget(ctx context.Context, orgID, alias string) (string, error) {
	var t string
	err := r.pool.QueryRow(ctx,
		`SELECT canonical_model FROM org_model_aliases WHERE org_id=$1 AND alias=$2`, orgID, alias).Scan(&t)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return t, err
}

// ---- validation against the catalog ----

// StepCheck is the result of checking a definition's steps against the org
// catalog: the normalised steps and human-readable warnings (unknown
// capability support, providers that will be skipped for a capability).
type StepCheck struct {
	Steps    []AliasStep
	Warnings []string
}

// CheckSteps validates steps against the org's catalog and keys:
// 1..MaxAliasSteps steps; each provider registered and holding an active key;
// each model a model of the alias's kind (chat, or embedding for an embedding
// alias) that provider (or, for an any-provider step, some org provider) offers; no step pointing at another alias; no exact duplicate
// step; weights >= 0; a step whose model is "no" for a declared capability is
// rejected, "unknown" is accepted with a warning. caps must be normalised.
func (r *Repository) CheckSteps(ctx context.Context, orgID string, caps []string, steps []AliasStep) (*StepCheck, error) {
	if len(steps) == 0 {
		return nil, aliasErr("invalid_steps", "an alias needs at least one step")
	}
	if len(steps) > MaxAliasSteps {
		return nil, aliasErr("invalid_steps", "an alias has at most %d steps", MaxAliasSteps)
	}
	orgProvs, err := r.OrgProviders(ctx, orgID)
	if err != nil {
		return nil, err
	}
	hasKey := map[string]bool{}
	for _, p := range orgProvs {
		hasKey[p] = true
	}
	kind := KindChat
	for _, c := range caps {
		if c == CapEmbedding {
			kind = KindEmbedding
		}
	}
	out := &StepCheck{}
	seen := map[[2]string]int{}
	for i, st := range steps {
		prov := ""
		if strings.TrimSpace(st.Provider) != "" {
			prov = providers.CanonicalName(st.Provider)
			if _, err := providers.Get(prov); err != nil {
				return nil, aliasErr("unknown_provider", "steps[%d]: unknown provider %q", i, st.Provider)
			}
			if !hasKey[prov] {
				return nil, aliasErr("provider_not_configured", "steps[%d]: this organization has no active %s key", i, prov)
			}
			if kind == KindEmbedding && !providers.SupportsEmbeddings(prov) {
				return nil, aliasErr("capability_not_supported", "steps[%d]: router0 cannot call %s for embeddings", i, prov)
			}
		}
		raw := strings.TrimSpace(st.Model)
		if raw == "" {
			return nil, aliasErr("invalid_steps", "steps[%d]: model is required", i)
		}
		if st.Weight < 0 {
			return nil, aliasErr("invalid_weight", "steps[%d]: weight must be 0 or more", i)
		}
		model := Canonicalize(prov, raw)
		if t, err := r.AliasTarget(ctx, orgID, NormalizeAlias(raw)); err != nil {
			return nil, err
		} else if t != "" {
			return nil, aliasErr("invalid_steps", "steps[%d]: %q is an alias; a step must name a model", i, raw)
		}
		rows, err := r.stepRows(ctx, orgID, model, prov, kind)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 && model != NormalizeAlias(raw) {
			// The caller may have sent a provider-specific id that canonicalises
			// differently without the provider hint (or a canonical name as is).
			if alt, err := r.stepRows(ctx, orgID, NormalizeAlias(raw), prov, kind); err != nil {
				return nil, err
			} else if len(alt) > 0 {
				model, rows = NormalizeAlias(raw), alt
			}
		}
		if kind == KindEmbedding {
			rows = embeddingCapable(rows)
		}
		if len(rows) == 0 {
			hint := ""
			if other, err := r.HasOtherKind(ctx, orgID, model, kind); err == nil && other {
				hint = fmt.Sprintf(" (%q is not %s model; an alias's steps must all be %s models)", raw, article(kind), kind)
			}
			if prov != "" {
				return nil, aliasErr("model_not_offered", "steps[%d]: %s does not offer the %s model %q%s", i, prov, kind, raw, hint)
			}
			return nil, aliasErr("model_not_offered", "steps[%d]: no provider with an active key in this organization offers the %s model %q%s", i, kind, raw, hint)
		}
		k := [2]string{prov, model}
		if j, dup := seen[k]; dup {
			return nil, aliasErr("duplicate_step", "steps[%d] repeats steps[%d] (%s)", i, j, stepLabel(prov, model))
		}
		seen[k] = i
		for _, c := range caps {
			if c == CapChat || c == CapEmbedding {
				continue
			}
			var yes, unknown int
			var lacking []string
			for _, row := range rows {
				switch v := row.Caps.Get(c); {
				case v == nil:
					unknown++
				case *v:
					yes++
				default:
					lacking = append(lacking, row.Provider)
				}
			}
			switch {
			case yes == 0 && unknown == 0:
				return nil, aliasErr("capability_not_supported", "steps[%d]: %s does not support %s, which this alias declares", i, stepLabel(prov, model), c)
			case yes == 0:
				out.Warnings = append(out.Warnings, fmt.Sprintf("steps[%d]: %s support for %s is unknown; requests needing it will still be sent there", i, stepLabel(prov, model), c))
			case len(lacking) > 0:
				sort.Strings(lacking)
				out.Warnings = append(out.Warnings, fmt.Sprintf("steps[%d]: %s on %s does not support %s; that provider is skipped for requests needing it", i, model, strings.Join(lacking, ", "), c))
			}
		}
		allUnavailable := true
		for _, row := range rows {
			allUnavailable = allUnavailable && !row.Available
		}
		if allUnavailable {
			out.Warnings = append(out.Warnings, fmt.Sprintf("steps[%d]: %s is currently marked unavailable; it is used again after the next catalog refresh lists it", i, stepLabel(prov, model)))
		}
		out.Steps = append(out.Steps, AliasStep{Provider: prov, Model: model, Weight: st.Weight})
	}
	return out, nil
}

// embeddingCapable keeps the rows on providers router0 can call for embeddings.
func embeddingCapable(rows []Row) []Row {
	var out []Row
	for _, r := range rows {
		if providers.SupportsEmbeddings(r.Provider) {
			out = append(out, r)
		}
	}
	return out
}

func stepLabel(prov, model string) string {
	if prov == "" {
		return model + " (any provider)"
	}
	return model + " on " + prov
}

// stepRows returns the catalog rows of one kind of a canonical model on
// providers with an active key (one provider when prov is set), available or
// not (a row marked unavailable after a failure comes back on the next refresh).
func (r *Repository) stepRows(ctx context.Context, orgID, canonical, prov, kind string) ([]Row, error) {
	return r.query(ctx, `
SELECT `+rowCols+`
FROM org_model_catalog c
WHERE org_id=$1 AND canonical_model=$2 AND kind=$4 AND ($3='' OR provider=$3)`+activeKeyClause+`
ORDER BY provider, provider_model_id`, orgID, canonical, prov, kind)
}

// KnownCapabilities returns chat plus each tracked capability that at least
// one available catalog row of the model declares "yes" (used for aliases
// created from a single target, e.g. by the MCP tool). A model that is only
// an embedding model gets ["embedding"] (an embedding alias).
func (r *Repository) KnownCapabilities(ctx context.Context, orgID, canonical string) ([]string, error) {
	rows, err := r.Lookup(ctx, orgID, canonical, KindChat)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		emb, err := r.Lookup(ctx, orgID, canonical, KindEmbedding)
		if err != nil {
			return nil, err
		}
		if len(emb) > 0 {
			return []string{CapEmbedding}, nil
		}
	}
	caps := []string{CapChat}
	for _, c := range ChatCapabilities {
		for _, row := range rows {
			if v := row.Caps.Get(c); v != nil && *v {
				caps = append(caps, c)
				break
			}
		}
	}
	return caps, nil
}

// ---- writes ----

// checkName validates an alias name: syntax, not reserved for web search, not
// shadowing a chat or embedding model of the org catalog (canonical name or
// provider id).
func (r *Repository) checkName(ctx context.Context, orgID, alias string) error {
	if !aliasNameRe.MatchString(alias) {
		return ErrAliasInvalid
	}
	if Canonicalize("", alias) == WebSearchName {
		return aliasErr("alias_reserved", "the name %q is reserved for web search; choose another name", alias)
	}
	var shadows bool
	if err := r.pool.QueryRow(ctx, `
SELECT EXISTS (SELECT 1 FROM org_model_catalog
  WHERE org_id=$1 AND kind IN ('chat','embedding')
    AND (canonical_model=$2 OR canonical_model=$3 OR lower(provider_model_id)=$2))`,
		orgID, alias, Canonicalize("", alias)).Scan(&shadows); err != nil {
		return err
	}
	if shadows {
		return ErrAliasShadows
	}
	return nil
}

// SaveAlias stores a validated definition. create=true inserts (ErrAliasExists
// if the name is taken); create=false fully replaces an existing alias's
// description, capabilities, strategy and steps (ErrAliasNotFound if absent).
// The name is validated (ErrAliasInvalid, ErrAliasShadows, or an AliasError for
// a reserved name); steps must already have passed CheckSteps (or be a single
// any-provider step), capabilities NormalizeCapabilities, and the strategy the
// routing registry.
func (r *Repository) SaveAlias(ctx context.Context, orgID string, spec AliasSpec, createdBy string, create bool) (*Alias, error) {
	alias := NormalizeAlias(spec.Alias)
	if err := r.checkName(ctx, orgID, alias); err != nil {
		return nil, err
	}
	if len(spec.Steps) == 0 {
		return nil, aliasErr("invalid_steps", "an alias needs at least one step")
	}
	for _, st := range spec.Steps {
		if st.Model == alias {
			return nil, ErrAliasInvalid // alias of itself
		}
	}
	if spec.Strategy == "" {
		spec.Strategy = StrategyOrdered
	}
	if spec.Capabilities == nil {
		spec.Capabilities = []string{CapChat}
	}
	var cb any
	if createdBy != "" {
		cb = createdBy
	}
	var out *Alias
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		a := &Alias{Alias: alias, Description: spec.Description, Capabilities: spec.Capabilities, Strategy: spec.Strategy,
			Steps: spec.Steps, CanonicalModel: spec.Steps[0].Model}
		var err error
		if create {
			err = tx.QueryRow(ctx, `
INSERT INTO org_model_aliases (org_id, alias, canonical_model, created_by, description, capabilities, strategy)
VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING created_at, updated_at`,
				orgID, alias, a.CanonicalModel, cb, a.Description, a.Capabilities, a.Strategy).Scan(&a.CreatedAt, &a.UpdatedAt)
			var pe *pgconn.PgError
			if errors.As(err, &pe) && pe.Code == "23505" {
				return ErrAliasExists
			}
		} else {
			err = tx.QueryRow(ctx, `
UPDATE org_model_aliases SET canonical_model=$3, description=$4, capabilities=$5, strategy=$6, updated_at=NOW()
 WHERE org_id=$1 AND alias=$2 RETURNING created_at, updated_at`,
				orgID, alias, a.CanonicalModel, a.Description, a.Capabilities, a.Strategy).Scan(&a.CreatedAt, &a.UpdatedAt)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrAliasNotFound
			}
		}
		if err != nil {
			return err
		}
		if err := replaceSteps(ctx, tx, orgID, alias, a.Steps); err != nil {
			return err
		}
		out = a
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func replaceSteps(ctx context.Context, tx pgx.Tx, orgID, alias string, steps []AliasStep) error {
	if _, err := tx.Exec(ctx, `DELETE FROM org_model_alias_steps WHERE org_id=$1 AND alias=$2`, orgID, alias); err != nil {
		return err
	}
	for i, st := range steps {
		var prov any
		if st.Provider != "" {
			prov = st.Provider
		}
		if _, err := tx.Exec(ctx, `INSERT INTO org_model_alias_steps (org_id, alias, position, provider, model, weight) VALUES ($1,$2,$3,$4,$5,$6)`,
			orgID, alias, i, prov, st.Model, st.Weight); err != nil {
			return err
		}
	}
	return nil
}

// singleTarget validates a single-target alias (the legacy API body and the
// MCP tool): the target is canonicalised, need not exist yet, and must not be
// the alias itself or another alias.
func (r *Repository) singleTarget(ctx context.Context, orgID, alias, target string) (string, error) {
	if !aliasNameRe.MatchString(alias) || strings.TrimSpace(target) == "" {
		return "", ErrAliasInvalid
	}
	canonical := Canonicalize("", target)
	if canonical == alias {
		return "", ErrAliasInvalid
	}
	if t, err := r.AliasTarget(ctx, orgID, canonical); err != nil {
		return "", err
	} else if t != "" {
		return "", ErrAliasInvalid // chains are not resolved
	}
	return canonical, nil
}

// CreateAlias stores alias -> canonical(target) as a single any-provider,
// ordered step. The target need not exist yet. Capabilities are chat plus
// what the target is known to support. Errors: ErrAliasInvalid,
// ErrAliasShadows, ErrAliasExists. createdBy may be "".
func (r *Repository) CreateAlias(ctx context.Context, orgID, alias, target, createdBy string) (*Alias, error) {
	alias = NormalizeAlias(alias)
	canonical, err := r.singleTarget(ctx, orgID, alias, target)
	if err != nil {
		return nil, err
	}
	caps, err := r.KnownCapabilities(ctx, orgID, canonical)
	if err != nil {
		return nil, err
	}
	return r.SaveAlias(ctx, orgID, AliasSpec{Alias: alias, Capabilities: caps, Strategy: StrategyOrdered,
		Steps: []AliasStep{{Model: canonical, Weight: 1}}}, createdBy, true)
}

// UpsertAlias is CreateAlias that repoints an existing single-step alias
// instead of failing with ErrAliasExists (its description and capabilities are
// kept). previous is the old target ("" if new). An alias with several steps
// is not repointed: ErrAliasMultiStep.
func (r *Repository) UpsertAlias(ctx context.Context, orgID, alias, target, createdBy string) (a *Alias, previous string, err error) {
	alias = NormalizeAlias(alias)
	canonical, err := r.singleTarget(ctx, orgID, alias, target)
	if err != nil {
		return nil, "", err
	}
	cur, err := r.GetAlias(ctx, orgID, alias)
	if err != nil {
		return nil, "", err
	}
	if cur == nil {
		a, err := r.CreateAlias(ctx, orgID, alias, target, createdBy)
		return a, "", err
	}
	if len(cur.Steps) > 1 {
		return nil, "", ErrAliasMultiStep
	}
	caps := cur.Capabilities
	// Repointing across kinds (chat <-> embedding) takes the new target's capabilities.
	if known, err := r.KnownCapabilities(ctx, orgID, canonical); err != nil {
		return nil, "", err
	} else if embeddingCaps(known) != cur.EmbeddingOnly() {
		caps = known
	}
	a, err = r.SaveAlias(ctx, orgID, AliasSpec{Alias: alias, Description: cur.Description, Capabilities: caps,
		Strategy: cur.Strategy, Steps: []AliasStep{{Model: canonical, Weight: 1}}}, createdBy, false)
	return a, cur.CanonicalModel, err
}

func article(kind string) string {
	if kind == KindEmbedding {
		return "an embedding"
	}
	return "a " + kind
}

func embeddingCaps(caps []string) bool {
	return (&Alias{Capabilities: caps}).EmbeddingOnly()
}

// DeleteAlias removes an alias (and its steps); ErrAliasNotFound if absent.
func (r *Repository) DeleteAlias(ctx context.Context, orgID, alias string) error {
	tag, err := r.pool.Exec(ctx, `DELETE FROM org_model_aliases WHERE org_id=$1 AND alias=$2`, orgID, NormalizeAlias(alias))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrAliasNotFound
	}
	return nil
}

// ProviderModel is one chat or embedding model a provider offers, for the
// alias editor.
type ProviderModel struct {
	Kind            string // chat | embedding
	Canonical       string
	ProviderModelID string
	Available       bool
	Caps            Caps
}

// ModelsByProvider lists, per provider with an active key, its chat and
// embedding models (one entry per kind and canonical model, the provider
// model id picked like the resolver does) with capability flags. Embedding
// models are listed only for providers router0 can call for embeddings.
// Search-only providers have no models and are left out.
func (r *Repository) ModelsByProvider(ctx context.Context, orgID string) (map[string][]ProviderModel, []string, error) {
	all, err := r.OrgProviders(ctx, orgID)
	if err != nil {
		return nil, nil, err
	}
	var provs []string
	for _, p := range all {
		if providers.ServesModels(p) {
			provs = append(provs, p)
		}
	}
	rows, err := r.List(ctx, orgID, "", KindChat, false)
	if err != nil {
		return nil, nil, err
	}
	embRows, err := r.List(ctx, orgID, "", KindEmbedding, false)
	if err != nil {
		return nil, nil, err
	}
	for _, row := range embRows {
		if providers.SupportsEmbeddings(row.Provider) {
			rows = append(rows, row)
		}
	}
	hasKey := map[string]bool{}
	for _, p := range provs {
		hasKey[p] = true
	}
	best := map[[3]string]Row{}
	for _, row := range rows {
		if !hasKey[row.Provider] {
			continue
		}
		k := [3]string{row.Provider, row.Kind, row.Canonical}
		cur, ok := best[k]
		if !ok || (row.Available && !cur.Available) || (row.Available == cur.Available && better(row, cur, "")) {
			best[k] = row
		}
	}
	out := map[string][]ProviderModel{}
	for _, p := range provs {
		out[p] = []ProviderModel{}
	}
	for k, row := range best {
		out[k[0]] = append(out[k[0]], ProviderModel{Kind: row.Kind, Canonical: row.Canonical, ProviderModelID: row.ProviderModelID, Available: row.Available, Caps: row.Caps})
	}
	for p := range out {
		sort.Slice(out[p], func(i, j int) bool {
			a, b := out[p][i], out[p][j]
			if a.Kind != b.Kind {
				return a.Kind == KindChat
			}
			return a.Canonical < b.Canonical
		})
	}
	return out, provs, nil
}
