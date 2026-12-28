package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zer0-router/zer0/internal/auth"
	"github.com/zer0-router/zer0/internal/catalog"
	"github.com/zer0-router/zer0/internal/keys"
	"github.com/zer0-router/zer0/internal/testutil/fakezer0"
	"github.com/zer0-router/zer0/internal/testutil/testdb"
	"github.com/zer0-router/zer0/internal/tokens"
	"github.com/zer0-router/zer0/internal/zer0"
)

// writeEnv is one org with a Zer0-linked user, two providers' keys and a
// server wired like production (real identity gate, PG store and writer).
type writeEnv struct {
	t       *testing.T
	pool    *pgxpool.Pool
	is      *fakezer0.Issuer
	srv     *Server
	org     string
	userID  string
	sub     string
	tokens  *tokens.Repository
	keys    *keys.Repository
	catalog *catalog.Repository
	keyIDs  map[string]string // "provider/label" -> id
	states  *fakeKeyState
}

type fakeKeyState struct{ reset, invalidated []string }

func (f *fakeKeyState) Reset(_ context.Context, id string) error {
	f.reset = append(f.reset, id)
	return nil
}
func (f *fakeKeyState) Invalidate(id string) { f.invalidated = append(f.invalidated, id) }

func newWriteEnv(t *testing.T) *writeEnv {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	testdb.Migrate(t, dsn)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	e := &writeEnv{t: t, pool: pool, org: uuid.NewString(), userID: uuid.NewString(), sub: "u_" + uuid.NewString()[:8],
		tokens: tokens.NewRepository(pool), keys: keys.NewRepository(pool), catalog: catalog.NewRepository(pool),
		keyIDs: map[string]string{}, states: &fakeKeyState{}}
	must(t, pool, `INSERT INTO orgs (id, name) VALUES ($1,$2)`, e.org, "mcpw-"+e.org)
	must(t, pool, `INSERT INTO users (id, email, zer0_tenant, zer0_sub) VALUES ($1,$2,'smalltech',$3)`,
		e.userID, e.sub+"@smalltech.in", e.sub)
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM orgs WHERE id=$1`, e.org)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id=$1`, e.userID)
	})
	for _, pk := range [][2]string{{"groq", "main"}, {"openrouter", "main"}, {"openrouter", "backup"}} {
		k, err := e.keys.Create(ctx, e.org, e.userID, pk[0], pk[1], "hint…", "", []byte("c"), []byte("n"))
		if err != nil {
			t.Fatal(err)
		}
		e.keyIDs[pk[0]+"/"+pk[1]] = k.ID
	}

	e.is = fakezer0.New(t)
	prov := zer0.NewProvider(e.is.URL, nil)
	gate := &zer0.Gate{Provider: prov, Config: zer0.Config{Issuer: e.is.URL, TenantOrgs: map[string]string{"smalltech": e.org}}, OrgID: e.org}
	e.srv = New(Config{Tokens: []string{"tok-a"}, OrgID: e.org, PublicURL: dash, Identity: gate},
		NewPGStore(pool, e.catalog, e.keys)).
		WithWriter(NewPGWriter(pool, WriteDeps{
			Tokens: e.tokens, TokenBudgets: tokens.NewBudgetGuard(pool, 0), Keys: e.keys,
			Priority: keys.NewPriorityStore(pool, nil), KeyState: e.states, Catalog: e.catalog,
		}))
	return e
}

// identity signs a Zer0 identity for this env's user with the given role.
func (e *writeEnv) identity(role string, mut ...func(jwt.MapClaims)) string {
	c := e.is.Claims(zer0.AgentName, time.Now())
	c["sub"] = e.sub
	c["roles"] = []string{role}
	c["slack_user_id"] = "U1"
	for _, m := range mut {
		m(c)
	}
	return e.is.Sign(e.t, c)
}

// call runs a tool and returns (isError, text, structuredContent).
func (e *writeEnv) call(identity, name string, args any) (bool, string, map[string]any) {
	e.t.Helper()
	a, _ := json.Marshal(args)
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": json.RawMessage(a)}})
	w := postIdentity(e.srv, identity, string(body))
	m := decodeBody(e.t, w)
	if m["error"] != nil {
		e.t.Fatalf("%s: JSON-RPC error %v", name, m["error"])
	}
	res := m["result"].(map[string]any)
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	sc, _ := res["structuredContent"].(map[string]any)
	return res["isError"] == true, text, sc
}

func (e *writeEnv) ok(identity, name string, args any) map[string]any {
	e.t.Helper()
	isErr, text, sc := e.call(identity, name, args)
	if isErr {
		e.t.Fatalf("%s refused: %s", name, text)
	}
	return sc
}

func (e *writeEnv) refused(identity, name string, args any, want string) {
	e.t.Helper()
	isErr, text, _ := e.call(identity, name, args)
	if !isErr || !strings.Contains(text, want) {
		e.t.Fatalf("%s: want refusal containing %q, got isError=%v %q", name, want, isErr, text)
	}
}

func (e *writeEnv) liveTokens() map[string]tokens.Token {
	list, err := e.tokens.List(context.Background(), e.org)
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]tokens.Token{}
	for _, t := range list {
		if t.RevokedAt == nil {
			out[t.Name] = t
		}
	}
	return out
}

func dmArgs(extra map[string]any) map[string]any {
	a := map[string]any{
		"asker_slack_id": "U1",
		"audience":       map[string]any{"members": []any{map[string]any{"slack_user_id": "U1", "email": "pat@smalltech.in"}}},
		"conversation":   map[string]any{"channel_id": "D1", "thread_ts": "1.0", "is_dm": true, "channel_private": true},
	}
	for k, v := range extra {
		a[k] = v
	}
	return a
}

func TestWriteToolsListed(t *testing.T) {
	s := New(Config{Tokens: []string{"tok-a"}, OrgID: org, Identity: allowAll{}}, &fakeStore{}).WithWriter(&PGWriter{})
	res := decodeBody(t, post(s, "tok-a", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))["result"].(map[string]any)
	writes := map[string]bool{"create_service_token": true, "revoke_service_token": true, "set_monthly_budget": true,
		"set_provider_priority": true, "set_provider_key_status": true, "set_model_alias": true}
	seen := 0
	for _, x := range res["tools"].([]any) {
		tl := x.(map[string]any)
		name := tl["name"].(string)
		ann := tl["annotations"].(map[string]any)
		props := tl["inputSchema"].(map[string]any)["properties"].(map[string]any)
		if !writes[name] {
			if ann["readOnlyHint"] != true {
				t.Errorf("read %s lost readOnlyHint", name)
			}
			continue
		}
		seen++
		if _, has := ann["readOnlyHint"]; has {
			t.Errorf("write %s must not set readOnlyHint", name)
		}
		if _, has := props["asker_slack_id"]; !has {
			t.Errorf("write %s must declare asker_slack_id", name)
		}
		_, aud := props["audience"]
		if aud != (name == "create_service_token") {
			t.Errorf("%s: audience declared=%v", name, aud)
		}
		if d := tl["description"].(string); !strings.Contains(d, "dashboard") || !strings.Contains(d, "Use for") {
			t.Errorf("%s: description", name)
		}
	}
	if seen != len(writes) {
		t.Fatalf("want %d write tools, saw %d", len(writes), seen)
	}
}

func TestWriteRefusals(t *testing.T) {
	e := newWriteEnv(t)
	calls := []struct {
		name string
		args map[string]any
	}{
		{"create_service_token", dmArgs(map[string]any{"name": "x-app"})},
		{"revoke_service_token", map[string]any{"token": "x-app", "asker_slack_id": "U1"}},
		{"set_monthly_budget", map[string]any{"target": "provider_key", "name": "main", "provider": "groq", "monthly_budget_usd": 5}},
		{"set_provider_priority", map[string]any{"providers": []string{"openrouter"}}},
		{"set_provider_key_status", map[string]any{"key": "main", "provider": "groq", "action": "disable"}},
		{"set_model_alias", map[string]any{"alias": "fast", "model": "llama-3.3-70b"}},
	}
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			e.refused(e.identity("viewer"), c.name, c.args, "needs the router0 role admin in Zer0 (you have viewer)")
			e.refused(e.identity("editor"), c.name, c.args, "(you have editor)")
			e.refused("", c.name, c.args, zer0.ReasonMissing)
			e.refused("garbage", c.name, c.args, zer0.ReasonInvalid)
			e.refused(e.identity("admin", func(c jwt.MapClaims) { c["tenant"] = "acme" }), c.name, c.args, "not set up for tenant acme")
		})
	}
	// Asker on the call differs from the identity's Slack user.
	e.refused(e.identity("admin"), "set_model_alias", map[string]any{"alias": "fast", "model": "m", "asker_slack_id": "U2"}, "does not match")

	// Nothing changed.
	ctx := context.Background()
	if n := len(e.liveTokens()); n != 0 {
		t.Fatalf("tokens created: %d", n)
	}
	if as, _ := e.catalog.ListAliases(ctx, e.org); len(as) != 0 {
		t.Fatalf("aliases: %v", as)
	}
	k, err := e.keys.GetByID(ctx, e.keyIDs["groq/main"], e.org)
	if err != nil || k.MonthlyBudgetUSD != nil {
		t.Fatalf("key changed: %v %+v", err, k)
	}
	order, _ := keys.NewPriorityStore(e.pool, nil).ProviderOrder(ctx, e.org)
	if strings.Join(order, ",") != "groq,openrouter" {
		t.Fatalf("order changed: %v", order)
	}
}

func TestCreateServiceToken(t *testing.T) {
	e := newWriteEnv(t)
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	admin := e.identity("admin")

	// Not a DM with only the asker: refused, nothing created.
	notPrivate := []map[string]any{
		dmArgs(map[string]any{"name": "app", "conversation": map[string]any{"channel_id": "C1", "is_dm": false, "channel_private": true}}),
		dmArgs(map[string]any{"name": "app", "audience": map[string]any{"members": []any{
			map[string]any{"slack_user_id": "U1"}, map[string]any{"slack_user_id": "U2"}}}}),
		dmArgs(map[string]any{"name": "app", "audience": map[string]any{"members": []any{map[string]any{"slack_user_id": "U2"}}}}),
		dmArgs(map[string]any{"name": "app", "audience": map[string]any{"members": []any{}}}),
		{"name": "app", "asker_slack_id": "U1"}, // no audience/conversation
		dmArgs(map[string]any{"name": "app", "conversation": map[string]any{"channel_id": "D1"}}),
	}
	for i, a := range notPrivate {
		e.refused(admin, "create_service_token", a, "Ask in a DM with Zer0; nothing was created")
		if n := len(e.liveTokens()); n != 0 {
			t.Fatalf("case %d created a token", i)
		}
	}
	// Bad input.
	e.refused(admin, "create_service_token", dmArgs(map[string]any{"name": "bad name!"}), "1-64 characters")
	e.refused(admin, "create_service_token", dmArgs(map[string]any{}), "1-64 characters")

	// Happy path: value shown once, works with the verifier, creator linked.
	sc := e.ok(admin, "create_service_token", dmArgs(map[string]any{"name": "billing-app"}))
	val, _ := sc["token_value"].(string)
	if !strings.HasPrefix(val, auth.ServiceTokenScheme) || sc["url"] != dash+pageTokens || !strings.Contains(sc["changed"].(string), "billing-app") {
		t.Fatalf("result: %v", sc)
	}
	rec, err := e.tokens.FindByHash(context.Background(), auth.HashToken(val))
	if err != nil || rec.OrgID != e.org || rec.Name != "billing-app" {
		t.Fatalf("token not usable: %v %+v", err, rec)
	}
	if tk := e.liveTokens()["billing-app"]; tk.CreatedBy == nil || *tk.CreatedBy != e.sub+"@smalltech.in" {
		t.Fatalf("created_by: %+v", tk)
	}
	// Duplicate name.
	e.refused(admin, "create_service_token", dmArgs(map[string]any{"name": "billing-app"}), "already exists")

	// Audit line without the secret.
	out := logs.String()
	if strings.Contains(out, val) || strings.Contains(out, val[len(auth.ServiceTokenScheme):]) {
		t.Fatal("token value logged")
	}
	if !strings.Contains(out, `"msg":"mcp: audit write"`) || !strings.Contains(out, `"tool":"create_service_token"`) ||
		!strings.Contains(out, `"sub":"`+e.sub+`"`) || !strings.Contains(out, rec.ID) {
		t.Fatalf("audit log missing:\n%s", out)
	}
}

func TestRevokeServiceToken(t *testing.T) {
	e := newWriteEnv(t)
	admin := e.identity("admin")
	ctx := context.Background()
	a, _, _ := e.tokens.Create(ctx, e.org, "", "app-a")
	b, _, _ := e.tokens.Create(ctx, e.org, "", "app-b")

	sc := e.ok(admin, "revoke_service_token", map[string]any{"token": "app-a", "asker_slack_id": "U1"})
	if sc["already_revoked"] != false || sc["url"] != dash+pageTokens {
		t.Fatalf("by name: %v", sc)
	}
	sc = e.ok(admin, "revoke_service_token", map[string]any{"token": b.ID})
	if sc["token"].(map[string]any)["name"] != "app-b" {
		t.Fatalf("by id: %v", sc)
	}
	if n := len(e.liveTokens()); n != 0 {
		t.Fatalf("still live: %d", n)
	}
	sc = e.ok(admin, "revoke_service_token", map[string]any{"token": a.ID})
	if sc["already_revoked"] != true {
		t.Fatalf("again: %v", sc)
	}
	e.refused(admin, "revoke_service_token", map[string]any{"token": "app-a"}, "No live service token") // names match live tokens only
	e.refused(admin, "revoke_service_token", map[string]any{"token": "nope"}, "No live service token")
	e.refused(admin, "revoke_service_token", map[string]any{"token": "  "}, "token is required")
	// Another org's token is invisible.
	other := uuid.NewString()
	must(t, e.pool, `INSERT INTO orgs (id, name) VALUES ($1,$2)`, other, "mcpw-"+other)
	t.Cleanup(func() { _, _ = e.pool.Exec(ctx, `DELETE FROM orgs WHERE id=$1`, other) })
	x, _, _ := e.tokens.Create(ctx, other, "", "theirs")
	e.refused(admin, "revoke_service_token", map[string]any{"token": x.ID}, "No live service token")
}

func TestSetMonthlyBudget(t *testing.T) {
	e := newWriteEnv(t)
	admin := e.identity("admin")
	ctx := context.Background()
	if _, _, err := e.tokens.Create(ctx, e.org, "", "app"); err != nil {
		t.Fatal(err)
	}

	sc := e.ok(admin, "set_monthly_budget", map[string]any{"target": "token", "name": "app", "monthly_budget_usd": 25.123456})
	if b := e.liveTokens()["app"].MonthlyBudgetUSD; b == nil || *b != 25.1235 {
		t.Fatalf("token budget: %v", b)
	}
	if sc["changed"] != "Service token 'app': no budget -> $25.1235/month." || sc["url"] != dash+pageTokens {
		t.Fatalf("result: %v", sc)
	}
	e.ok(admin, "set_monthly_budget", map[string]any{"target": "token", "name": "app", "remove_budget": true})
	if b := e.liveTokens()["app"].MonthlyBudgetUSD; b != nil {
		t.Fatalf("not removed: %v", *b)
	}

	sc = e.ok(admin, "set_monthly_budget", map[string]any{"target": "provider_key", "name": "main", "provider": "openrouter", "monthly_budget_usd": 50})
	k, _ := e.keys.GetByID(ctx, e.keyIDs["openrouter/main"], e.org)
	if k.MonthlyBudgetUSD == nil || *k.MonthlyBudgetUSD != 50 || sc["url"] != dash+pageProviders {
		t.Fatalf("key budget: %+v %v", k, sc)
	}
	if len(e.states.invalidated) != 1 || e.states.invalidated[0] != k.ID {
		t.Fatalf("key state not invalidated: %v", e.states.invalidated)
	}
	if strings.Contains(mustJSON(sc), k.ID) {
		t.Fatal("key id returned")
	}

	bad := []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"target": "provider_key", "name": "main", "monthly_budget_usd": 5}, "Several keys are labelled 'main'"},
		{map[string]any{"target": "provider_key", "name": "nope", "monthly_budget_usd": 5}, "No provider key labelled 'nope'"},
		{map[string]any{"target": "token", "name": "nope", "monthly_budget_usd": 5}, "No live service token"},
		{map[string]any{"target": "token", "name": "app", "monthly_budget_usd": -1}, "from 0 to"},
		{map[string]any{"target": "token", "name": "app", "monthly_budget_usd": 0.00001}, "at least 0.0001"},
		{map[string]any{"target": "token", "name": "app"}, "monthly_budget_usd is required"},
		{map[string]any{"target": "token", "name": "app", "monthly_budget_usd": 5, "remove_budget": true}, "not both"},
		{map[string]any{"target": "org", "name": "app", "monthly_budget_usd": 5}, "target must be"},
		{map[string]any{"target": "token", "name": "app", "monthly_budget_usd": "ten"}, "invalid arguments"},
	}
	for _, b := range bad {
		e.refused(admin, "set_monthly_budget", b.args, b.want)
	}
}

func TestSetProviderPriority(t *testing.T) {
	e := newWriteEnv(t)
	admin := e.identity("admin")
	sc := e.ok(admin, "set_provider_priority", map[string]any{"providers": []string{"OpenRouter"}, "key_order": map[string]any{"openrouter": []string{"backup"}}})
	if sc["changed"] != "Routing order is now: openrouter > groq." || sc["url"] != dash+pageRouting {
		t.Fatalf("result: %v", sc)
	}
	after := mustJSON(sc["after"])
	if after != `[{"keys":["backup","main"],"provider":"openrouter"},{"keys":["main"],"provider":"groq"}]` {
		t.Fatalf("after: %s", after)
	}
	if mustJSON(sc["before"]) != `[{"keys":["main"],"provider":"groq"},{"keys":["main","backup"],"provider":"openrouter"}]` {
		t.Fatalf("before: %s", mustJSON(sc["before"]))
	}
	e.refused(admin, "set_provider_priority", map[string]any{"providers": []string{"anthropic"}}, "'anthropic' is not a provider with keys")
	e.refused(admin, "set_provider_priority", map[string]any{"key_order": map[string]any{"groq": []string{"nope"}}}, "no key labelled 'nope'")
	e.refused(admin, "set_provider_priority", map[string]any{}, "send providers")
}

func TestSetProviderKeyStatus(t *testing.T) {
	e := newWriteEnv(t)
	admin := e.identity("admin")
	ctx := context.Background()
	id := e.keyIDs["groq/main"]
	if err := e.keys.MarkAuthError(ctx, id); err != nil {
		t.Fatal(err)
	}
	sc := e.ok(admin, "set_provider_key_status", map[string]any{"key": "main", "provider": "groq", "action": "enable"})
	if k, _ := e.keys.GetByID(ctx, id, e.org); k.Status != "active" {
		t.Fatalf("status: %s", k.Status)
	}
	if !strings.Contains(sc["changed"].(string), "error -> active") || len(e.states.reset) != 1 || sc["url"] != dash+pageProviders {
		t.Fatalf("enable: %v reset=%v", sc, e.states.reset)
	}
	sc = e.ok(admin, "set_provider_key_status", map[string]any{"key": "backup", "action": "disable"})
	if _, err := e.keys.GetByID(ctx, e.keyIDs["openrouter/backup"], e.org); err != keys.ErrNotFound {
		t.Fatalf("not disabled: %v", err)
	}
	if !strings.Contains(sc["changed"].(string), "active -> disabled") {
		t.Fatalf("disable: %v", sc)
	}
	e.refused(admin, "set_provider_key_status", map[string]any{"key": "backup", "action": "enable"}, "No provider key labelled 'backup'")
	e.refused(admin, "set_provider_key_status", map[string]any{"key": "main", "action": "pause"}, "action must be")
	e.refused(admin, "set_provider_key_status", map[string]any{"key": "main", "action": "disable"}, "Several keys")
}

func TestSetModelAlias(t *testing.T) {
	e := newWriteEnv(t)
	admin := e.identity("admin")
	ctx := context.Background()
	must(t, e.pool, `INSERT INTO org_model_catalog (org_id, canonical_model, provider, provider_model_id) VALUES ($1,'llama-3.3-70b','groq','llama-3.3-70b-versatile')`, e.org)

	sc := e.ok(admin, "set_model_alias", map[string]any{"alias": "Fast", "model": "llama-3.3-70b-versatile"})
	if sc["changed"] != "Added alias 'fast' -> llama-3.3-70b." || sc["url"] != dash+pageAliases {
		t.Fatalf("add: %v", sc)
	}
	sc = e.ok(admin, "set_model_alias", map[string]any{"alias": "fast", "model": "gpt-4o"})
	if sc["previous_model"] != "llama-3.3-70b" || !strings.Contains(sc["changed"].(string), "(was llama-3.3-70b)") {
		t.Fatalf("update: %v", sc)
	}
	if tgt, _ := e.catalog.AliasTarget(ctx, e.org, "fast"); tgt != "gpt-4o" {
		t.Fatalf("target: %s", tgt)
	}
	var createdBy *string
	_ = e.pool.QueryRow(ctx, `SELECT created_by::text FROM org_model_aliases WHERE org_id=$1 AND alias='fast'`, e.org).Scan(&createdBy)
	if createdBy == nil || *createdBy != e.userID {
		t.Fatalf("created_by: %v", createdBy)
	}
	e.refused(admin, "set_model_alias", map[string]any{"alias": "llama-3.3-70b", "model": "gpt-4o"}, "already a model name")
	e.refused(admin, "set_model_alias", map[string]any{"alias": "Web-Search", "model": "gpt-4o"}, "reserved for web search")
	e.refused(admin, "set_model_alias", map[string]any{"alias": "smart", "model": "fast"}, "must not be the alias itself or another alias")
	e.refused(admin, "set_model_alias", map[string]any{"alias": "bad alias!", "model": "gpt-4o"}, "1-64 characters")
	e.refused(admin, "set_model_alias", map[string]any{"alias": "x"}, "model is required")
	// The dashboard's create still refuses an existing alias.
	if _, err := e.catalog.CreateAlias(ctx, e.org, "fast", "m", ""); err != catalog.ErrAliasExists {
		t.Fatalf("CreateAlias: %v", err)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
