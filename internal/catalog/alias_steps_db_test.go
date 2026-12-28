package catalog

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/zer0-router/zer0/internal/providers"
)

var yes, no = providers.Bool(true), providers.Bool(false)

// aliasEnv: Mesh lists haiku (vision unknown, tools yes) and a text-only
// llama (vision no); Anthropic lists haiku (vision yes, tools yes).
func aliasEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t, "meshapi", "anthropic")
	ctx := context.Background()
	e.provs["meshapi"].set("anthropic/claude-haiku-4.5", "meta-llama/llama-3.3-70b-instruct")
	e.provs["meshapi"].caps = map[string]providers.ModelCaps{
		"anthropic/claude-haiku-4.5":        {Tools: yes},
		"meta-llama/llama-3.3-70b-instruct": {Vision: no, Tools: yes, JSON: yes},
	}
	e.provs["anthropic"].set("claude-haiku-4-5")
	e.provs["anthropic"].caps = map[string]providers.ModelCaps{"claude-haiku-4-5": {Vision: yes, Tools: yes}}
	for _, p := range []string{"meshapi", "anthropic"} {
		if _, err := e.disc.RefreshProvider(ctx, e.org, p); err != nil {
			t.Fatal(p, err)
		}
	}
	return e
}

func TestDiscoveryStoresCapabilityFlags(t *testing.T) {
	e := aliasEnv(t)
	ctx := context.Background()
	rows, err := e.repo.Lookup(ctx, e.org, "llama-3.3-70b", KindChat)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows %v %v", rows, err)
	}
	c := rows[0].Caps
	if c.Vision == nil || *c.Vision || c.Tools == nil || !*c.Tools || c.JSON == nil || !*c.JSON {
		t.Fatalf("caps %+v", c)
	}
	got, _ := e.res.ResolveModel(ctx, e.org, "claude-haiku-4-5")
	for _, en := range got {
		switch en.Provider {
		case "anthropic":
			if en.Caps.Vision == nil || !*en.Caps.Vision {
				t.Fatalf("anthropic vision %+v", en.Caps)
			}
		case "meshapi":
			if en.Caps.Vision != nil || en.Caps.JSON != nil {
				t.Fatalf("mesh caps should be unknown: %+v", en.Caps)
			}
		}
	}
	// A later listing that stops declaring a flag makes it unknown again.
	e.provs["meshapi"].caps = nil
	if _, err := e.disc.RefreshProvider(ctx, e.org, "meshapi"); err != nil {
		t.Fatal(err)
	}
	rows, _ = e.repo.Lookup(ctx, e.org, "llama-3.3-70b", KindChat)
	if rows[0].Caps.Vision != nil {
		t.Fatalf("stale flag kept: %+v", rows[0].Caps)
	}
}

func TestNormalizeCapabilities(t *testing.T) {
	cases := []struct {
		in   []string
		want []string
	}{
		{nil, []string{"chat"}},
		{[]string{"tools", "Vision", "tools"}, []string{"chat", "vision", "tools"}},
		{[]string{"embedding"}, []string{"embedding"}},
		{[]string{" Embedding ", "embedding"}, []string{"embedding"}},
	}
	for _, c := range cases {
		got, err := NormalizeCapabilities(c.in)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v -> %v %v want %v", c.in, got, err, c.want)
		}
	}
	var ae *AliasError
	if _, err := NormalizeCapabilities([]string{"audio"}); !errors.As(err, &ae) || ae.Code != "invalid_capabilities" {
		t.Fatalf("audio: %v", err)
	}
	// An alias serves either chat completions or embeddings (SMA-160).
	for _, mixed := range [][]string{{"embedding", "chat"}, {"embedding", "json"}, {"vision", "embedding"}} {
		if _, err := NormalizeCapabilities(mixed); !errors.As(err, &ae) || ae.Code != "invalid_capabilities" {
			t.Fatalf("%v: %v", mixed, err)
		}
	}
	a := Alias{Capabilities: []string{"embedding"}}
	if !a.EmbeddingOnly() || a.Declares("chat") {
		t.Fatal("embedding-only alias")
	}
	a = Alias{Capabilities: []string{"tools"}}
	if a.EmbeddingOnly() || !a.Declares("chat") || !a.Declares("tools") || a.Declares("vision") {
		t.Fatal("chat implied")
	}
}

func checkCode(t *testing.T, err error, code string) {
	t.Helper()
	var ae *AliasError
	if !errors.As(err, &ae) || ae.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}

func TestCheckStepsValidation(t *testing.T) {
	e := aliasEnv(t)
	ctx := context.Background()
	chat := []string{"chat"}
	st := func(p, m string, w int) AliasStep { return AliasStep{Provider: p, Model: m, Weight: w} }

	ok, err := e.repo.CheckSteps(ctx, e.org, chat, []AliasStep{
		st("mesh", "anthropic/claude-haiku-4.5", 1), // provider alias + provider-specific id
		st("", "Claude-Haiku-4-5", 1),
		st("anthropic", "claude-haiku-4-5", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []AliasStep{{"meshapi", "claude-haiku-4-5", 1}, {"", "claude-haiku-4-5", 1}, {"anthropic", "claude-haiku-4-5", 0}}
	if !reflect.DeepEqual(ok.Steps, want) || len(ok.Warnings) != 0 {
		t.Fatalf("normalised %+v warnings %v", ok.Steps, ok.Warnings)
	}

	_, err = e.repo.CheckSteps(ctx, e.org, chat, nil)
	checkCode(t, err, "invalid_steps")
	many := make([]AliasStep, MaxAliasSteps+1)
	_, err = e.repo.CheckSteps(ctx, e.org, chat, many)
	checkCode(t, err, "invalid_steps")
	_, err = e.repo.CheckSteps(ctx, e.org, chat, []AliasStep{st("nosuch", "claude-haiku-4-5", 1)})
	checkCode(t, err, "unknown_provider")
	_, err = e.repo.CheckSteps(ctx, e.org, chat, []AliasStep{st("groq", "claude-haiku-4-5", 1)})
	checkCode(t, err, "provider_not_configured")
	_, err = e.repo.CheckSteps(ctx, e.org, chat, []AliasStep{st("anthropic", "llama-3.3-70b", 1)})
	checkCode(t, err, "model_not_offered")
	_, err = e.repo.CheckSteps(ctx, e.org, chat, []AliasStep{st("", "bogus-model-x", 1)})
	checkCode(t, err, "model_not_offered")
	_, err = e.repo.CheckSteps(ctx, e.org, chat, []AliasStep{st("", "claude-haiku-4-5", -1)})
	checkCode(t, err, "invalid_weight")
	_, err = e.repo.CheckSteps(ctx, e.org, chat, []AliasStep{st("", "", 1)})
	checkCode(t, err, "invalid_steps")
	_, err = e.repo.CheckSteps(ctx, e.org, chat, []AliasStep{st("anthropic", "claude-haiku-4-5", 1), st("anthropic", "claude-haiku-4-5", 2)})
	checkCode(t, err, "duplicate_step")

	// A step must name a model, not another alias.
	if _, err := e.repo.CreateAlias(ctx, e.org, "fast", "claude-haiku-4-5", ""); err != nil {
		t.Fatal(err)
	}
	_, err = e.repo.CheckSteps(ctx, e.org, chat, []AliasStep{st("", "fast", 1)})
	checkCode(t, err, "invalid_steps")

	// Capabilities: "no" rejects, "unknown" warns, mixed warns.
	_, err = e.repo.CheckSteps(ctx, e.org, []string{"chat", "vision"}, []AliasStep{st("meshapi", "llama-3.3-70b", 1)})
	checkCode(t, err, "capability_not_supported")
	res, err := e.repo.CheckSteps(ctx, e.org, []string{"chat", "vision"}, []AliasStep{st("meshapi", "claude-haiku-4-5", 1)})
	if err != nil || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "unknown") {
		t.Fatalf("unknown vision: %v %v", res, err)
	}
	res, err = e.repo.CheckSteps(ctx, e.org, []string{"chat", "vision", "tools"}, []AliasStep{st("anthropic", "claude-haiku-4-5", 1)})
	if err != nil || len(res.Warnings) != 0 {
		t.Fatalf("anthropic vision+tools: %v %v", res, err)
	}
	res, err = e.repo.CheckSteps(ctx, e.org, []string{"chat", "vision"}, []AliasStep{st("", "claude-haiku-4-5", 1)})
	if err != nil || len(res.Warnings) != 0 {
		t.Fatalf("any-provider haiku has a yes: %v %v", res, err)
	}
}

// The name that allows POST /v1/search in a token's allowlist cannot be an
// alias, in any spelling the allowlist canonicalises to it.
func TestAliasNameReservedForSearch(t *testing.T) {
	e := aliasEnv(t)
	ctx := context.Background()
	steps := []AliasStep{{"", "claude-haiku-4-5", 1}}
	for _, name := range []string{"web-search", "Web-Search", " WEB-SEARCH ", "web-search-latest"} {
		_, create := e.repo.CreateAlias(ctx, e.org, name, "claude-haiku-4-5", "")
		_, _, upsert := e.repo.UpsertAlias(ctx, e.org, name, "claude-haiku-4-5", "")
		_, save := e.repo.SaveAlias(ctx, e.org, AliasSpec{Alias: name, Steps: steps}, "", true)
		_, replace := e.repo.SaveAlias(ctx, e.org, AliasSpec{Alias: name, Steps: steps}, "", false)
		for op, err := range map[string]error{"create": create, "upsert": upsert, "save": save, "replace": replace} {
			var ae *AliasError
			if !errors.As(err, &ae) || ae.Code != "alias_reserved" || !strings.Contains(ae.Message, "reserved for web search") {
				t.Errorf("%s %q: %v", op, name, err)
			}
		}
	}
	if list, err := e.repo.ListAliases(ctx, e.org); err != nil || len(list) != 0 {
		t.Fatalf("list: %+v %v", list, err)
	}
	if _, err := e.repo.CreateAlias(ctx, e.org, "web-search-fast", "claude-haiku-4-5", ""); err != nil {
		t.Fatalf("other name: %v", err)
	}
}

func TestSaveAliasCreateReplaceDelete(t *testing.T) {
	e := aliasEnv(t)
	ctx := context.Background()
	spec := AliasSpec{Alias: " Chain ", Description: "test chain", Capabilities: []string{"chat", "tools"}, Strategy: StrategyRoundRobin,
		Steps: []AliasStep{{"meshapi", "claude-haiku-4-5", 1}, {"", "llama-3.3-70b", 3}}}
	a, err := e.repo.SaveAlias(ctx, e.org, spec, e.user, true)
	if err != nil {
		t.Fatal(err)
	}
	if a.Alias != "chain" || a.CanonicalModel != "claude-haiku-4-5" {
		t.Fatalf("saved %+v", a)
	}
	if _, err := e.repo.SaveAlias(ctx, e.org, spec, "", true); !errors.Is(err, ErrAliasExists) {
		t.Fatalf("duplicate create: %v", err)
	}
	got, err := e.repo.GetAlias(ctx, e.org, "CHAIN")
	if err != nil || got == nil {
		t.Fatal(got, err)
	}
	if got.Strategy != "round_robin" || got.Description != "test chain" || !reflect.DeepEqual(got.Capabilities, []string{"chat", "tools"}) ||
		!reflect.DeepEqual(got.Steps, spec.Steps) {
		t.Fatalf("loaded %+v", got)
	}
	// Resolve (single-target view) uses the first step's model.
	if es, _ := e.res.Resolve(ctx, e.org, "chain"); len(es) == 0 || es[0].Canonical != "claude-haiku-4-5" {
		t.Fatalf("resolve alias: %+v", es)
	}

	spec.Steps = []AliasStep{{"anthropic", "claude-haiku-4-5", 2}}
	spec.Strategy, spec.Description = StrategyWeighted, ""
	if _, err := e.repo.SaveAlias(ctx, e.org, spec, "", false); err != nil {
		t.Fatal(err)
	}
	got, _ = e.repo.GetAlias(ctx, e.org, "chain")
	if len(got.Steps) != 1 || got.Steps[0].Provider != "anthropic" || got.Strategy != "weighted" || got.Description != "" {
		t.Fatalf("replaced %+v", got)
	}
	if _, err := e.repo.SaveAlias(ctx, e.org, AliasSpec{Alias: "nope", Steps: spec.Steps}, "", false); !errors.Is(err, ErrAliasNotFound) {
		t.Fatalf("replace missing: %v", err)
	}
	if _, err := e.repo.SaveAlias(ctx, e.org, AliasSpec{Alias: "claude-haiku-4-5", Steps: spec.Steps}, "", true); !errors.Is(err, ErrAliasShadows) {
		t.Fatalf("shadow: %v", err)
	}
	if _, err := e.repo.SaveAlias(ctx, e.org, AliasSpec{Alias: "Bad Name", Steps: spec.Steps}, "", true); !errors.Is(err, ErrAliasInvalid) {
		t.Fatalf("bad name: %v", err)
	}
	list, _ := e.repo.ListAliases(ctx, e.org)
	if len(list) != 1 || list[0].Alias != "chain" {
		t.Fatalf("list %+v", list)
	}
	if err := e.repo.DeleteAlias(ctx, e.org, "chain"); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = e.pool.QueryRow(ctx, `SELECT count(*) FROM org_model_alias_steps WHERE org_id=$1`, e.org).Scan(&n)
	if n != 0 {
		t.Fatalf("steps left after delete: %d", n)
	}
}

func TestSingleTargetAliasesAndMultiStepRefusal(t *testing.T) {
	e := aliasEnv(t)
	ctx := context.Background()
	a, err := e.repo.CreateAlias(ctx, e.org, "smart", "claude-haiku-4-5", "")
	if err != nil {
		t.Fatal(err)
	}
	// chat plus what the model is known to support (Anthropic says vision+tools).
	if !reflect.DeepEqual(a.Capabilities, []string{"chat", "vision", "tools"}) || a.Strategy != "ordered" ||
		len(a.Steps) != 1 || a.Steps[0].Provider != "" {
		t.Fatalf("created %+v", a)
	}
	if _, prev, err := e.repo.UpsertAlias(ctx, e.org, "smart", "llama-3.3-70b", ""); err != nil || prev != "claude-haiku-4-5" {
		t.Fatalf("repoint: %q %v", prev, err)
	}
	got, _ := e.repo.GetAlias(ctx, e.org, "smart")
	if got.CanonicalModel != "llama-3.3-70b" || !reflect.DeepEqual(got.Capabilities, []string{"chat", "vision", "tools"}) {
		t.Fatalf("repointed %+v (capabilities are kept)", got)
	}
	if _, err := e.repo.SaveAlias(ctx, e.org, AliasSpec{Alias: "multi", Steps: []AliasStep{{"", "llama-3.3-70b", 1}, {"", "claude-haiku-4-5", 1}}}, "", true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.repo.UpsertAlias(ctx, e.org, "multi", "llama-3.3-70b", ""); !errors.Is(err, ErrAliasMultiStep) {
		t.Fatalf("multi-step repoint: %v", err)
	}
}

func TestModelsByProvider(t *testing.T) {
	e := aliasEnv(t)
	by, provs, err := e.repo.ModelsByProvider(context.Background(), e.org)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(provs, []string{"anthropic", "meshapi"}) || len(by["meshapi"]) != 2 || len(by["anthropic"]) != 1 {
		t.Fatalf("%v %+v", provs, by)
	}
	if m := by["meshapi"][0]; m.Canonical != "claude-haiku-4-5" || m.ProviderModelID != "anthropic/claude-haiku-4.5" || m.Caps.Tools == nil {
		t.Fatalf("mesh[0] %+v", m)
	}
}
