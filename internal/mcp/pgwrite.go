package mcp

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zer0-router/zer0/internal/catalog"
	"github.com/zer0-router/zer0/internal/keys"
	"github.com/zer0-router/zer0/internal/tokens"
)

// KeyStateAdmin resets and evicts a key's cached live state (keystate.PGStore).
type KeyStateAdmin interface {
	Reset(ctx context.Context, keyID string) error
	Invalidate(keyID string)
}

// WriteDeps are the repositories the dashboard API uses; the write tools go
// through the same ones so validation and cache eviction stay in one place.
type WriteDeps struct {
	Tokens       *tokens.Repository  // must be the verifier's repository (revocation evicts its cache)
	TokenBudgets *tokens.BudgetGuard // optional; evicted on token budget changes
	Keys         *keys.Repository
	Priority     *keys.PriorityStore
	KeyState     KeyStateAdmin // optional; evicted/reset on key budget and status changes
	Catalog      *catalog.Repository
}

// PGWriter is the Postgres-backed Writer.
type PGWriter struct {
	pool *pgxpool.Pool
	d    WriteDeps
}

func NewPGWriter(pool *pgxpool.Pool, d WriteDeps) *PGWriter { return &PGWriter{pool: pool, d: d} }

// userID is the router0 user linked to the caller's Zer0 identity ("" if none,
// e.g. a Zer0 admin who never signed in to the dashboard).
func (w *PGWriter) userID(ctx context.Context, by Actor) string {
	if by.Sub == "" {
		return ""
	}
	var id string
	err := w.pool.QueryRow(ctx, `SELECT id::text FROM users WHERE zer0_tenant=$1 AND zer0_sub=$2`, by.Tenant, by.Sub).Scan(&id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return ""
	}
	return id
}

func tokenSummary(t tokens.Token) TokenSummary {
	return TokenSummary{ID: t.ID, Name: t.Name, Prefix: t.Prefix, MonthlyBudgetUSD: t.MonthlyBudgetUSD, Revoked: t.RevokedAt != nil}
}

// findToken resolves a token by id (live or revoked) or by name (live only;
// exact, then case-insensitive when unambiguous).
func (w *PGWriter) findToken(ctx context.Context, orgID, ref string, liveOnly bool) (tokens.Token, error) {
	list, err := w.d.Tokens.List(ctx, orgID)
	if err != nil {
		return tokens.Token{}, err
	}
	for _, t := range list {
		if t.ID == ref && (!liveOnly || t.RevokedAt == nil) {
			return t, nil
		}
	}
	var fold []tokens.Token
	for _, t := range list {
		if t.RevokedAt != nil {
			continue
		}
		if t.Name == ref {
			return t, nil
		}
		if strings.EqualFold(t.Name, ref) {
			fold = append(fold, t)
		}
	}
	if len(fold) == 1 {
		return fold[0], nil
	}
	return tokens.Token{}, userError("No live service token named or with id '" + ref + "'. The Service tokens page lists them.")
}

func (w *PGWriter) CreateToken(ctx context.Context, orgID string, by Actor, name string) (TokenSummary, string, error) {
	t, full, err := w.d.Tokens.Create(ctx, orgID, w.userID(ctx, by), name)
	switch {
	case errors.Is(err, tokens.ErrNameExists):
		return TokenSummary{}, "", userError("A live service token named '" + name + "' already exists. Pick another name or revoke that one first.")
	case errors.Is(err, tokens.ErrInvalidName):
		return TokenSummary{}, "", userError(tokenNameRule)
	case err != nil:
		return TokenSummary{}, "", err
	}
	return tokenSummary(*t), full, nil
}

func (w *PGWriter) RevokeToken(ctx context.Context, orgID string, by Actor, ref string) (TokenSummary, bool, error) {
	t, err := w.findToken(ctx, orgID, ref, false)
	if err != nil {
		return TokenSummary{}, false, err
	}
	already := t.RevokedAt != nil
	if err := w.d.Tokens.Revoke(ctx, orgID, t.ID, w.userID(ctx, by)); err != nil {
		if errors.Is(err, tokens.ErrNotFound) {
			return TokenSummary{}, false, userError("That service token no longer exists.")
		}
		return TokenSummary{}, false, err
	}
	s := tokenSummary(t)
	s.Revoked = true
	return s, already, nil
}

func (w *PGWriter) SetTokenBudget(ctx context.Context, orgID, ref string, budget *float64) (TokenSummary, TokenSummary, error) {
	t, err := w.findToken(ctx, orgID, ref, true)
	if err != nil {
		return TokenSummary{}, TokenSummary{}, err
	}
	if err := w.d.Tokens.SetBudget(ctx, orgID, t.ID, budget); err != nil {
		if errors.Is(err, tokens.ErrNotFound) {
			return TokenSummary{}, TokenSummary{}, userError("That service token was revoked or no longer exists.")
		}
		return TokenSummary{}, TokenSummary{}, err
	}
	if w.d.TokenBudgets != nil {
		w.d.TokenBudgets.Evict(t.ID)
	}
	before := tokenSummary(t)
	after := before
	after.MonthlyBudgetUSD = budget
	return before, after, nil
}

func keySummary(k *keys.ProviderKey) KeySummary {
	return KeySummary{ID: k.ID, Provider: k.Provider, Label: k.Label, Status: k.Status, MonthlyBudgetUSD: k.MonthlyBudgetUSD}
}

// findKey resolves a non-deleted key by id or label (case-insensitive),
// optionally within one provider.
func (w *PGWriter) findKey(ctx context.Context, orgID, ref, provider string) (*keys.ProviderKey, error) {
	ks, err := w.d.Keys.ListByOrg(ctx, orgID)
	if err != nil {
		return nil, err
	}
	var hits []*keys.ProviderKey
	for _, k := range ks {
		if provider != "" && !strings.EqualFold(k.Provider, provider) {
			continue
		}
		if k.ID == ref {
			return k, nil
		}
		if strings.EqualFold(k.Label, ref) {
			hits = append(hits, k)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		msg := "No provider key labelled '" + ref + "'"
		if provider != "" {
			msg += " for provider " + provider
		}
		return nil, userError(msg + ". get_credits lists the keys by provider and label.")
	}
	provs := make([]string, 0, len(hits))
	for _, k := range hits {
		provs = append(provs, k.Provider)
	}
	return nil, userError("Several keys are labelled '" + ref + "' (" + strings.Join(provs, ", ") + "); say which provider.")
}

func (w *PGWriter) SetKeyBudget(ctx context.Context, orgID, ref, provider string, budget *float64) (KeySummary, KeySummary, error) {
	k, err := w.findKey(ctx, orgID, ref, provider)
	if err != nil {
		return KeySummary{}, KeySummary{}, err
	}
	upd, err := w.d.Keys.Update(ctx, k.ID, orgID, keys.KeyUpdate{SetBudget: true, Budget: budget})
	if errors.Is(err, keys.ErrNotFound) {
		return KeySummary{}, KeySummary{}, userError("That provider key no longer exists.")
	}
	if err != nil {
		return KeySummary{}, KeySummary{}, err
	}
	if w.d.KeyState != nil {
		w.d.KeyState.Invalidate(k.ID) // a changed budget applies to the next request
	}
	return keySummary(k), keySummary(upd), nil
}

func (w *PGWriter) SetKeyEnabled(ctx context.Context, orgID, ref, provider string, enable bool) (KeySummary, KeySummary, error) {
	k, err := w.findKey(ctx, orgID, ref, provider)
	if err != nil {
		return KeySummary{}, KeySummary{}, err
	}
	before := keySummary(k)
	if !enable {
		// Same as Delete on the dashboard: the key leaves routing for good.
		if err := w.d.Keys.Disable(ctx, k.ID, orgID); err != nil {
			if errors.Is(err, keys.ErrNotFound) {
				return KeySummary{}, KeySummary{}, userError("That provider key no longer exists.")
			}
			return KeySummary{}, KeySummary{}, err
		}
		if w.d.KeyState != nil {
			w.d.KeyState.Invalidate(k.ID)
		}
		after := before
		after.Status = "disabled"
		return before, after, nil
	}
	upd, err := w.d.Keys.Reactivate(ctx, k.ID, orgID)
	if errors.Is(err, keys.ErrNotFound) {
		return KeySummary{}, KeySummary{}, userError("That provider key no longer exists.")
	}
	if err != nil {
		return KeySummary{}, KeySummary{}, err
	}
	// Clear cooldowns and credits-exhausted marks, like "Reset state" on the dashboard.
	if w.d.KeyState != nil {
		if err := w.d.KeyState.Reset(ctx, k.ID); err != nil {
			return KeySummary{}, KeySummary{}, err
		}
	}
	return before, keySummary(upd), nil
}

func (w *PGWriter) priority(ctx context.Context, orgID string) ([]keys.ProviderPriority, []ProviderOrder, error) {
	view, err := w.d.Priority.View(ctx, orgID)
	if err != nil {
		return nil, nil, err
	}
	out := make([]ProviderOrder, 0, len(view))
	for _, p := range view {
		po := ProviderOrder{Provider: p.Provider, Keys: make([]string, 0, len(p.Keys))}
		for _, k := range p.Keys {
			po.Keys = append(po.Keys, k.Label)
		}
		out = append(out, po)
	}
	return view, out, nil
}

// moveFirst returns all with the picked entries first (in pick order) and the
// rest after them in their current order. pick entries must be in all.
func moveFirst(all, pick []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(all))
	for _, p := range pick {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, a := range all {
		if !seen[a] {
			out = append(out, a)
		}
	}
	return out
}

func (w *PGWriter) SetPriority(ctx context.Context, orgID string, providers []string, keyOrder map[string][]string) ([]ProviderOrder, []ProviderOrder, error) {
	view, before, err := w.priority(ctx, orgID)
	if err != nil {
		return nil, nil, err
	}
	current := make([]string, 0, len(view))
	byName := map[string]keys.ProviderPriority{}
	for _, p := range view {
		current = append(current, p.Provider)
		byName[strings.ToLower(p.Provider)] = p
	}
	var pick []string
	for _, p := range providers {
		pp, ok := byName[strings.ToLower(strings.TrimSpace(p))]
		if !ok {
			return nil, nil, userError("'" + p + "' is not a provider with keys in this org. Providers now: " + strings.Join(current, ", ") + ".")
		}
		pick = append(pick, pp.Provider)
	}
	order := moveFirst(current, pick)

	var ko map[string][]string
	names := make([]string, 0, len(keyOrder))
	for p := range keyOrder {
		names = append(names, p)
	}
	sort.Strings(names)
	for _, p := range names {
		pp, ok := byName[strings.ToLower(strings.TrimSpace(p))]
		if !ok {
			return nil, nil, userError("'" + p + "' is not a provider with keys in this org. Providers now: " + strings.Join(current, ", ") + ".")
		}
		ids := make([]string, 0, len(pp.Keys))
		var first []string
		for _, ref := range keyOrder[p] {
			id := ""
			for _, k := range pp.Keys {
				if k.ID == ref || strings.EqualFold(k.Label, strings.TrimSpace(ref)) {
					id = k.ID
				}
			}
			if id == "" {
				return nil, nil, userError("Provider " + pp.Provider + " has no key labelled '" + ref + "'.")
			}
			first = append(first, id)
		}
		for _, k := range pp.Keys {
			ids = append(ids, k.ID)
		}
		if ko == nil {
			ko = map[string][]string{}
		}
		ko[pp.Provider] = moveFirst(ids, first)
	}
	if err := w.d.Priority.Replace(ctx, orgID, order, ko); err != nil {
		if errors.Is(err, keys.ErrInvalidPriority) || errors.Is(err, keys.ErrInvalidKeyOrder) {
			return nil, nil, userError("The providers or keys changed while saving; read them again and retry.")
		}
		return nil, nil, err
	}
	_, after, err := w.priority(ctx, orgID)
	if err != nil {
		return nil, nil, err
	}
	return before, after, nil
}

func (w *PGWriter) SetAlias(ctx context.Context, orgID string, by Actor, alias, model string) (AliasInfo, string, error) {
	a, prev, err := w.d.Catalog.UpsertAlias(ctx, orgID, alias, model, w.userID(ctx, by))
	var ae *catalog.AliasError
	switch {
	case errors.As(err, &ae):
		return AliasInfo{}, "", userError("Alias not saved: " + ae.Message + ".")
	case errors.Is(err, catalog.ErrAliasShadows):
		return AliasInfo{}, "", userError("'" + alias + "' is already a model name in the catalog; an alias must not hide a real model.")
	case errors.Is(err, catalog.ErrAliasMultiStep):
		return AliasInfo{}, "", userError("'" + alias + "' routes through several steps; change it on the Aliases page of the router0 dashboard.")
	case errors.Is(err, catalog.ErrAliasInvalid):
		return AliasInfo{}, "", userError("An alias is 1-64 characters of a-z, 0-9, '.', '_', ':', '-'; the model is required and must not be the alias itself or another alias.")
	case err != nil:
		return AliasInfo{}, "", err
	}
	return AliasInfo{Alias: a.Alias, Model: a.CanonicalModel}, prev, nil
}
