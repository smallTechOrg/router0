package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zer0-router/zer0/internal/mcp"
	"github.com/zer0-router/zer0/internal/testutil/fakezer0"
	"github.com/zer0-router/zer0/internal/testutil/testdb"
	"github.com/zer0-router/zer0/internal/zer0"
)

const testJWTSecret = "zer0-test-jwt-secret-0123456789abcdef"

// zer0Env is a gateway wired to a fake Zer0 issuer that behaves like the real
// authorization server: it remembers each authorization request (challenge, nonce,
// redirect_uri) and its token endpoint checks the code, redirect_uri, client
// credentials and the PKCE verifier before minting an ID token.
type zer0Env struct {
	t       *testing.T
	pool    *pgxpool.Pool
	is      *fakezer0.Issuer
	handler http.Handler
	orgID   string // org the tenant "smalltech" maps to
	otherID string // an unrelated org

	mu    sync.Mutex
	codes map[string]pendingCode
}

type pendingCode struct {
	challenge, nonce, redirectURI string
	claims                        jwt.MapClaims
}

func newZer0Env(t *testing.T) *zer0Env {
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
	e := &zer0Env{t: t, pool: pool, is: fakezer0.New(t), codes: map[string]pendingCode{}}
	// A stale tenant link left by an aborted earlier run would win over the seed org below.
	if _, err := pool.Exec(ctx, `UPDATE orgs SET zer0_tenant = NULL WHERE zer0_tenant = 'smalltech'`); err != nil {
		t.Fatal(err)
	}
	n := time.Now().UnixNano()
	for _, p := range []*string{&e.orgID, &e.otherID} {
		if err := pool.QueryRow(ctx, `INSERT INTO orgs (name) VALUES ($1) RETURNING id::text`, fmt.Sprintf("zer0-test-%d", n)).Scan(p); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		pool.Exec(ctx, `DELETE FROM users WHERE id IN (SELECT user_id FROM org_members WHERE org_id IN ($1,$2))`, e.orgID, e.otherID)
		pool.Exec(ctx, `DELETE FROM orgs WHERE id IN ($1,$2)`, e.orgID, e.otherID)
	})
	e.is.SetTokenHandler(func(r fakezer0.TokenRequest) (int, any) {
		e.mu.Lock()
		pc, ok := e.codes[r.Code]
		delete(e.codes, r.Code) // one-time
		e.mu.Unlock()
		if r.ClientID != "router0" || r.ClientSecret != "client-secret" {
			return 401, map[string]any{"error": "invalid_client"}
		}
		if !ok || r.GrantType != "authorization_code" || r.RedirectURI != pc.redirectURI {
			return 400, map[string]any{"error": "invalid_grant"}
		}
		sum := sha256.Sum256([]byte(r.CodeVerifier))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != pc.challenge {
			return 400, map[string]any{"error": "invalid_grant", "error_description": "PKCE"}
		}
		return 200, map[string]any{"id_token": e.is.Sign(e.t, pc.claims), "token_type": "Bearer"}
	})
	cfg := zer0.Config{
		Issuer: e.is.URL, ClientID: "router0", ClientSecret: "client-secret",
		TenantOrgs:  map[string]string{"smalltech": e.orgID},
		RedirectURL: "https://router0.example/auth/zer0/callback",
	}
	app := Build(Deps{Pool: pool, JWTSecret: testJWTSecret, Zer0: &cfg, MCP: &mcp.Config{Tokens: []string{"mcp-tok"}, OrgID: e.orgID}})
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	e.handler = app.Handler
	return e
}

func (e *zer0Env) do(method, path, bearer string, body any) (*httptest.ResponseRecorder, map[string]any) {
	var rd *strings.Reader
	if s, ok := body.(string); ok {
		rd = strings.NewReader(s)
	} else {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	}
	r := httptest.NewRequest(method, path, rd)
	r.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	e.handler.ServeHTTP(w, r)
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	return w, m
}

// start runs POST /auth/zer0/start and plays Zer0's authorize step: it records a
// code bound to the request's PKCE challenge, nonce and redirect_uri, and returns
// (code, state, flow). claimsFn sets the ID token claims (nonce is filled in unless set).
func (e *zer0Env) start(claimsFn func(c jwt.MapClaims)) (code, state, flow string) {
	e.t.Helper()
	w, m := e.do(http.MethodPost, "/auth/zer0/start", "", "{}")
	if w.Code != 200 {
		e.t.Fatalf("start: %d %s", w.Code, w.Body.String())
	}
	u, err := url.Parse(m["authorization_url"].(string))
	if err != nil || !strings.HasPrefix(m["authorization_url"].(string), e.is.URL+"/authorize?") {
		e.t.Fatalf("authorization_url %v", m["authorization_url"])
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("response_type") != "code" ||
		q.Get("client_id") != "router0" || q.Get("scope") != "openid email profile" || q.Get("tenant") != "smalltech" ||
		q.Get("redirect_uri") != "https://router0.example/auth/zer0/callback" || q.Get("state") == "" || q.Get("nonce") == "" {
		e.t.Fatalf("authorize params %v", q)
	}
	flow = m["flow"].(string)
	if strings.Contains(flow, q.Get("state")) || strings.Contains(flow, q.Get("nonce")) {
		e.t.Fatal("flow is not sealed")
	}
	now := time.Now()
	c := e.is.Claims("router0", now)
	delete(c, "typ")
	c["email_verified"] = true
	c["sub"] = fmt.Sprintf("u_%d", now.UnixNano())
	c["email"] = fmt.Sprintf("zer0-%d@smalltech.in", now.UnixNano())
	c["nonce"] = q.Get("nonce")
	c["exp"] = now.Add(10 * time.Minute).Unix()
	if claimsFn != nil {
		claimsFn(c)
	}
	code = fmt.Sprintf("code-%d", now.UnixNano())
	e.mu.Lock()
	e.codes[code] = pendingCode{challenge: q.Get("code_challenge"), nonce: q.Get("nonce"), redirectURI: q.Get("redirect_uri"), claims: c}
	e.mu.Unlock()
	return code, q.Get("state"), flow
}

func (e *zer0Env) signIn(claimsFn func(c jwt.MapClaims)) (*httptest.ResponseRecorder, map[string]any) {
	code, state, flow := e.start(claimsFn)
	return e.do(http.MethodPost, "/auth/zer0/exchange", "", map[string]string{"code": code, "state": state, "flow": flow})
}

func errCode(m map[string]any) string {
	if e, ok := m["error"].(map[string]any); ok {
		s, _ := e["code"].(string)
		return s
	}
	return ""
}

func TestZer0WebSignIn(t *testing.T) {
	e := newZer0Env(t)
	ctx := context.Background()

	// Login page config.
	if _, m := e.do(http.MethodGet, "/auth/config", "", ""); m["google_sign_in"] != true || len(m) != 1 {
		t.Fatalf("config %v", m)
	}

	// New viewer -> created as org member (read only).
	sub, email := "", ""
	w, m := e.signIn(func(c jwt.MapClaims) { sub, email = c["sub"].(string), c["email"].(string) })
	if w.Code != 200 {
		t.Fatalf("sign-in: %d %s", w.Code, w.Body.String())
	}
	org := m["org"].(map[string]any)
	if org["id"] != e.orgID || org["role"] != "member" || m["user"].(map[string]any)["email"] != email || m["refresh_token"] == "" {
		t.Fatalf("session %v", m)
	}
	access := m["access_token"].(string)
	if !strings.Contains(w.Header().Get("Set-Cookie"), "refresh_token=") {
		t.Fatal("refresh cookie not set")
	}
	// router0's own session works on the existing dashboard API.
	if w, me := e.do(http.MethodGet, "/auth/me", access, ""); w.Code != 200 || me["email"] != email || me["org"].(map[string]any)["role"] != "member" {
		t.Fatalf("/auth/me %d %v", w.Code, me)
	}
	if w, _ := e.do(http.MethodGet, "/api/tokens", access, ""); w.Code != 200 {
		t.Fatalf("member read: %d", w.Code)
	}
	if w, _ := e.do(http.MethodPost, "/api/tokens", access, `{"name":"x"}`); w.Code != 403 {
		t.Fatalf("member write must be 403, got %d", w.Code)
	}
	var userID string
	if err := e.pool.QueryRow(ctx, `SELECT id::text FROM users WHERE zer0_tenant='smalltech' AND zer0_sub=$1`, sub).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	// Zer0 is the only sign-in: users have no password column at all.
	var pwCols int
	if err := e.pool.QueryRow(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_name = 'users' AND column_name LIKE 'password%'`).Scan(&pwCols); err != nil || pwCols != 0 {
		t.Fatalf("users must have no password column: %d %v", pwCols, err)
	}

	// Same person, now editor -> found by sub (not duplicated), role admin; email change followed.
	newEmail := "renamed-" + email
	w, m = e.signIn(func(c jwt.MapClaims) { c["sub"], c["email"], c["roles"] = sub, newEmail, []string{"editor"} })
	if w.Code != 200 || m["org"].(map[string]any)["role"] != "admin" || m["user"].(map[string]any)["id"] != userID || m["user"].(map[string]any)["email"] != newEmail {
		t.Fatalf("editor: %d %v", w.Code, m)
	}
	if w, _ := e.do(http.MethodPost, "/api/aliases", m["access_token"].(string), `{"alias":"zz-`+sub+`","canonical_model":"nope"}`); w.Code == 403 {
		t.Fatal("editor (org admin) must be allowed to write")
	}
	// Back to viewer -> demoted to member.
	if _, m = e.signIn(func(c jwt.MapClaims) { c["sub"], c["email"] = sub, newEmail }); m["org"].(map[string]any)["role"] != "member" {
		t.Fatalf("demote: %v", m)
	}
	// The seed org (ROUTER0_ZER0_TENANT_ORGS) is now linked to the tenant.
	var linked string
	if err := e.pool.QueryRow(ctx, `SELECT id::text FROM orgs WHERE zer0_tenant = 'smalltech'`).Scan(&linked); err != nil || linked != e.orgID {
		t.Fatalf("tenant link: %q %v", linked, err)
	}
	// Zer0 admin -> org owner; the role follows Zer0 on every sign-in, so an owner who is now a viewer is demoted.
	if _, m = e.signIn(func(c jwt.MapClaims) { c["sub"], c["email"], c["roles"] = sub, newEmail, []string{"admin"} }); m["org"].(map[string]any)["role"] != "owner" {
		t.Fatalf("admin -> owner: %v", m)
	}
	if _, m = e.signIn(func(c jwt.MapClaims) { c["sub"], c["email"] = sub, newEmail }); m["org"].(map[string]any)["role"] != "member" {
		t.Fatalf("owner demoted to member: %v", m)
	}

	// Existing user (from before Zer0 sign-in) with the same email in the tenant's org -> linked, not duplicated.
	legacyEmail := fmt.Sprintf("legacy-%d@smalltech.in", time.Now().UnixNano())
	var legacyID string
	if err := e.pool.QueryRow(ctx, `INSERT INTO users (email) VALUES ($1) RETURNING id::text`, legacyEmail).Scan(&legacyID); err != nil {
		t.Fatal(err)
	}
	e.pool.Exec(ctx, `INSERT INTO org_members (org_id, user_id, role) VALUES ($1,$2,'member')`, e.orgID, legacyID)
	w, m = e.signIn(func(c jwt.MapClaims) { c["email"], c["roles"] = strings.ToUpper(legacyEmail), []string{"admin"} })
	if w.Code != 200 || m["user"].(map[string]any)["id"] != legacyID || m["org"].(map[string]any)["role"] != "owner" {
		t.Fatalf("link by email: %d %v", w.Code, m)
	}
	// ...and the email is now bound to that Zer0 sub: another sub with it is refused.
	if w, m = e.signIn(func(c jwt.MapClaims) { c["email"] = legacyEmail }); w.Code != 409 || errCode(m) != "identity_conflict" {
		t.Fatalf("identity conflict: %d %v", w.Code, m)
	}

	// A user who belongs to another router0 org (a personal org from before Zer0 sign-in) is moved to the
	// tenant's org with the Zer0 role; the old org and its service tokens are left as they are.
	otherEmail := fmt.Sprintf("other-%d@smalltech.in", time.Now().UnixNano())
	var otherUser string
	e.pool.QueryRow(ctx, `INSERT INTO users (email) VALUES ($1) RETURNING id::text`, otherEmail).Scan(&otherUser)
	e.pool.Exec(ctx, `INSERT INTO org_members (org_id, user_id, role) VALUES ($1,$2,'owner')`, e.otherID, otherUser)
	e.pool.Exec(ctx, `INSERT INTO service_tokens (org_id, name, token_prefix, token_hash) VALUES ($1,'old',$2,$2)`, e.otherID, fmt.Sprintf("h-%d", time.Now().UnixNano()))
	w, m = e.signIn(func(c jwt.MapClaims) { c["email"] = otherEmail; c["roles"] = []string{"viewer"} })
	if w.Code != 200 || m["org"].(map[string]any)["id"] != e.orgID || m["org"].(map[string]any)["role"] != "member" {
		t.Fatalf("moved to tenant org: %d %v", w.Code, m)
	}
	if w, me := e.do(http.MethodGet, "/auth/me", m["access_token"].(string), ""); w.Code != 200 || me["org"].(map[string]any)["id"] != e.orgID {
		t.Fatalf("/auth/me after move: %d %v", w.Code, me)
	}
	var inOther, otherTokens int
	e.pool.QueryRow(ctx, `SELECT count(*) FROM org_members WHERE org_id = $1`, e.otherID).Scan(&inOther)
	e.pool.QueryRow(ctx, `SELECT count(*) FROM service_tokens WHERE org_id = $1 AND revoked_at IS NULL`, e.otherID).Scan(&otherTokens)
	if inOther != 0 || otherTokens != 1 {
		t.Fatalf("old org: %d members (want 0), %d live tokens (want 1)", inOther, otherTokens)
	}

	// A tenant with no org yet gets one on its first sign-in, named after and linked to the tenant;
	// its next sign-in lands in the same org.
	tenant := fmt.Sprintf("t%d", time.Now().UnixNano())
	t.Cleanup(func() {
		e.pool.Exec(ctx, `DELETE FROM users WHERE zer0_tenant = $1`, tenant)
		e.pool.Exec(ctx, `DELETE FROM orgs WHERE zer0_tenant = $1`, tenant)
	})
	w, m = e.signIn(func(c jwt.MapClaims) { c["tenant"], c["roles"] = tenant, []string{"editor"} })
	newOrg, _ := m["org"].(map[string]any)
	if w.Code != 200 || newOrg["id"] == e.orgID || newOrg["name"] != tenant || newOrg["role"] != "admin" {
		t.Fatalf("new tenant: %d %v", w.Code, m)
	}
	if w, m = e.signIn(func(c jwt.MapClaims) { c["tenant"] = tenant }); w.Code != 200 || m["org"].(map[string]any)["id"] != newOrg["id"] {
		t.Fatalf("new tenant, second person: %d %v", w.Code, m)
	}

	// Disabled user.
	e.pool.Exec(ctx, `UPDATE users SET status='disabled' WHERE id=$1`, legacyID)
	if w, m = e.signIn(func(c jwt.MapClaims) { c["email"] = legacyEmail; c["sub"] = e.subOf(legacyID) }); w.Code != 403 || errCode(m) != "account_disabled" {
		t.Fatalf("disabled: %d %v", w.Code, m)
	}

	// Claims-based refusals.
	refusals := []struct {
		name   string
		mut    func(c jwt.MapClaims)
		status int
		code   string
	}{
		{"no role", func(c jwt.MapClaims) { c["roles"] = []string{} }, 403, "no_access"},
		{"unknown role only", func(c jwt.MapClaims) { c["roles"] = []string{"owner"} }, 403, "no_access"},
		{"email unverified", func(c jwt.MapClaims) { c["email_verified"] = false }, 403, "email_unverified"},
		{"email_verified missing", func(c jwt.MapClaims) { delete(c, "email_verified") }, 403, "email_unverified"},
		{"nonce mismatch", func(c jwt.MapClaims) { c["nonce"] = "someone-elses-nonce" }, 401, "nonce_mismatch"},
		{"wrong aud", func(c jwt.MapClaims) { c["aud"] = "sales0" }, 401, "invalid_id_token"},
		{"wrong iss", func(c jwt.MapClaims) { c["iss"] = "https://evil.example" }, 401, "invalid_id_token"},
		{"expired", func(c jwt.MapClaims) {
			c["iat"] = time.Now().Add(-30 * time.Minute).Unix()
			c["exp"] = time.Now().Add(-20 * time.Minute).Unix()
		}, 401, "invalid_id_token"},
	}
	for _, rc := range refusals {
		if w, m := e.signIn(rc.mut); w.Code != rc.status || errCode(m) != rc.code {
			t.Errorf("%s: %d %v", rc.name, w.Code, m)
		}
	}

	// State mismatch.
	code, _, flow := e.start(nil)
	if w, m := e.do(http.MethodPost, "/auth/zer0/exchange", "", map[string]string{"code": code, "state": "forged", "flow": flow}); w.Code != 400 || errCode(m) != "state_mismatch" {
		t.Errorf("state mismatch: %d %v", w.Code, m)
	}
	// Flow from another sign-in (its PKCE verifier does not match this code's challenge): Zer0 refuses.
	code1, _, _ := e.start(nil)
	_, state2, flow2 := e.start(nil)
	if w, m := e.do(http.MethodPost, "/auth/zer0/exchange", "", map[string]string{"code": code1, "state": state2, "flow": flow2}); w.Code != 502 || errCode(m) != "code_exchange_failed" {
		t.Errorf("PKCE mismatch: %d %v", w.Code, m)
	}
	// Code reuse / code exchange failure.
	code, state, flow := e.start(nil)
	body := map[string]string{"code": code, "state": state, "flow": flow}
	if w, _ := e.do(http.MethodPost, "/auth/zer0/exchange", "", body); w.Code != 200 {
		t.Fatalf("first exchange: %d", w.Code)
	}
	if w, m := e.do(http.MethodPost, "/auth/zer0/exchange", "", body); w.Code != 502 || errCode(m) != "code_exchange_failed" {
		t.Errorf("code reuse: %d %v", w.Code, m)
	}
	// Tampered or missing flow.
	code, state, flow = e.start(nil)
	if w, m := e.do(http.MethodPost, "/auth/zer0/exchange", "", map[string]string{"code": code, "state": state, "flow": flow[:len(flow)-2] + "AA"}); w.Code != 400 || errCode(m) != "invalid_flow" {
		t.Errorf("tampered flow: %d %v", w.Code, m)
	}
	if w, _ := e.do(http.MethodPost, "/auth/zer0/exchange", "", map[string]string{"code": code, "state": state}); w.Code != 400 {
		t.Errorf("missing flow: %d", w.Code)
	}
	// Token endpoint down.
	e.is.SetTokenHandler(func(fakezer0.TokenRequest) (int, any) { return 500, map[string]any{"error": "server_error"} })
	if w, m := e.signIn(nil); w.Code != 502 || errCode(m) != "code_exchange_failed" {
		t.Errorf("token endpoint 500: %d %v", w.Code, m)
	}

	// There is no email/password login, registration or invite endpoint.
	for _, p := range []struct{ path, bearer, body string }{
		{"/auth/login", "", `{"email":"a@b.c","password":"x"}`},
		{"/auth/register", "", `{"invite_token":"x","email":"a@b.c","password":"0123456789abc"}`},
		{"/admin/invites", "", `{"email":"a@b.c"}`},
	} {
		if w, _ := e.do(http.MethodPost, p.path, p.bearer, p.body); w.Code != 404 {
			t.Errorf("POST %s: %d, want 404", p.path, w.Code)
		}
	}
}

func (e *zer0Env) subOf(userID string) string {
	var s string
	_ = e.pool.QueryRow(context.Background(), `SELECT zer0_sub FROM users WHERE id=$1`, userID).Scan(&s)
	return s
}

func TestZer0NotConfigured(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	testdb.Migrate(t, dsn)
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	app := Build(Deps{Pool: pool, JWTSecret: testJWTSecret, Zer0: &zer0.Config{}})
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	e := &zer0Env{t: t, handler: app.Handler}
	// Without Zer0 settings (cmd/router refuses to start; Build alone must fail closed):
	// no sign-in at all.
	if _, m := e.do(http.MethodGet, "/auth/config", "", ""); m["google_sign_in"] != false {
		t.Fatalf("config %v", m)
	}
	if w, _ := e.do(http.MethodPost, "/auth/zer0/start", "", "{}"); w.Code != 404 {
		t.Fatalf("start: %d", w.Code)
	}
	if w, _ := e.do(http.MethodPost, "/auth/login", "", `{"email":"nobody@x.y","password":"x"}`); w.Code != 404 {
		t.Fatalf("password login must not exist: %d", w.Code)
	}
}

// TestZer0MCPRoute drives /mcp through the production route table with the
// identity gate built from the Zer0 config.
func TestZer0MCPRoute(t *testing.T) {
	e := newZer0Env(t)
	call := func(identity string) map[string]any {
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_providers","arguments":{}}}`))
		r.Header.Set("Authorization", "Bearer mcp-tok")
		if identity != "" {
			r.Header.Set("X-Zer0-Identity", identity)
		}
		w := httptest.NewRecorder()
		e.handler.ServeHTTP(w, r)
		var m map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &m)
		return m["result"].(map[string]any)
	}
	if r := call(e.is.Sign(t, e.is.Claims("router0", time.Now()))); r["isError"] == true {
		t.Fatalf("valid identity refused: %v", r)
	}
	c := e.is.Claims("router0", time.Now())
	c["roles"] = []string{}
	if r := call(e.is.Sign(t, c)); r["isError"] != true {
		t.Fatalf("no role allowed: %v", r)
	}
	if r := call(""); r["isError"] != true || r["content"].([]any)[0].(map[string]any)["text"] != zer0.ReasonMissing {
		t.Fatalf("call without identity must be refused: %v", r)
	}
}
