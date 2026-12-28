package catalog

import (
	"context"
	"reflect"
	"sync"
	"testing"
)

// orgRecorder is a Discoverer that records the providers refreshed for one org
// (the scheduler walks every org in the shared test database).
type orgRecorder struct {
	org   string
	mu    sync.Mutex
	provs []string
}

func (d *orgRecorder) RefreshProvider(_ context.Context, orgID, provider string) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if orgID == d.org {
		d.provs = append(d.provs, provider)
	}
	return 0, nil
}

// The periodic and startup passes skip search-only providers.
func TestSchedulerSkipsSearchOnly(t *testing.T) {
	e := newEnv(t, "groq", "tavily")
	for _, neverOnly := range []bool{false, true} {
		rec := &orgRecorder{org: e.org}
		NewScheduler(e.repo, rec, 0).runPass(context.Background(), neverOnly)
		if !reflect.DeepEqual(rec.provs, []string{"groq"}) {
			t.Fatalf("neverOnly=%v refreshed %v, want groq only", neverOnly, rec.provs)
		}
	}
}

// An unknown model re-lists the org's model providers, never a search-only one.
func TestOnDemandSkipsSearchOnly(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "groq", "tavily")
	e.provs["groq"].set("llama-3.3-70b-versatile")
	if r, err := e.res.Resolve(ctx, e.org, "llama-3.3-70b"); err != nil || len(r) != 1 {
		t.Fatalf("resolve: %+v %v", r, err)
	}
	if g, s := e.provs["groq"].calls.Load(), e.provs["tavily"].calls.Load(); g != 1 || s != 0 {
		t.Fatalf("listing calls: groq=%d tavily=%d, want 1 and 0", g, s)
	}

	only := newEnv(t, "tavily")
	if r, err := only.res.Resolve(ctx, only.org, "no-such-model"); err != nil || len(r) != 0 {
		t.Fatalf("resolve with a search key only: %+v %v", r, err)
	}
	if n := only.provs["tavily"].calls.Load(); n != 0 {
		t.Fatalf("tavily listed %d times", n)
	}
}

// An explicit refresh (key add, POST /api/catalog/refresh) still checks the
// key and records an empty listing.
func TestExplicitRefreshSearchOnly(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "tavily")
	if n, err := e.disc.RefreshProvider(ctx, e.org, "tavily"); err != nil || n != 0 {
		t.Fatalf("refresh: %d %v", n, err)
	}
	refs, err := e.repo.Refreshes(ctx, e.org)
	if err != nil || len(refs) != 1 || refs[0].Provider != "tavily" || refs[0].ModelCount != 0 {
		t.Fatalf("refreshes: %+v %v", refs, err)
	}
	if n := e.provs["tavily"].calls.Load(); n != 1 {
		t.Fatalf("listing calls: %d", n)
	}
}

// The alias editor is not offered search-only providers.
func TestModelsByProviderLeavesOutSearchOnly(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "groq", "tavily")
	e.provs["groq"].set("llama-3.3-70b-versatile")
	if _, err := e.disc.RefreshProvider(ctx, e.org, "groq"); err != nil {
		t.Fatal(err)
	}
	byProv, provs, err := e.repo.ModelsByProvider(ctx, e.org)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := byProv["tavily"]; ok || !reflect.DeepEqual(provs, []string{"groq"}) || len(byProv["groq"]) != 1 {
		t.Fatalf("providers %v, models %+v", provs, byProv)
	}
}
