package zer0_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/zer0-router/zer0/internal/testutil/fakezer0"
	"github.com/zer0-router/zer0/internal/zer0"
)

const org = "11111111-2222-3333-4444-555555555555"

func newProv(is *fakezer0.Issuer) *zer0.Provider {
	p := zer0.NewProvider(is.URL, nil)
	p.MinRefetch = 0
	return p
}

func TestVerifyIdentity(t *testing.T) {
	is := fakezer0.New(t)
	p := newProv(is)
	ctx := context.Background()
	now := time.Now()
	other, _ := rsa.GenerateKey(rand.Reader, 2048)

	cases := []struct {
		name   string
		mutate func(c map[string]any)
		token  func(c map[string]any) string
		ok     bool
	}{
		{name: "valid", ok: true},
		{name: "wrong aud", mutate: func(c map[string]any) { c["aud"] = "sales0" }},
		{name: "wrong iss", mutate: func(c map[string]any) { c["iss"] = "https://evil.example" }},
		{name: "expired", mutate: func(c map[string]any) {
			c["iat"] = now.Add(-10 * time.Minute).Unix()
			c["exp"] = now.Add(-2 * time.Minute).Unix()
		}},
		{name: "expired within skew", ok: true, mutate: func(c map[string]any) {
			c["iat"] = now.Add(-5 * time.Minute).Unix()
			c["exp"] = now.Add(-30 * time.Second).Unix()
		}},
		{name: "iat in future", mutate: func(c map[string]any) {
			c["iat"] = now.Add(5 * time.Minute).Unix()
			c["exp"] = now.Add(8 * time.Minute).Unix()
		}},
		{name: "no exp", mutate: func(c map[string]any) { delete(c, "exp") }},
		{name: "lifetime over 300s", mutate: func(c map[string]any) { c["exp"] = now.Add(301 * time.Second).Unix() }},
		{name: "wrong typ", mutate: func(c map[string]any) { c["typ"] = "id_token" }},
		{name: "no typ", mutate: func(c map[string]any) { delete(c, "typ") }},
		{name: "no tenant", mutate: func(c map[string]any) { delete(c, "tenant") }},
		{name: "bad signature", token: func(c map[string]any) string { return fakezer0.SignWith(t, other, "k1", c) }},
		{name: "unknown kid never published", token: func(c map[string]any) string { return fakezer0.SignWith(t, other, "nope", c) }},
		{name: "HS256 rejected", token: func(c map[string]any) string {
			return "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ4In0.c2ln"
		}},
		{name: "garbage", token: func(map[string]any) string { return "not-a-jwt" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := is.Claims(zer0.AgentName, now)
			if tc.mutate != nil {
				tc.mutate(c)
			}
			var tok string
			if tc.token != nil {
				tok = tc.token(c)
			} else {
				tok = is.Sign(t, c)
			}
			got, err := p.VerifyIdentity(ctx, tok)
			if tc.ok != (err == nil) {
				t.Fatalf("ok=%v err=%v", tc.ok, err)
			}
			if tc.ok && (got.Subject != "u_test" || got.Tenant != "smalltech" || got.Roles[0] != "viewer") {
				t.Fatalf("claims %+v", got)
			}
		})
	}
}

func TestUnknownKidRefetchesJWKSOnce(t *testing.T) {
	is := fakezer0.New(t)
	p := newProv(is)
	ctx := context.Background()
	now := time.Now()
	if _, err := p.VerifyIdentity(ctx, is.Sign(t, is.Claims(zer0.AgentName, now))); err != nil {
		t.Fatal(err)
	}
	if n := is.JWKSFetches.Load(); n != 1 {
		t.Fatalf("fetches after first verify = %d", n)
	}
	// Cached: no refetch for a known kid.
	if _, err := p.VerifyIdentity(ctx, is.Sign(t, is.Claims(zer0.AgentName, now))); err != nil {
		t.Fatal(err)
	}
	if n := is.JWKSFetches.Load(); n != 1 {
		t.Fatalf("cached verify refetched: %d", n)
	}
	// Key rotation: new kid -> exactly one refetch, then accepted.
	is.AddKey(t, "k2")
	if _, err := p.VerifyIdentity(ctx, is.Sign(t, is.Claims(zer0.AgentName, now))); err != nil {
		t.Fatalf("rotated key: %v", err)
	}
	if n := is.JWKSFetches.Load(); n != 2 {
		t.Fatalf("fetches after rotation = %d, want 2", n)
	}
	// Refetch is rate-limited by MinRefetch.
	p.MinRefetch = time.Hour
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	if _, err := p.VerifyIdentity(ctx, fakezer0.SignWith(t, other, "k3", is.Claims(zer0.AgentName, now))); err == nil {
		t.Fatal("unknown kid accepted")
	}
	if n := is.JWKSFetches.Load(); n != 2 {
		t.Fatalf("rate-limited refetch happened: %d", n)
	}
}

func TestGate(t *testing.T) {
	is := fakezer0.New(t)
	ctx := context.Background()
	now := time.Now()
	cfg := zer0.Config{Issuer: is.URL, TenantOrgs: map[string]string{"smalltech": org, "acme": "99999999-2222-3333-4444-555555555555"}}
	gate := &zer0.Gate{Provider: newProv(is), Config: cfg, OrgID: org}
	tok := func(mut func(c map[string]any)) string {
		c := is.Claims(zer0.AgentName, now)
		if mut != nil {
			mut(c)
		}
		return is.Sign(t, c)
	}

	if d := gate.Check(ctx, tok(nil), "get_usage", zer0.RoleViewer); !d.Allowed || d.Sub != "u_test" {
		t.Fatalf("viewer read: %+v", d)
	}
	// viewer vs editor
	if d := gate.Check(ctx, tok(nil), "x", zer0.RoleEditor); d.Allowed || d.Reason != zer0.ReasonNoAccess {
		t.Fatalf("viewer for editor tool: %+v", d)
	}
	if d := gate.Check(ctx, tok(func(c map[string]any) { c["roles"] = []string{"editor"} }), "x", zer0.RoleEditor); !d.Allowed {
		t.Fatalf("editor: %+v", d)
	}
	if d := gate.Check(ctx, tok(func(c map[string]any) { c["roles"] = []string{"admin"} }), "x", zer0.RoleViewer); !d.Allowed {
		t.Fatalf("admin read: %+v", d)
	}
	// missing role
	if d := gate.Check(ctx, tok(func(c map[string]any) { c["roles"] = []string{} }), "x", zer0.RoleViewer); d.Allowed || d.Reason != zer0.ReasonNoAccess {
		t.Fatalf("no roles: %+v", d)
	}
	if d := gate.Check(ctx, tok(func(c map[string]any) { c["roles"] = []string{"superuser"} }), "x", zer0.RoleViewer); d.Allowed {
		t.Fatalf("unknown role: %+v", d)
	}
	// wrong tenant: unmapped, and mapped to another org than ROUTER0_MCP_ORG
	if d := gate.Check(ctx, tok(func(c map[string]any) { c["tenant"] = "other" }), "x", zer0.RoleViewer); d.Allowed || !strings.Contains(d.Reason, "tenant other") {
		t.Fatalf("unmapped tenant: %+v", d)
	}
	if d := gate.Check(ctx, tok(func(c map[string]any) { c["tenant"] = "acme" }), "x", zer0.RoleViewer); d.Allowed {
		t.Fatalf("org mismatch: %+v", d)
	}
	// invalid token
	if d := gate.Check(ctx, tok(func(c map[string]any) { c["aud"] = "tools0" }), "x", zer0.RoleViewer); d.Allowed || d.Reason != zer0.ReasonInvalid {
		t.Fatalf("wrong aud: %+v", d)
	}
	// header missing -> always refused
	if d := gate.Check(ctx, "", "x", zer0.RoleViewer); d.Allowed || d.Reason != zer0.ReasonMissing {
		t.Fatalf("missing: %+v", d)
	}
	// nil gate (Zer0 not configured): everything refused
	var nilGate *zer0.Gate
	if d := nilGate.Check(ctx, "", "x", zer0.RoleViewer); d.Allowed || d.Reason != zer0.ReasonMissing {
		t.Fatalf("nil gate, no header: %+v", d)
	}
	if d := nilGate.Check(ctx, tok(nil), "x", zer0.RoleViewer); d.Allowed || d.Reason != zer0.ReasonNotConfigured {
		t.Fatalf("nil gate, header: %+v", d)
	}
}

func TestIDTokenAndExchange(t *testing.T) {
	is := fakezer0.New(t)
	p := newProv(is)
	ctx := context.Background()
	now := time.Now()
	c := is.Claims("router0", now)
	delete(c, "typ")
	c["nonce"] = "n-1"
	c["email_verified"] = true
	idt := is.Sign(t, c)
	if _, err := p.VerifyIDToken(ctx, idt, "router0", "n-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.VerifyIDToken(ctx, idt, "router0", "n-2"); !errors.Is(err, zer0.ErrNonceMismatch) {
		t.Fatalf("nonce mismatch: %v", err)
	}
	if _, err := p.VerifyIDToken(ctx, idt, "other-client", "n-1"); err == nil {
		t.Fatal("wrong client aud accepted")
	}

	f := zer0.NewFlow(now)
	u, err := p.AuthorizationURL(ctx, "router0", "https://dash/cb", f.State, f.Nonce, f.Challenge(), "smalltech")
	if err != nil {
		t.Fatal(err)
	}
	pu, _ := url.Parse(u)
	q := pu.Query()
	for k, want := range map[string]string{"response_type": "code", "client_id": "router0", "redirect_uri": "https://dash/cb",
		"scope": "openid email profile", "state": f.State, "nonce": f.Nonce, "code_challenge_method": "S256", "tenant": "smalltech"} {
		if q.Get(k) != want {
			t.Errorf("%s = %q, want %q", k, q.Get(k), want)
		}
	}
	sum := sha256.Sum256([]byte(f.Verifier))
	if q.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(sum[:]) || pu.Path != "/authorize" {
		t.Errorf("challenge/path wrong: %s", u)
	}

	var got fakezer0.TokenRequest
	is.SetTokenHandler(func(r fakezer0.TokenRequest) (int, any) {
		got = r
		return 200, map[string]any{"id_token": idt, "token_type": "Bearer"}
	})
	tok, err := p.Exchange(ctx, "router0", "s3cret", "code-1", "https://dash/cb", f.Verifier)
	if err != nil || tok != idt {
		t.Fatalf("exchange: %v", err)
	}
	if got.ClientID != "router0" || got.ClientSecret != "s3cret" || got.GrantType != "authorization_code" ||
		got.Code != "code-1" || got.RedirectURI != "https://dash/cb" || got.CodeVerifier != f.Verifier {
		t.Fatalf("token request %+v", got)
	}
	is.SetTokenHandler(func(fakezer0.TokenRequest) (int, any) { return 400, map[string]any{"error": "invalid_grant"} })
	var ee *zer0.ExchangeError
	if _, err := p.Exchange(ctx, "router0", "s3cret", "code-1", "https://dash/cb", f.Verifier); !errors.As(err, &ee) || ee.Code != "invalid_grant" {
		t.Fatalf("exchange failure: %v", err)
	}
}

func TestFlowSealing(t *testing.T) {
	now := time.Now()
	f := zer0.NewFlow(now)
	s, err := zer0.SealFlow("secret", f)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(s, f.Verifier) {
		t.Fatal("verifier visible in sealed flow")
	}
	back, err := zer0.OpenFlow("secret", s, now)
	if err != nil || back != f {
		t.Fatalf("open: %v %+v", err, back)
	}
	if _, err := zer0.OpenFlow("other-secret", s, now); !errors.Is(err, zer0.ErrBadFlow) {
		t.Fatal("wrong secret accepted")
	}
	if _, err := zer0.OpenFlow("secret", s, now.Add(zer0.FlowTTL+time.Minute)); !errors.Is(err, zer0.ErrBadFlow) {
		t.Fatal("expired flow accepted")
	}
	tampered := []byte(s)
	tampered[10] ^= 1
	if _, err := zer0.OpenFlow("secret", string(tampered), now); err == nil {
		t.Fatal("tampered flow accepted")
	}
	if g := zer0.NewFlow(now); g.State == f.State || g.Nonce == f.Nonce || g.Verifier == f.Verifier {
		t.Fatal("flows not random")
	}
}

func TestRoleMapping(t *testing.T) {
	for roles, want := range map[string]string{"viewer": "member", "editor": "admin", "admin": "owner", "viewer,editor": "admin", "editor,admin": "owner", "": "", "owner": ""} {
		var rs []string
		if roles != "" {
			rs = strings.Split(roles, ",")
		}
		if got := zer0.OrgRoleFor(rs); got != want {
			t.Errorf("%q -> %q, want %q", roles, got, want)
		}
	}
	if !zer0.HasAtLeast([]string{"admin"}, "editor") || zer0.HasAtLeast([]string{"viewer"}, "editor") || zer0.HasAtLeast(nil, "viewer") {
		t.Error("HasAtLeast")
	}
}

func TestConfigFromEnv(t *testing.T) {
	env := map[string]string{
		"ROUTER0_ZER0_ISSUER": "https://zer0.example/", "ROUTER0_ZER0_CLIENT_ID": "router0", "ROUTER0_ZER0_CLIENT_SECRET": "s",
		"ROUTER0_ZER0_TENANT_ORGS": "smalltech=" + strings.ToUpper(org), "ROUTER0_PUBLIC_URL": "https://router0.smalltech.in/",
	}
	get := func(k string) string { return env[k] }
	c, err := zer0.ConfigFromEnv(get)
	if err != nil {
		t.Fatal(err)
	}
	if c.Issuer != "https://zer0.example" || !c.WebEnabled() ||
		c.RedirectURL != "https://router0.smalltech.in/auth/zer0/callback" || c.TenantOrgs["smalltech"] != org || c.SingleTenant() != "smalltech" {
		t.Fatalf("%+v", c)
	}
	env["ROUTER0_ZER0_REDIRECT_URL"] = "https://x/cb"
	if c, _ = zer0.ConfigFromEnv(get); c.RedirectURL != "https://x/cb" {
		t.Fatalf("%+v", c)
	}
	// Every setting is required: a missing one is an error naming it, with an empty config.
	for _, k := range []string{"ROUTER0_ZER0_ISSUER", "ROUTER0_ZER0_CLIENT_ID", "ROUTER0_ZER0_CLIENT_SECRET", "ROUTER0_ZER0_TENANT_ORGS"} {
		v := env[k]
		delete(env, k)
		c, err := zer0.ConfigFromEnv(get)
		if err == nil || !strings.Contains(err.Error(), k) || c.Issuer != "" || c.WebEnabled() {
			t.Fatalf("without %s: %v %+v", k, err, c)
		}
		env[k] = v
	}
	delete(env, "ROUTER0_ZER0_REDIRECT_URL")
	delete(env, "ROUTER0_PUBLIC_URL")
	if _, err := zer0.ConfigFromEnv(get); err == nil || !strings.Contains(err.Error(), "ROUTER0_PUBLIC_URL") {
		t.Fatalf("without redirect: %v", err)
	}
	// The old name ROUTER0_DASHBOARD_URL still works for one release.
	env["ROUTER0_DASHBOARD_URL"] = "https://old.example/"
	if c, err := zer0.ConfigFromEnv(get); err != nil || c.RedirectURL != "https://old.example/auth/zer0/callback" {
		t.Fatalf("fallback: %v %+v", err, c)
	}
	delete(env, "ROUTER0_DASHBOARD_URL")
	env["ROUTER0_PUBLIC_URL"] = "https://router0.smalltech.in"
	env["ROUTER0_ZER0_ISSUER"] = "zer0.example"
	if _, err := zer0.ConfigFromEnv(get); err == nil {
		t.Fatal("issuer without scheme accepted")
	}
	env["ROUTER0_ZER0_ISSUER"] = "https://zer0.example"
	env["ROUTER0_ZER0_TENANT_ORGS"] = "smalltech=not-a-uuid"
	if c, err := zer0.ConfigFromEnv(get); err == nil || c.Issuer != "" {
		t.Fatalf("bad tenant map: %v %+v", err, c)
	}
	if _, err := zer0.ConfigFromEnv(func(string) string { return "" }); err == nil {
		t.Fatal("unset config accepted")
	}
}
