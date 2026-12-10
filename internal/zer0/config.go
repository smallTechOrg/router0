// Package zer0 implements router0's side of the Zer0 identity contract (v1):
// verifying the X-Zer0-Identity JWT on MCP calls (contract A) and "Sign in with
// Google" for the dashboard through Zer0's OIDC authorization-code + PKCE flow
// (contract B). Zer0 is the identity hub; router0 keeps its own users, orgs,
// roles and sessions and only trusts the verified claims.
package zer0

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// AgentName is router0's name at Zer0: the `aud` of X-Zer0-Identity tokens.
const AgentName = "router0"

// CallbackPath is the dashboard path Zer0 redirects to after sign-in.
const CallbackPath = "/auth/zer0/callback"

var (
	tenantRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,30}$`)
	uuidRe   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

// Config is the Zer0 configuration read from the environment.
type Config struct {
	// Issuer is Zer0's public base URL (ROUTER0_ZER0_ISSUER).
	Issuer string
	// ClientID / ClientSecret are router0's OIDC client credentials at Zer0.
	ClientID     string
	ClientSecret string
	// TenantOrgs maps a Zer0 tenant slug to a router0 org UUID (ROUTER0_ZER0_TENANT_ORGS).
	TenantOrgs map[string]string
	// RedirectURL is the exact redirect_uri registered at Zer0: ROUTER0_ZER0_REDIRECT_URL,
	// else PublicURL (ROUTER0_PUBLIC_URL) + /auth/zer0/callback.
	RedirectURL string
}

// WebEnabled reports whether "Sign in with Google" via Zer0 is configured.
func (c Config) WebEnabled() bool {
	return c.Issuer != "" && c.ClientID != "" && c.ClientSecret != "" && c.RedirectURL != ""
}

// OrgForTenant returns the router0 org a Zer0 tenant maps to.
func (c Config) OrgForTenant(tenant string) (string, bool) {
	o, ok := c.TenantOrgs[tenant]
	return o, ok && o != ""
}

// SingleTenant returns the tenant slug when exactly one is mapped (sent as the
// optional `tenant` authorization parameter).
func (c Config) SingleTenant() string {
	if len(c.TenantOrgs) != 1 {
		return ""
	}
	for t := range c.TenantOrgs {
		return t
	}
	return ""
}

// ParseTenantOrgs parses `smalltech=<org uuid>[,other=<org uuid>]` (`,`, `;` or
// whitespace separated).
func ParseTenantOrgs(s string) (map[string]string, error) {
	out := map[string]string{}
	fields := strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' || r == ' ' || r == '\n' || r == '\t' })
	for _, f := range fields {
		k, v, ok := strings.Cut(f, "=")
		k, v = strings.TrimSpace(k), strings.ToLower(strings.TrimSpace(v))
		if !ok || !tenantRe.MatchString(k) || !uuidRe.MatchString(v) {
			return nil, fmt.Errorf("ROUTER0_ZER0_TENANT_ORGS: bad entry %q (want tenant=<org uuid>)", f)
		}
		out[k] = v
	}
	return out, nil
}

// PublicURL is router0's public base URL, the dashboard (ROUTER0_PUBLIC_URL), used for
// every link router0 gives out and for the sign-in redirect URI. The old name
// ROUTER0_DASHBOARD_URL is read as a fallback for one release while deploys move over.
func PublicURL(getenv func(string) string) string {
	if v := strings.TrimSpace(getenv("ROUTER0_PUBLIC_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return strings.TrimRight(strings.TrimSpace(getenv("ROUTER0_DASHBOARD_URL")), "/")
}

// ConfigFromEnv reads the Zer0 settings. Zer0 is router0's only sign-in and every
// MCP tool call needs a verified X-Zer0-Identity, so all settings are required:
// ROUTER0_ZER0_ISSUER, ROUTER0_ZER0_CLIENT_ID, ROUTER0_ZER0_CLIENT_SECRET,
// ROUTER0_ZER0_TENANT_ORGS and ROUTER0_PUBLIC_URL (or ROUTER0_ZER0_REDIRECT_URL).
// On a missing or malformed setting it returns an error and an empty config.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	c := Config{
		Issuer:       strings.TrimRight(strings.TrimSpace(getenv("ROUTER0_ZER0_ISSUER")), "/"),
		ClientID:     strings.TrimSpace(getenv("ROUTER0_ZER0_CLIENT_ID")),
		ClientSecret: strings.TrimSpace(getenv("ROUTER0_ZER0_CLIENT_SECRET")),
		RedirectURL:  strings.TrimSpace(getenv("ROUTER0_ZER0_REDIRECT_URL")),
	}
	if c.RedirectURL == "" {
		if d := PublicURL(getenv); d != "" {
			c.RedirectURL = d + CallbackPath
		}
	}
	m, err := ParseTenantOrgs(getenv("ROUTER0_ZER0_TENANT_ORGS"))
	if err != nil {
		return Config{}, err
	}
	c.TenantOrgs = m
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// Validate reports the first missing or malformed setting.
func (c Config) Validate() error {
	var missing []string
	if c.Issuer == "" {
		missing = append(missing, "ROUTER0_ZER0_ISSUER")
	}
	if c.ClientID == "" {
		missing = append(missing, "ROUTER0_ZER0_CLIENT_ID")
	}
	if c.ClientSecret == "" {
		missing = append(missing, "ROUTER0_ZER0_CLIENT_SECRET")
	}
	if len(c.TenantOrgs) == 0 {
		missing = append(missing, "ROUTER0_ZER0_TENANT_ORGS")
	}
	if c.RedirectURL == "" {
		missing = append(missing, "ROUTER0_PUBLIC_URL (or ROUTER0_ZER0_REDIRECT_URL)")
	}
	if len(missing) > 0 {
		return fmt.Errorf("zer0: missing required settings: %s", strings.Join(missing, ", "))
	}
	if !strings.HasPrefix(c.Issuer, "https://") && !strings.HasPrefix(c.Issuer, "http://") {
		return errors.New("ROUTER0_ZER0_ISSUER must be an http(s) URL")
	}
	return nil
}
