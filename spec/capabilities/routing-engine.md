# Capability: Routing Engine

Phase 1. Replaces the per-user "best combo" pool/scorer path. Today `Selector.Select(ctx, userID)` and `Pool.SelectComboForSession` ignore the requested model; that is removed.

## What It Does

For each request: turn the requested model into an ordered list of candidates (provider + provider model id + key) using the org's catalog, the fixed provider priority (or the per-request header override), and key order. Then try candidates one after another, skipping keys in cooldown, failing over on any error, until one succeeds or the list is exhausted. On exhaustion, return the single most actionable error.

## Inputs

| Input | Source |
|-------|--------|
| `auth.Principal` (org, token) | Service-token middleware |
| Parsed request (model, stream, body) | `handlers/inference.go` |
| `X-Router0-Providers` header | Request |
| Catalog entries | `catalog.Resolver` |
| Provider order | `orgs.PriorityStore` |
| Active keys per provider, by position | `keys.Repository.ActiveByOrgProvider` |
| Key states | `keystate.Store.Check` |

## Outputs

| Output | Destination |
|--------|-------------|
| Response (JSON or SSE) | Client |
| `routing.Result{Winner, Attempts}` | Metadata recorder (request + attempt rows) |
| `keystate.Mark` calls; key `status='error'` on auth; catalog row unavailable on `model_unavailable` | PostgreSQL (`provider_key_state`, `provider_keys`, `org_model_catalog`) |

## External Calls

| System | Operation | On Failure |
|--------|-----------|------------|
| PostgreSQL | catalog, priority, keys (3 indexed queries) | 503 `upstream_error/router_unavailable` |
| PostgreSQL via keystate | `CheckMany` once per request (2 s in-memory cache), `Mark` on failure | Check error: fail open (treat keys as not blocked), log `warn`. Mark error: log `warn`, continue |
| Provider adapters | `Complete` / `Stream` | Classify → mark → next candidate |

## Business Rules

### Plan construction (`routing.BuildPlan`)

1. `entries := catalog.Resolve(org, model)`. Empty → plan is empty → `404 model_not_found`.
2. Provider order:
   - Header present: parse the comma list, lowercase, trim, map provider aliases via `providers.CanonicalName` (`gemini` → `google`; Assumed: `aifiesta`, `mesh` → `meshapi`), de-duplicate keeping the first occurrence. An unknown provider id → `400 invalid_provider_override` before any upstream call. The order is exactly the header list; providers not in it are excluded.
   - No header: `org_provider_priority` order, then any remaining providers alphabetically.
3. For each provider in order that has an entry: for each active key (`status='active'`) in `position` order → `Candidate{provider, entry.ProviderModelID, key.ID, key.Label}`.
4. Keys whose keystate is `transient_cooldown` are moved to the end of the plan, keeping their relative order. They are not skipped, so a single-key org is not locked out by one blip.
5. Empty plan after the header filter → `404 model_not_found` with message `"… not offered by providers in X-Router0-Providers (groq)"`.

### Alias plans (multi-step aliases, SMA-129)

A requested name that is an org alias (`org_model_aliases`, model-catalog.md › Aliases) is routed through its **steps** instead of one canonical model. A plain model name never reaches this path and behaves exactly as above.

1. **Lookup.** `catalog.Repository.Alias(org, lower(trim(model)))` returns the alias with its steps (one indexed query). Error → `503 router_unavailable`.
2. **Capability gate.** The request's needs are derived from the body: an `image_url` part → `vision`; `tools` or the legacy `functions` (non-empty) → `tools`; `response_format.type` `json_object` or `json_schema` → `json`. A need the alias does not declare → `400 invalid_request_error`, code `capability_not_supported`, `param: "model"`, message naming the missing and the declared capabilities. An embedding alias (declares `embedding` without `chat`) is refused the same way at `/v1/chat/completions`, and a chat alias at `/v1/embeddings` (SMA-160; embedding requests have no other needs). No provider is called. Embedding aliases and plain embedding models then use the same plan builder, executor, failover and key-state cooldowns as chat, resolving models with kind `embedding` and keeping only providers with an embeddings adapter.
3. **Allowlist.** A token with a model allowlist may use the alias when the alias name is on it, or (as before multi-step aliases) when every step's model is. Otherwise `403 model_not_allowed`.
4. **Strategy.** `routing.LookupStrategy(alias.strategy)` orders the steps (`internal/routing/strategy.go`, interface `Strategy{Name(); Order(alias AliasKey, steps []Step, req StrategyRequest) []Step}`, registry `RegisterStrategy`/`LookupStrategy`/`StrategyNames`, so `healthiest` and others can be added without touching the handler or the database). An unknown stored name falls back to `ordered` with a `warn` log.
   - `ordered`: as listed.
   - `round_robin`: request *n* (per gateway instance, per (org, alias), `atomic.Uint64`) starts at step *n* mod *len*; the others follow in rotation order. Assumed: cross-instance exactness is not needed; router0 runs one instance, and with several each rotates on its own.
   - `weighted`: the first step is drawn with probability weight / total over steps with a positive weight; the remaining steps follow by descending weight, ties in listed order; weight 0 = fallback only; all weights 0 = ordered. The random source is injectable (`NewWeighted(*rand.Rand)`; tests register a seeded one).
5. **Expansion.** For each ordered step, `ResolveModel(step.model)` (the catalog resolver without its alias step, so on-demand discovery still applies) gives the model's entries. A step with a provider keeps only that provider's entry; a step without one keeps all, in org provider order, exactly like `BuildPlan`. Entries whose catalog row says **no** for a needed capability are dropped (unknown is kept). `routing.BuildAliasPlan` then expands each step to candidates (that provider's active keys in position order) and drops a (provider, provider model id, key) already planned by an earlier step. Each candidate carries its step index (`Candidate.Step`, the position in the alias definition, 0-based) and the step's canonical model.
6. **Override.** `X-Router0-Providers` filters and reorders providers **within each step**; step order is kept.
7. **Empty plan** → `404 model_not_found` with a message naming the alias: "No step of the alias 'x' has a model that supports vision." when every step with entries was dropped for a capability; the `X-Router0-Providers` variant when an override is set; otherwise "No step of the alias 'x' is served by a provider key in this organization."
8. **Execution.** The existing executor runs the plan unchanged (cooldowns, deprioritised transient keys, failover classes, timeouts, client-cancel handling). The attempt limit for an alias plan is `routing.AliasMaxAttempts(ROUTER0_MAX_ATTEMPTS, steps)` = base + 4 per extra step, never above `routing.HardMaxAttempts` (24), so later steps are reached when earlier ones have several failing keys.
9. **Result.** The response `model` and `X-Router0-Canonical-Model` are the serving step's canonical model (before a winner: the first ordered step's). `X-Router0-Alias` is set on every response for an alias; `X-Router0-Alias-Step` (0-based index in the definition) on success. The request log row gets `alias` and `alias_step`; each attempt row gets its candidate's `alias_step`; the error body's `router0.attempts` entries carry `alias_step` and `model`.

### Search plans (Phase 10)

`POST /v1/search` skips catalog resolution, aliases and the org priority. The handler gives `BuildPlan` one synthetic entry per search provider and the fixed order `tavily`, `anthropic`; the header override, key order, transient deprioritisation and everything below apply unchanged. Rules: web-search.md › Routing.

### Execution (`routing.Executor.Run`)

- Strictly sequential, in plan order. No parallel hedging. Assumed: hedging is removed because it double-bills keys and contradicts fixed priority.
- For each candidate:
  1. State from the request's single `keystate.CheckMany` result (computed before the loop). `rate_limited` or `credits_exhausted` (or P3 `budget_exhausted`) → record `outcome=skipped`, `skip_reason`, `retry_after` → next. Skipped candidates do not count toward `ROUTER0_MAX_ATTEMPTS`.
  2. Decrypt the key (failure → `outcome=error, class=transient, provider_error_code=key_decrypt_failed` → next).
  3. Call the attempt func with a per-attempt context: non-stream timeout `ROUTER0_ATTEMPT_TIMEOUT_SECONDS` (120); stream timeout `ROUTER0_STREAM_FIRST_BYTE_TIMEOUT_SECONDS` (20) until the first chunk, then no router-side cap. Assumed: the current 15 s non-stream timeout is too short for long completions, so it becomes 120 s.
  4. Success → stop. Error → `*providers.ProviderError` (via the adapter's classifier) → record → `keystate.Mark` → side effects (auth → key `status='error'`; `model_unavailable` → catalog row unavailable) → next.
- Stops after `ROUTER0_MAX_ATTEMPTS` (8) attempted candidates. Unattempted candidates are not part of the error decision.
- The client disconnecting (request ctx cancelled) stops the loop immediately. The cancelled attempt is recorded as `error`/`client_cancelled` and the key is **not** marked.
- Fail over on **any** error class, including `bad_request` and `auth`, per the brief.

### Streaming

- The stream attempt func calls `Stream`, then waits for the first item from the channel: a content/role/tool chunk means success (commit). An error event or a channel closed before any chunk means failure, classified, and failover continues.
- On commit, the handler writes `200`, the `X-Router0-*` headers, and the first chunk, then pipes the rest. Every chunk is re-serialised as an OpenAI `chat.completion.chunk` with `model` = canonical name. Raw provider SSE lines are no longer passed through, because Anthropic and Gemini chunks must be translated and the model name rewritten.
- Mid-stream upstream failure → write `data: {"error":{"type":"upstream_error","code":"stream_interrupted",…}}`, then `data: [DONE]`. Record `status=error, error_code=stream_interrupted`. Mark the key per the classified error.
- router0 always sends `stream_options: {"include_usage": true}` upstream for providers that support it (OpenAI-compatible). It forwards the usage chunk to the client only if the client asked for it.

### Exhaustion → final error

`routing.FinalError(result)`. Precedence is defined in error-classification.md: **429 > 402 > 404 > 400 > 503**.

### Response headers

`X-Router0-Request-Id`, `X-Router0-Canonical-Model`, `X-Router0-Attempts` always. `X-Router0-Provider`, `X-Router0-Model`, `X-Router0-Key`, `X-Router0-Latency-Ms` on success. `Retry-After` on 429. For an alias request: `X-Router0-Alias` always, `X-Router0-Alias-Step` on success. `X-Router0-Dropped-Params` on success when the serving model's compatibility rules removed parameters (api.md › Model compatibility).

### Legacy code

`routing/pool.go`, `scorer.go`, `selector.go`, `promoter.go`, `tier.go`, `meta_syncer.go`, `ratelimit.go`, `ratelimit_observer.go` are no longer called from the request path, and their goroutines are not started from `main.go` in Phase 1. `remediate.go`'s `HandleAuthError` behaviour (key → `error`) moves into the executor's side effects. Deleted in Phase 3.

## Success Criteria (all runnable against mock providers)

- [ ] Priority `groq, openrouter`; mock Groq returns 200 → served by Groq, trail length 1.
- [ ] Mock Groq key A returns 500 → served by Groq key B; trail `[A:error/transient, B:success]`.
- [ ] Both Groq keys return 429 → served by OpenRouter; trail has 3 entries.
- [ ] `X-Router0-Providers: openrouter` → mock Groq receives zero requests (call counter) and the response comes from OpenRouter.
- [ ] `X-Router0-Providers: nosuch` → 400 `invalid_provider_override`, and no provider is called.
- [ ] Requesting `llama-3.3-70b` never calls a provider whose catalog lacks it (the request goes only to providers that list it).
- [ ] Streaming: Groq key A fails before the first byte (503), key B streams 3 chunks → the client receives 3 content chunks + `[DONE]`, and the trail shows the failover.
- [ ] Streaming: a mock that sends 2 chunks then closes with an error → the client receives the 2 chunks, a `stream_interrupted` error event, and `[DONE]`; the log row has `error_code=stream_interrupted`.
- [ ] After a 429 with `Retry-After: 30` on Groq key A, a second request within 30 s skips key A without calling it (mock call counter unchanged), and the trail shows `skipped/rate_limited`.
- [ ] A single-key org whose key just got a transient 502 still has the next request attempted on that key (moved to the end, not skipped).
- [ ] Client disconnect during an attempt does not mark the key (no keystate entry).
- [ ] With 10 keys all failing transiently, only 8 upstream calls are made.
- [ ] (SMA-129) Alias `chain` = [groq → llama-3.3-70b, openrouter → llama-3.1-8b], ordered, Groq key returns 500 → served by OpenRouter; `X-Router0-Alias: chain`, `X-Router0-Alias-Step: 1`, response `model` `llama-3.1-8b`; the log row has `alias_step = 1` and the trail steps 0 then 1 (`TestPhase7_AliasOrderedFailover`).
- [ ] (SMA-129) `round_robin` over 3 working steps: 12 requests → 4 per step, rotating (`TestPhase7_AliasRoundRobinSpread`).
- [ ] (SMA-129) `weighted` 80/20/0 with a seeded source: 100 requests → 70–90 on the 80 step, none on the weight-0 step (`TestPhase7_AliasWeightedSplit`).
- [ ] (SMA-129) An image (or tools, or JSON-mode) request to a chat-only alias → `400 capability_not_supported`, zero provider calls; a vision alias skips the provider whose model says no (`TestPhase7_AliasCapabilities`).
- [ ] (SMA-129) Unit: each strategy, plan expansion with dedup, provider-null steps and the override (`internal/routing/alias_test.go`).
