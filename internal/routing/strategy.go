package routing

import (
	"math/rand"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Step is one alias step as the strategies see it. Index is the step's
// position in the alias definition (0-based); it is what the request log and
// X-Router0-Alias-Step report, whatever order a strategy puts steps in.
type Step struct {
	Index    int
	Provider string // "" = any provider, in the org's provider order
	Model    string // canonical model id
	Weight   int
}

// AliasKey identifies an alias (per-alias strategy state is keyed by it).
type AliasKey struct{ OrgID, Name string }

// StrategyRequest carries per-request facts a strategy may use. Empty today;
// a health-aware strategy would add what it needs here.
type StrategyRequest struct {
	Needs []string // capabilities the request needs (vision, tools, json)
}

// Strategy orders an alias's steps for one request. The first step returned
// is tried first; later steps are fallbacks. Implementations must be safe for
// concurrent use and must return every step exactly once.
type Strategy interface {
	Name() string
	Order(alias AliasKey, steps []Step, req StrategyRequest) []Step
}

var (
	strategyMu sync.RWMutex
	strategies = map[string]Strategy{}
)

func init() {
	RegisterStrategy(Ordered{})
	RegisterStrategy(NewRoundRobin())
	RegisterStrategy(NewWeighted(nil))
}

// RegisterStrategy adds (or replaces) a strategy under its Name. Tests use it
// to install a weighted strategy with a seeded random source.
func RegisterStrategy(s Strategy) {
	strategyMu.Lock()
	defer strategyMu.Unlock()
	strategies[s.Name()] = s
}

// LookupStrategy returns the strategy registered under name.
func LookupStrategy(name string) (Strategy, bool) {
	strategyMu.RLock()
	defer strategyMu.RUnlock()
	s, ok := strategies[name]
	return s, ok
}

// StrategyNames lists the registered strategy names, sorted.
func StrategyNames() []string {
	strategyMu.RLock()
	defer strategyMu.RUnlock()
	out := make([]string, 0, len(strategies))
	for n := range strategies {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// ---- ordered ----

// Ordered tries the steps exactly as listed.
type Ordered struct{}

func (Ordered) Name() string { return "ordered" }
func (Ordered) Order(_ AliasKey, steps []Step, _ StrategyRequest) []Step {
	return append([]Step(nil), steps...)
}

// ---- round_robin ----

// RoundRobin rotates the starting step on every request: request n starts at
// step n mod len(steps), and the remaining steps follow in rotation order.
// The counter is per gateway instance and per (org, alias): with several
// instances each rotates on its own, so the spread is even per instance, not
// exactly across the fleet (router0 runs one instance today).
type RoundRobin struct{ counters sync.Map } // AliasKey -> *atomic.Uint64

func NewRoundRobin() *RoundRobin { return &RoundRobin{} }

func (*RoundRobin) Name() string { return "round_robin" }
func (rr *RoundRobin) Order(alias AliasKey, steps []Step, _ StrategyRequest) []Step {
	n := len(steps)
	if n == 0 {
		return nil
	}
	c, _ := rr.counters.LoadOrStore(alias, new(atomic.Uint64))
	start := int((c.(*atomic.Uint64).Add(1) - 1) % uint64(n))
	out := make([]Step, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, steps[(start+i)%n])
	}
	return out
}

// ---- weighted ----

// Weighted picks the first step at random with probability weight/total over
// the steps with a positive weight; the remaining steps follow by descending
// weight (ties in listed order), so weight-0 steps are only ever fallbacks.
// With no positive weight it behaves like ordered.
type Weighted struct {
	mu  sync.Mutex
	rnd *rand.Rand
}

// NewWeighted builds the strategy. rnd is the random source (nil = seeded
// from the clock); tests pass a seeded one for a reproducible split.
func NewWeighted(rnd *rand.Rand) *Weighted {
	if rnd == nil {
		rnd = rand.New(rand.NewSource(time.Now().UnixNano()))
	}
	return &Weighted{rnd: rnd}
}

func (*Weighted) Name() string { return "weighted" }
func (w *Weighted) Order(_ AliasKey, steps []Step, _ StrategyRequest) []Step {
	total := 0
	for _, s := range steps {
		if s.Weight > 0 {
			total += s.Weight
		}
	}
	rest := append([]Step(nil), steps...)
	sort.SliceStable(rest, func(i, j int) bool { return rest[i].Weight > rest[j].Weight })
	if total == 0 {
		return append([]Step(nil), steps...)
	}
	w.mu.Lock()
	x := w.rnd.Intn(total)
	w.mu.Unlock()
	first := -1
	for i, s := range steps {
		if s.Weight <= 0 {
			continue
		}
		if x < s.Weight {
			first = i
			break
		}
		x -= s.Weight
	}
	out := []Step{steps[first]}
	for _, s := range rest {
		if s.Index != steps[first].Index {
			out = append(out, s)
		}
	}
	return out
}
