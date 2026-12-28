//go:build integration && smoke

package integration

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestSmokeTavily runs two live searches (two credits) through the gateway.
func TestSmokeTavily(t *testing.T) {
	key := os.Getenv("TAVILY_API_KEY")
	if key == "" {
		t.Skip("TAVILY_API_KEY not set: live Tavily search not tested")
	}
	// The key must not stay in the database, whose AES key is public. Registered
	// before the gateway starts, so it runs after the gateway has closed and
	// flushed its request log, whose rows reference the key.
	pool := testPool(t)
	var tn *tenant
	t.Cleanup(func() {
		if tn == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, table := range []string{"request_attempts", "request_metadata", "provider_keys"} {
			if _, err := pool.Exec(ctx, `DELETE FROM `+table+` WHERE org_id = $1`, tn.orgID); err != nil {
				t.Errorf("the Tavily key may still be in the test database (org %s): delete %s: %v", tn.orgID, table, err)
			}
		}
	})
	e := newRealEnv(t)
	tn = e.newTenant("smoke-tavily")
	tn.addKey("tavily", key, "tavily-real")
	tok, _ := tn.token("smoke")

	for name, body := range map[string]J{
		"recency": {"query": "Bengaluru metro news", "search_recency_filter": "week", "max_results": 5},
		"country": {"query": "Bengaluru metro", "country": "IN", "include_raw_content": true, "max_results": 5},
	} {
		r := tn.search(tok, body, nil)
		assertStatus(t, r, 200)
		results := list(r.json()["results"])
		if len(results) == 0 {
			t.Fatalf("%s: no results", name)
		}
		dated, pages := 0, 0
		for _, x := range results {
			if u := str(dig(x, "url")); !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
				t.Errorf("%s: url %q", name, u)
			}
			if str(dig(x, "title")) == "" || str(dig(x, "snippet")) == "" {
				t.Errorf("%s: empty title or snippet: %v", name, x)
			}
			if d := dig(x, "date"); d != nil {
				if _, err := time.Parse(time.DateOnly, str(d)); err != nil {
					t.Errorf("%s: date %v", name, d)
				}
				dated++
			}
			if str(dig(x, "raw_content")) != "" {
				pages++
			}
		}
		if body["search_recency_filter"] != nil && dated == 0 {
			t.Errorf("%s: no result has a date", name)
		}
		if body["include_raw_content"] == true && pages == 0 {
			t.Errorf("%s: no result has page text", name)
		}
		row := tn.waitLog(r.header.Get("X-Router0-Request-Id"), 1)
		if str(row["kind"]) != "search" || !near(num(row["estimated_cost_usd"]), 0.008) {
			t.Errorf("%s: log row: %v", name, row)
		}
		t.Logf("%s: %d results, %d dated, %d with page text", name, len(results), dated, pages)
	}
}
