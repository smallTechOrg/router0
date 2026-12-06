package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/zer0-router/zer0/internal/keys"
	"github.com/zer0-router/zer0/internal/tokens"
)

// Writer performs the org-admin changes behind the write tools. Every method
// is scoped to orgID. Errors of type userError are shown to the model as is.
type Writer interface {
	// CreateToken issues a service token and returns its value (shown once).
	CreateToken(ctx context.Context, orgID string, by Actor, name string) (TokenSummary, string, error)
	// RevokeToken revokes a token by id or live name; already = it was revoked before.
	RevokeToken(ctx context.Context, orgID string, by Actor, ref string) (t TokenSummary, already bool, err error)
	// SetTokenBudget sets (nil clears) a live token's monthly USD budget.
	SetTokenBudget(ctx context.Context, orgID, ref string, budget *float64) (before, after TokenSummary, err error)
	// SetKeyBudget sets (nil clears) a provider key's monthly USD budget.
	SetKeyBudget(ctx context.Context, orgID, ref, provider string, budget *float64) (before, after KeySummary, err error)
	// SetKeyEnabled re-activates (enable) or deletes from routing (disable) a provider key.
	SetKeyEnabled(ctx context.Context, orgID, ref, provider string, enable bool) (before, after KeySummary, err error)
	// SetPriority moves providers (and, per provider, keys) to the front in the given order.
	SetPriority(ctx context.Context, orgID string, providers []string, keyOrder map[string][]string) (before, after []ProviderOrder, err error)
	// SetAlias adds or repoints a model alias; previous is the old target ("" if new).
	SetAlias(ctx context.Context, orgID string, by Actor, alias, model string) (a AliasInfo, previous string, err error)
}

// Actor is the verified Zer0 identity making a change.
type Actor struct {
	Sub, Tenant, Email string
}

type TokenSummary struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Prefix           string   `json:"prefix"`
	MonthlyBudgetUSD *float64 `json:"monthly_budget_usd"`
	Revoked          bool     `json:"revoked"`
}

type KeySummary struct {
	ID               string   `json:"-"` // internal; key ids are not returned
	Provider         string   `json:"provider"`
	Label            string   `json:"label"`
	Status           string   `json:"status"`
	MonthlyBudgetUSD *float64 `json:"monthly_budget_usd"`
}

// ProviderOrder is one provider in the routing order with its key labels in order.
type ProviderOrder struct {
	Provider string   `json:"provider"`
	Keys     []string `json:"keys"`
}

type AliasInfo struct {
	Alias string `json:"alias"`
	Model string `json:"model"`
}

// caller is the verified identity of a write call, set by the server.
type caller struct {
	Sub, Tenant, Email, SlackUserID, Asker string
}

type callerKey struct{}

func withCaller(ctx context.Context, c caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

func callerFrom(ctx context.Context) caller {
	c, _ := ctx.Value(callerKey{}).(caller)
	return c
}

func (c caller) actor() Actor { return Actor{Sub: c.Sub, Tenant: c.Tenant, Email: c.Email} }

// audit logs one successful write: who, which tool, which ids. Never secrets.
func audit(ctx context.Context, tool, orgID string, attrs ...any) {
	c := callerFrom(ctx)
	base := []any{"tool", tool, "org_id", orgID, "sub", c.Sub, "tenant", c.Tenant, "asker_slack_id", c.Asker}
	slog.Info("mcp: audit write", append(base, attrs...)...)
}

// writeFailed logs the real error and returns a model-safe one.
func writeFailed(name string, err error) error {
	var ue userError
	if errors.As(err, &ue) {
		return ue
	}
	slog.Error("mcp: write failed", "tool", name, "error", err)
	return userError("router0 could not make this change right now; check the dashboard to see whether it applied, then try again")
}

const tokenNameRule = "A service token name is 1-64 characters of letters, digits, '.', '_' or '-' (for example billing-app)."

const writeNote = " This CHANGES router0 for the whole org; only Zer0 admins may use it. The result says what changed and includes `url`, a link to the matching router0 dashboard page; share it."

// Zer0 fills these in; the model never sees them.
var askerProp = map[string]any{"type": "string", "description": "Slack user id of the person asking (filled in by Zer0)."}

var audienceProp = map[string]any{
	"type":        "object",
	"description": "Who will see the reply (filled in by Zer0): {members: [{slack_user_id, email}]}.",
}

var conversationProp = map[string]any{
	"type":        "object",
	"description": "Where the conversation happens (filled in by Zer0): {channel_id, thread_ts, is_dm, channel_private}.",
}

func writeProps(props map[string]any) map[string]any {
	props["asker_slack_id"] = askerProp
	return props
}

func objReq(props map[string]any, required ...string) map[string]any {
	o := obj(props)
	if len(required) > 0 {
		o["required"] = required
	}
	return o
}

// privateToAsker reports whether the reply goes only to the asker in a DM with
// Zer0: conversation.is_dm and an audience of exactly the asker. Anything
// missing or unclear is not private.
func privateToAsker(raw json.RawMessage, identitySlackID string) bool {
	var a struct {
		Asker    string `json:"asker_slack_id"`
		Audience *struct {
			Members []struct {
				SlackUserID string `json:"slack_user_id"`
			} `json:"members"`
		} `json:"audience"`
		Conversation *struct {
			IsDM *bool `json:"is_dm"`
		} `json:"conversation"`
	}
	if json.Unmarshal(raw, &a) != nil || a.Asker == "" || a.Audience == nil || a.Conversation == nil {
		return false
	}
	if a.Conversation.IsDM == nil || !*a.Conversation.IsDM {
		return false
	}
	if identitySlackID != "" && identitySlackID != a.Asker {
		return false
	}
	return len(a.Audience.Members) == 1 && a.Audience.Members[0].SlackUserID == a.Asker
}

// budgetArg resolves monthly_budget_usd / remove_budget into a budget (nil = none).
func budgetArg(v *float64, remove bool) (*float64, error) {
	switch {
	case remove && v != nil:
		return nil, userError("send either monthly_budget_usd or remove_budget, not both")
	case remove:
		return nil, nil
	case v == nil:
		return nil, userError("monthly_budget_usd is required (a number in USD), or remove_budget=true to remove the budget")
	}
	b, err := keys.NormalizeBudget(*v)
	if errors.Is(err, keys.ErrBudgetTooSmall) {
		return nil, userError("monthly_budget_usd must be 0 or at least 0.0001")
	}
	if err != nil {
		return nil, userError("monthly_budget_usd must be a number from 0 to 99999999.9999")
	}
	return &b, nil
}

func usd(b *float64) string {
	if b == nil {
		return "no budget"
	}
	return fmt.Sprintf("$%g/month", *b)
}

func trimmed(s string, max int, field string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", userError(field + " is required")
	}
	if len(s) > max {
		return "", userError(fmt.Sprintf("%s is at most %d characters", field, max))
	}
	return s, nil
}

func buildWriteTools(wr Writer, ln links) []tool {
	return []tool{
		{
			Name: "create_service_token", Write: true,
			Description: "Create a router0 service token (r0-sk-...) for an app or team, so it can call the gateway. " +
				"The token value is shown ONCE, and only in a direct message between the asker and Zer0; anywhere else router0 refuses and creates nothing, " +
				"so tell the person to ask in a DM with Zer0. Give the value to the asker only and tell them to store it now; it cannot be shown again. " +
				"Use for 'create/make/issue a token or API key for app X'." + writeNote + " (Service tokens page.)",
			InputSchema: objReq(writeProps(map[string]any{
				"name":         map[string]any{"type": "string", "description": "Token name, usually the app or team: 1-64 of letters, digits, '.', '_', '-', e.g. 'billing-app'. Must be unique among live tokens."},
				"audience":     audienceProp,
				"conversation": conversationProp,
			}), "name"),
			Run: func(ctx context.Context, org string, raw json.RawMessage) (any, error) {
				var a struct {
					Name string `json:"name"`
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				a.Name = strings.TrimSpace(a.Name)
				if !tokens.ValidName(a.Name) {
					return nil, userError(tokenNameRule)
				}
				c := callerFrom(ctx)
				if !privateToAsker(raw, c.SlackUserID) {
					slog.Info("mcp: write refused", "tool", "create_service_token", "sub", c.Sub, "tenant", c.Tenant, "reason", "not_dm")
					return nil, userError("A new token is shown only once, so router0 creates it only in a direct message between you and Zer0. Ask in a DM with Zer0; nothing was created.")
				}
				t, full, err := wr.CreateToken(ctx, org, c.actor(), a.Name)
				if err != nil {
					return nil, writeFailed("create_service_token", err)
				}
				audit(ctx, "create_service_token", org, "token_id", t.ID, "token_name", t.Name)
				return ln.add(map[string]any{
					"changed": "Created service token '" + t.Name + "'.",
					"token":   t, "token_value": full,
					"note": "This is the only time the token value is shown. Store it in a secret manager now; " +
						"apps send it as 'Authorization: Bearer <token>'. Revoke it with revoke_service_token if it leaks.",
				}, "url", pageTokens), nil
			},
		},
		{
			Name: "revoke_service_token", Write: true, Destructive: true,
			Description: "Revoke a router0 service token by name (live tokens) or id. Apps using it get 401 right away; this cannot be undone " +
				"(create a new token instead). Use for 'revoke/disable/kill the token for app X', 'token X leaked'." + writeNote + " (Service tokens page.)",
			InputSchema: objReq(writeProps(map[string]any{
				"token": map[string]any{"type": "string", "description": "The token's name (as in get_usage group_by=token) or its id."},
			}), "token"),
			Run: func(ctx context.Context, org string, raw json.RawMessage) (any, error) {
				var a struct {
					Token string `json:"token"`
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				ref, err := trimmed(a.Token, 200, "token")
				if err != nil {
					return nil, err
				}
				t, already, err := wr.RevokeToken(ctx, org, callerFrom(ctx).actor(), ref)
				if err != nil {
					return nil, writeFailed("revoke_service_token", err)
				}
				audit(ctx, "revoke_service_token", org, "token_id", t.ID, "token_name", t.Name, "already_revoked", already)
				msg := "Revoked service token '" + t.Name + "'. Requests with it now fail with 401."
				if already {
					msg = "Service token '" + t.Name + "' was already revoked; nothing changed."
				}
				return ln.add(map[string]any{"changed": msg, "token": t, "already_revoked": already}, "url", pageTokens), nil
			},
		},
		{
			Name: "set_monthly_budget", Write: true,
			Description: "Set, change or remove the monthly spend budget (USD, estimated, per UTC month) of a service token or a provider key. " +
				"When a token reaches its budget its requests are refused until next month; when a key reaches its budget router0 stops routing to it and fails over. " +
				"A budget of 0 blocks all spend. Use for 'cap app X at $50 a month', 'raise the budget of key Y', 'remove the budget'. " +
				"Current budgets and spend: get_credits (keys) and get_usage group_by=token (tokens)." + writeNote + " (Service tokens or Provider Keys page.)",
			InputSchema: objReq(writeProps(map[string]any{
				"target":             map[string]any{"type": "string", "enum": []string{"token", "provider_key"}, "description": "What the budget is for: a service token or a provider key."},
				"name":               map[string]any{"type": "string", "description": "Service token name (or id), or provider key label (as in get_credits)."},
				"provider":           map[string]any{"type": "string", "description": "Provider of the key, e.g. 'openrouter'; needed only when two providers have a key with this label."},
				"monthly_budget_usd": map[string]any{"type": "number", "minimum": 0, "maximum": keys.MaxBudgetUSD, "description": "New monthly budget in USD, e.g. 50."},
				"remove_budget":      map[string]any{"type": "boolean", "description": "true removes the budget (no cap). Do not combine with monthly_budget_usd."},
			}), "target", "name"),
			Run: func(ctx context.Context, org string, raw json.RawMessage) (any, error) {
				var a struct {
					Target   string   `json:"target"`
					Name     string   `json:"name"`
					Provider string   `json:"provider"`
					Budget   *float64 `json:"monthly_budget_usd"`
					Remove   bool     `json:"remove_budget"`
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				ref, err := trimmed(a.Name, 200, "name")
				if err != nil {
					return nil, err
				}
				budget, err := budgetArg(a.Budget, a.Remove)
				if err != nil {
					return nil, err
				}
				switch a.Target {
				case "token":
					before, after, err := wr.SetTokenBudget(ctx, org, ref, budget)
					if err != nil {
						return nil, writeFailed("set_monthly_budget", err)
					}
					audit(ctx, "set_monthly_budget", org, "target", "token", "token_id", after.ID, "token_name", after.Name, "budget", usd(budget))
					return ln.add(map[string]any{
						"changed": "Service token '" + after.Name + "': " + usd(before.MonthlyBudgetUSD) + " -> " + usd(after.MonthlyBudgetUSD) + ".",
						"before":  before, "after": after,
					}, "url", pageTokens), nil
				case "provider_key":
					before, after, err := wr.SetKeyBudget(ctx, org, ref, strings.TrimSpace(a.Provider), budget)
					if err != nil {
						return nil, writeFailed("set_monthly_budget", err)
					}
					audit(ctx, "set_monthly_budget", org, "target", "provider_key", "key_id", after.ID, "provider", after.Provider, "budget", usd(budget))
					return ln.add(map[string]any{
						"changed": after.Provider + " key '" + after.Label + "': " + usd(before.MonthlyBudgetUSD) + " -> " + usd(after.MonthlyBudgetUSD) + ".",
						"before":  before, "after": after,
					}, "url", pageProviders), nil
				}
				return nil, userError("target must be one of: token, provider_key")
			},
		},
		{
			Name: "set_provider_priority", Write: true,
			Description: "Change the order in which router0 tries providers (and the keys within a provider) when routing a request. " +
				"`providers` lists providers to move to the front, in that order; the others keep their order after them. " +
				"`key_order` does the same for one or more providers' keys, by key label. Use for 'try groq first', 'make openrouter the fallback', " +
				"'use key backup before main'. list_providers shows the providers." + writeNote + " (Routing page.)",
			InputSchema: obj(writeProps(map[string]any{
				"providers": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "maxItems": 50,
					"description": "Providers to put first, in order, e.g. ['groq', 'openrouter']."},
				"key_order": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"description": "Per provider, key labels to put first, in order, e.g. {'openrouter': ['backup', 'main']}."},
			})),
			Run: func(ctx context.Context, org string, raw json.RawMessage) (any, error) {
				var a struct {
					Providers []string            `json:"providers"`
					KeyOrder  map[string][]string `json:"key_order"`
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				if len(a.Providers) == 0 && len(a.KeyOrder) == 0 {
					return nil, userError("send providers (new provider order) and/or key_order (new key order per provider)")
				}
				if len(a.Providers) > 50 || len(a.KeyOrder) > 50 {
					return nil, userError("at most 50 providers")
				}
				before, after, err := wr.SetPriority(ctx, org, a.Providers, a.KeyOrder)
				if err != nil {
					return nil, writeFailed("set_provider_priority", err)
				}
				order := make([]string, 0, len(after))
				for _, p := range after {
					order = append(order, p.Provider)
				}
				audit(ctx, "set_provider_priority", org, "providers", order)
				return ln.add(map[string]any{
					"changed": "Routing order is now: " + strings.Join(order, " > ") + ".",
					"before":  before, "after": after,
				}, "url", pageRouting), nil
			},
		},
		{
			Name: "set_provider_key_status", Write: true, Destructive: true,
			Description: "Enable or disable a provider key, by label. enable: put a key that router0 took out of routing (status error, e.g. after an auth failure) back to active " +
				"and clear its cooldowns and 'credits exhausted' mark, like Test/Reset state on the dashboard. A key over its monthly budget stays blocked; raise the budget instead. " +
				"disable: remove the key from routing for good, same as Delete on the dashboard; to use it again someone must add the key back on the dashboard. " +
				"Use for 'turn key X back on', 'stop using key X', 'disable the leaked openrouter key'. get_credits lists keys with their status." + writeNote + " (Provider Keys page.)",
			InputSchema: objReq(writeProps(map[string]any{
				"key":      map[string]any{"type": "string", "description": "The key's label, as in get_credits."},
				"provider": map[string]any{"type": "string", "description": "Provider of the key; needed only when two providers have a key with this label."},
				"action":   map[string]any{"type": "string", "enum": []string{"enable", "disable"}},
			}), "key", "action"),
			Run: func(ctx context.Context, org string, raw json.RawMessage) (any, error) {
				var a struct {
					Key      string `json:"key"`
					Provider string `json:"provider"`
					Action   string `json:"action"`
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				ref, err := trimmed(a.Key, 200, "key")
				if err != nil {
					return nil, err
				}
				if a.Action != "enable" && a.Action != "disable" {
					return nil, userError("action must be one of: enable, disable")
				}
				before, after, err := wr.SetKeyEnabled(ctx, org, ref, strings.TrimSpace(a.Provider), a.Action == "enable")
				if err != nil {
					return nil, writeFailed("set_provider_key_status", err)
				}
				audit(ctx, "set_provider_key_status", org, "action", a.Action, "key_id", after.ID, "provider", after.Provider)
				msg := after.Provider + " key '" + after.Label + "': " + before.Status + " -> " + after.Status
				if a.Action == "enable" {
					msg += "; cooldowns and credit marks cleared."
				} else {
					msg += "; it is no longer used for routing. Add the key again on the dashboard to use it again."
				}
				return ln.add(map[string]any{"changed": msg, "before": before, "after": after}, "url", pageProviders), nil
			},
		},
		{
			Name: "set_model_alias", Write: true,
			Description: "Add a model alias, or point an existing alias at another model. Apps can then call the alias (e.g. 'fast') as the model name and router0 " +
				"sends the request to the target model. The target is a model name as in list_models (provider-specific ids are accepted) and must not be another alias; " +
				"the alias must not equal a real model name. Use for 'make fast point to llama-3.3-70b', 'add an alias smart for claude-sonnet'. " +
				"A target that is an embedding model makes an embedding alias (served by POST /v1/embeddings). " +
				"Sets a single any-provider step; an alias with several steps is edited on the dashboard's Aliases page instead." + writeNote + " (Aliases page.)",
			InputSchema: objReq(writeProps(map[string]any{
				"alias": map[string]any{"type": "string", "description": "Alias name: 1-64 of a-z, 0-9, '.', '_', ':', '-', e.g. 'fast'."},
				"model": map[string]any{"type": "string", "description": "Target model, e.g. 'llama-3.3-70b'."},
			}), "alias", "model"),
			Run: func(ctx context.Context, org string, raw json.RawMessage) (any, error) {
				var a struct {
					Alias string `json:"alias"`
					Model string `json:"model"`
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				alias, err := trimmed(a.Alias, 64, "alias")
				if err != nil {
					return nil, err
				}
				model, err := trimmed(a.Model, 200, "model")
				if err != nil {
					return nil, err
				}
				got, prev, err := wr.SetAlias(ctx, org, callerFrom(ctx).actor(), alias, model)
				if err != nil {
					return nil, writeFailed("set_model_alias", err)
				}
				audit(ctx, "set_model_alias", org, "alias", got.Alias, "model", got.Model, "previous_model", prev)
				msg := "Added alias '" + got.Alias + "' -> " + got.Model + "."
				switch {
				case prev == got.Model:
					msg = "Alias '" + got.Alias + "' already pointed to " + got.Model + "; nothing changed."
				case prev != "":
					msg = "Alias '" + got.Alias + "' now points to " + got.Model + " (was " + prev + ")."
				}
				out := map[string]any{"changed": msg, "alias": got}
				if prev != "" {
					out["previous_model"] = prev
				}
				return ln.add(out, "url", pageAliases), nil
			},
		},
	}
}
