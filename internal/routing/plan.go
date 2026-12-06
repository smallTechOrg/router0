// Package routing turns a requested model into an ordered candidate plan and
// executes it with failover. It holds no Redis or per-user pool state: key
// cooldowns live in keystate (Postgres), the plan is rebuilt for every request.
package routing

import (
	"sort"
	"strings"

	"github.com/zer0-router/zer0/internal/catalog"
	"github.com/zer0-router/zer0/internal/keys"
	"github.com/zer0-router/zer0/internal/providers"
)

// Candidate is one (provider, provider model, key) the executor may try.
// Alias plans also carry the alias step the candidate came from (Step, the
// step's index in the alias definition) and that step's canonical model.
type Candidate struct {
	Provider, ProviderModelID, KeyID, KeyLabel string
	Step                                       int    // alias step index (0 for plain-model plans)
	Canonical                                  string // canonical model ("" for plain-model plans)
}

// ParseProviderOverride parses the X-Router0-Providers header value: comma list,
// trimmed, lowercased, aliases mapped (gemini -> google), de-duplicated keeping
// the first occurrence. Unknown is the first provider id that is not a
// registered adapter (the caller answers 400 invalid_provider_override).
// An empty/whitespace header yields (nil, "").
func ParseProviderOverride(header string) (override []string, unknown string) {
	seen := map[string]bool{}
	for _, part := range strings.Split(header, ",") {
		p := providers.CanonicalName(part)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		if _, err := providers.Get(p); err != nil {
			if unknown == "" {
				unknown = p
			}
			continue
		}
		override = append(override, p)
	}
	return override, unknown
}

// BuildPlan builds the ordered candidate list.
//
//   - override non-empty: the order is exactly the override list (restricting and
//     reordering); providers not offering the model or without keys are skipped.
//     Override ids that are not offered by any entry are ignored.
//   - otherwise: providerOrder first, then remaining providers with entries
//     alphabetically.
//
// Within a provider, keys keep their given (position) order. Keys with a status
// other than active are skipped. Moving transient-cooldown keys to the end is
// done by the executor, which owns the key-state lookup.
func BuildPlan(entries []catalog.Entry, providerOrder, override []string, keysByProvider map[string][]*keys.ProviderKey) []Candidate {
	entryBy := map[string]catalog.Entry{}
	for _, e := range entries {
		p := providers.CanonicalName(e.Provider)
		if _, ok := entryBy[p]; !ok {
			entryBy[p] = e
		}
	}
	var order []string
	if len(override) > 0 {
		order = normalize(override)
	} else {
		order = normalize(providerOrder)
		have := map[string]bool{}
		for _, p := range order {
			have[p] = true
		}
		var rest []string
		for p := range entryBy {
			if !have[p] {
				rest = append(rest, p)
			}
		}
		sort.Strings(rest)
		order = append(order, rest...)
	}
	var plan []Candidate
	for _, p := range order {
		e, ok := entryBy[p]
		if !ok {
			continue
		}
		for _, k := range keysByProvider[p] {
			if k == nil || (k.Status != "" && k.Status != "active") {
				continue
			}
			plan = append(plan, Candidate{Provider: p, ProviderModelID: e.ProviderModelID, KeyID: k.ID, KeyLabel: k.Label})
		}
	}
	return plan
}

func normalize(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, p := range in {
		p = providers.CanonicalName(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// StepEntries is one alias step (in strategy order) with the catalog entries
// its model resolved to (already filtered for the request's capabilities).
type StepEntries struct {
	Step    Step
	Entries []catalog.Entry
}

// BuildAliasPlan expands ordered alias steps into one candidate list:
//
//   - a step with a provider: that provider's entry for the step's model, with
//     its active keys in position order;
//   - a step without a provider: the model's entries in org provider order,
//     exactly like BuildPlan.
//
// The X-Router0-Providers override filters and reorders providers within each
// step (step order is kept). A (provider, provider model id, key) already in
// the plan from an earlier step is dropped.
func BuildAliasPlan(steps []StepEntries, providerOrder, override []string, keysByProvider map[string][]*keys.ProviderKey) []Candidate {
	seen := map[[3]string]bool{}
	var plan []Candidate
	for _, se := range steps {
		entries := se.Entries
		if se.Step.Provider != "" {
			want := providers.CanonicalName(se.Step.Provider)
			entries = nil
			for _, e := range se.Entries {
				if providers.CanonicalName(e.Provider) == want {
					entries = append(entries, e)
				}
			}
		}
		for _, c := range BuildPlan(entries, providerOrder, override, keysByProvider) {
			k := [3]string{c.Provider, c.ProviderModelID, c.KeyID}
			if seen[k] {
				continue
			}
			seen[k] = true
			c.Step, c.Canonical = se.Step.Index, se.Step.Model
			plan = append(plan, c)
		}
	}
	return plan
}

// WithoutLacking drops entries whose catalog row says "no" for any needed
// capability; "unknown" is kept.
func WithoutLacking(entries []catalog.Entry, needs []string) []catalog.Entry {
	if len(needs) == 0 {
		return entries
	}
	out := make([]catalog.Entry, 0, len(entries))
	for _, e := range entries {
		ok := true
		for _, c := range needs {
			if v := e.Caps.Get(c); v != nil && !*v {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, e)
		}
	}
	return out
}

// HardMaxAttempts is the upper bound on attempted candidates per request,
// whatever the alias length or ROUTER0_MAX_ATTEMPTS.
const HardMaxAttempts = 24

// AliasMaxAttempts is the attempt limit for an alias plan with the given
// number of steps: the base limit (ROUTER0_MAX_ATTEMPTS, 8) plus 4 per extra
// step, so later steps are still reached when earlier ones have several
// failing keys, capped at HardMaxAttempts.
func AliasMaxAttempts(base, steps int) int {
	n := base
	if steps > 1 {
		n += 4 * (steps - 1)
	}
	if n > HardMaxAttempts {
		n = HardMaxAttempts
	}
	if n < base && base <= HardMaxAttempts {
		n = base
	}
	return n
}
