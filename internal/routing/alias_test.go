package routing

import (
	"math/rand"
	"reflect"
	"sync"
	"testing"

	"github.com/zer0-router/zer0/internal/catalog"
	"github.com/zer0-router/zer0/internal/keys"
)

func steps(ws ...int) []Step {
	out := make([]Step, len(ws))
	for i, w := range ws {
		out[i] = Step{Index: i, Model: string(rune('a' + i)), Weight: w}
	}
	return out
}

func indices(ss []Step) []int {
	out := make([]int, len(ss))
	for i, s := range ss {
		out[i] = s.Index
	}
	return out
}

func TestStrategyRegistry(t *testing.T) {
	if got := StrategyNames(); !reflect.DeepEqual(got, []string{"ordered", "round_robin", "weighted"}) {
		t.Fatalf("names %v", got)
	}
	for _, n := range []string{"ordered", "round_robin", "weighted"} {
		if s, ok := LookupStrategy(n); !ok || s.Name() != n {
			t.Fatalf("lookup %s", n)
		}
	}
	if _, ok := LookupStrategy("healthiest"); ok {
		t.Fatal("unregistered strategy found")
	}
}

func TestOrderedKeepsListedOrder(t *testing.T) {
	in := steps(1, 1, 1)
	got := Ordered{}.Order(AliasKey{"o", "a"}, in, StrategyRequest{})
	if !reflect.DeepEqual(indices(got), []int{0, 1, 2}) {
		t.Fatalf("got %v", indices(got))
	}
	got[0].Model = "changed"
	if in[0].Model == "changed" {
		t.Fatal("Order must not alias the input slice")
	}
}

func TestRoundRobinRotatesPerAlias(t *testing.T) {
	rr := NewRoundRobin()
	in := steps(1, 1, 1)
	want := [][]int{{0, 1, 2}, {1, 2, 0}, {2, 0, 1}, {0, 1, 2}}
	for i, w := range want {
		if got := indices(rr.Order(AliasKey{"o", "a"}, in, StrategyRequest{})); !reflect.DeepEqual(got, w) {
			t.Fatalf("request %d: got %v want %v", i, got, w)
		}
	}
	// Another alias (or org) has its own counter.
	if got := indices(rr.Order(AliasKey{"o", "b"}, in, StrategyRequest{})); !reflect.DeepEqual(got, []int{0, 1, 2}) {
		t.Fatalf("alias b: %v", got)
	}
	if got := indices(rr.Order(AliasKey{"o2", "a"}, in, StrategyRequest{})); !reflect.DeepEqual(got, []int{0, 1, 2}) {
		t.Fatalf("org o2: %v", got)
	}
	if got := rr.Order(AliasKey{"o", "c"}, nil, StrategyRequest{}); got != nil {
		t.Fatalf("empty: %v", got)
	}
}

func TestRoundRobinConcurrentEvenSpread(t *testing.T) {
	rr := NewRoundRobin()
	in := steps(1, 1, 1, 1)
	var mu sync.Mutex
	first := map[int]int{}
	var wg sync.WaitGroup
	for i := 0; i < 400; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got := rr.Order(AliasKey{"o", "a"}, in, StrategyRequest{})
			mu.Lock()
			first[got[0].Index]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	for i := 0; i < 4; i++ {
		if first[i] != 100 {
			t.Fatalf("first-step counts %v, want 100 each", first)
		}
	}
}

func TestWeightedSplitAndFallbackOrder(t *testing.T) {
	w := NewWeighted(rand.New(rand.NewSource(7)))
	in := []Step{{Index: 0, Model: "a", Weight: 80}, {Index: 1, Model: "b", Weight: 20}, {Index: 2, Model: "c", Weight: 0}}
	first := map[int]int{}
	for i := 0; i < 10000; i++ {
		got := w.Order(AliasKey{"o", "a"}, in, StrategyRequest{})
		if len(got) != 3 {
			t.Fatalf("len %d", len(got))
		}
		first[got[0].Index]++
		// The rest follow by descending weight; weight 0 is last.
		switch got[0].Index {
		case 0:
			if !reflect.DeepEqual(indices(got), []int{0, 1, 2}) {
				t.Fatalf("got %v", indices(got))
			}
		case 1:
			if !reflect.DeepEqual(indices(got), []int{1, 0, 2}) {
				t.Fatalf("got %v", indices(got))
			}
		default:
			t.Fatalf("weight-0 step picked first: %v", indices(got))
		}
	}
	if first[0] < 7700 || first[0] > 8300 {
		t.Fatalf("split %v, want about 80/20", first)
	}
	// The same seed gives the same sequence.
	a, b := NewWeighted(rand.New(rand.NewSource(42))), NewWeighted(rand.New(rand.NewSource(42)))
	for i := 0; i < 50; i++ {
		if x, y := a.Order(AliasKey{}, in, StrategyRequest{})[0].Index, b.Order(AliasKey{}, in, StrategyRequest{})[0].Index; x != y {
			t.Fatal("seeded sources diverged")
		}
	}
}

func TestWeightedTiesKeepListedOrderAndZeroTotalIsOrdered(t *testing.T) {
	w := NewWeighted(rand.New(rand.NewSource(1)))
	in := []Step{{Index: 0, Weight: 5}, {Index: 1, Weight: 1}, {Index: 2, Weight: 1}, {Index: 3, Weight: 5}}
	for i := 0; i < 200; i++ {
		got := indices(w.Order(AliasKey{}, in, StrategyRequest{}))
		var rest []int
		for _, x := range got[1:] {
			rest = append(rest, x)
		}
		var want []int
		for _, x := range []int{0, 3, 1, 2} {
			if x != got[0] {
				want = append(want, x)
			}
		}
		if !reflect.DeepEqual(rest, want) {
			t.Fatalf("first %d rest %v want %v", got[0], rest, want)
		}
	}
	zero := []Step{{Index: 0}, {Index: 1}}
	if got := indices(w.Order(AliasKey{}, zero, StrategyRequest{})); !reflect.DeepEqual(got, []int{0, 1}) {
		t.Fatalf("zero total %v", got)
	}
}

func akey(id, label string) *keys.ProviderKey {
	return &keys.ProviderKey{ID: id, Label: label, Status: "active"}
}

func TestBuildAliasPlanExpandsStepsInOrder(t *testing.T) {
	keysBy := map[string][]*keys.ProviderKey{
		"meshapi":   {akey("m1", "mesh-a"), akey("m2", "mesh-b")},
		"anthropic": {akey("a1", "anth-a")},
		"groq":      {akey("g1", "groq-a")},
	}
	haiku := []catalog.Entry{
		{Canonical: "claude-haiku-4-5", Provider: "anthropic", ProviderModelID: "claude-haiku-4-5"},
		{Canonical: "claude-haiku-4-5", Provider: "meshapi", ProviderModelID: "anthropic/claude-haiku-4.5"},
	}
	llama := []catalog.Entry{
		{Canonical: "llama-3.3-70b", Provider: "groq", ProviderModelID: "llama-3.3-70b-versatile"},
		{Canonical: "llama-3.3-70b", Provider: "meshapi", ProviderModelID: "meta-llama/llama-3.3-70b-instruct"},
	}
	se := []StepEntries{
		{Step: Step{Index: 2, Provider: "meshapi", Model: "llama-3.3-70b"}, Entries: llama},    // provider set: only Mesh
		{Step: Step{Index: 0, Model: "claude-haiku-4-5"}, Entries: haiku},                      // any provider: org order
		{Step: Step{Index: 1, Provider: "meshapi", Model: "claude-haiku-4-5"}, Entries: haiku}, // duplicate of step 0's Mesh candidates
	}
	plan := BuildAliasPlan(se, []string{"meshapi", "anthropic", "groq"}, nil, keysBy)
	type c struct {
		prov, model, key string
		step             int
	}
	var got []c
	for _, p := range plan {
		got = append(got, c{p.Provider, p.ProviderModelID, p.KeyID, p.Step})
		if p.Canonical == "" {
			t.Fatalf("candidate without canonical: %+v", p)
		}
	}
	want := []c{
		{"meshapi", "meta-llama/llama-3.3-70b-instruct", "m1", 2},
		{"meshapi", "meta-llama/llama-3.3-70b-instruct", "m2", 2},
		{"meshapi", "anthropic/claude-haiku-4.5", "m1", 0},
		{"meshapi", "anthropic/claude-haiku-4.5", "m2", 0},
		{"anthropic", "claude-haiku-4-5", "a1", 0},
		// step 1 (meshapi haiku) is fully deduplicated against step 0
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("plan\n got %v\nwant %v", got, want)
	}
}

func TestBuildAliasPlanOverrideFiltersWithinSteps(t *testing.T) {
	keysBy := map[string][]*keys.ProviderKey{
		"meshapi": {akey("m1", "mesh-a")}, "anthropic": {akey("a1", "anth-a")}, "groq": {akey("g1", "groq-a")},
	}
	haiku := []catalog.Entry{
		{Canonical: "h", Provider: "anthropic", ProviderModelID: "h-anth"},
		{Canonical: "h", Provider: "meshapi", ProviderModelID: "h-mesh"},
	}
	se := []StepEntries{
		{Step: Step{Index: 0, Provider: "groq", Model: "l"}, Entries: []catalog.Entry{{Canonical: "l", Provider: "groq", ProviderModelID: "l-groq"}}},
		{Step: Step{Index: 1, Model: "h"}, Entries: haiku},
	}
	// Override anthropic,meshapi: the groq step drops out; step 1 follows the override order.
	plan := BuildAliasPlan(se, []string{"meshapi", "anthropic", "groq"}, []string{"anthropic", "meshapi"}, keysBy)
	var got []string
	for _, p := range plan {
		got = append(got, p.Provider)
	}
	if !reflect.DeepEqual(got, []string{"anthropic", "meshapi"}) {
		t.Fatalf("got %v", got)
	}
	if plan := BuildAliasPlan(se, nil, []string{"google"}, keysBy); len(plan) != 0 {
		t.Fatalf("override without matching provider: %v", plan)
	}
}

func TestWithoutLackingSkipsOnlyNo(t *testing.T) {
	yes, no := true, false
	es := []catalog.Entry{
		{Provider: "a", Caps: catalog.Caps{Vision: &yes}},
		{Provider: "b", Caps: catalog.Caps{Vision: &no}},
		{Provider: "c"}, // unknown is allowed
		{Provider: "d", Caps: catalog.Caps{Vision: &yes, Tools: &no}},
	}
	var got []string
	for _, e := range WithoutLacking(es, []string{"vision"}) {
		got = append(got, e.Provider)
	}
	if !reflect.DeepEqual(got, []string{"a", "c", "d"}) {
		t.Fatalf("vision: %v", got)
	}
	got = nil
	for _, e := range WithoutLacking(es, []string{"vision", "tools"}) {
		got = append(got, e.Provider)
	}
	if !reflect.DeepEqual(got, []string{"a", "c"}) {
		t.Fatalf("vision+tools: %v", got)
	}
	if len(WithoutLacking(es, nil)) != 4 {
		t.Fatal("no needs must keep everything")
	}
}

func TestAliasMaxAttempts(t *testing.T) {
	cases := []struct{ base, steps, want int }{
		{8, 1, 8}, {8, 2, 12}, {8, 3, 16}, {8, 10, HardMaxAttempts}, {3, 2, 7},
	}
	for _, c := range cases {
		if got := AliasMaxAttempts(c.base, c.steps); got != c.want {
			t.Errorf("AliasMaxAttempts(%d,%d)=%d want %d", c.base, c.steps, got, c.want)
		}
	}
	ex := NewExecutor(Config{MaxAttempts: 8})
	if ex.WithMaxAttempts(100).MaxAttempts() != HardMaxAttempts || ex.MaxAttempts() != 8 {
		t.Fatal("WithMaxAttempts must cap and copy")
	}
}
