# router0

An org-scoped, OpenAI-compatible LLM gateway. Each org brings its own provider keys (BYOK), issues many revocable service tokens (`r0-sk-...`), and calls one endpoint with a model name. router0 resolves the model across the org's providers, tries them in a fixed priority order (key order inside a provider), fails over on any error, and returns one of three distinct, actionable errors: 404 (model not found), 402 (out of credits), 429 (rate limited, with `Retry-After`).

- **Gateway:** Go 1.22 (`cmd/router`), chi, pgx, AES-256-GCM key storage, Prometheus metrics.
- **Dashboard:** Next.js 14 (`dashboard/`): tokens, provider keys + order, routing priority, request log with failover trail.
- **Storage:** PostgreSQL 14+ is the only external service. There is no Redis: cooldowns and credit state live in Postgres, short-lived caches live in process memory.

Specs live in `spec/` (start with `spec/roadmap.md` and `spec/api.md`).

## Quick start (bare-local, no Docker, no Redis)

Prerequisites: Go 1.22+, Node 18+ with pnpm, Homebrew `postgresql@14`.

```bash
brew services start postgresql@14     # if not running
make db                               # creates databases router0 and router0_test (idempotent)

cp .env.example .env
# edit .env: DATABASE_URL=postgres://<your-os-user>@127.0.0.1:5432/router0?sslmode=disable
#            AES_KEY=$(openssl rand -hex 32)   JWT_SECRET=$(openssl rand -base64 32)
#            ROUTER0_ZER0_* and ROUTER0_PUBLIC_URL (required, see "Sign-in and identity via Zer0")
```

Use `127.0.0.1`, not `localhost` (IPv6 `::1` is refused). Set `GO111MODULE=on` for every Go command (the Makefile does).

### Try it without real provider keys

```bash
# terminal 1: mock providers (Groq :9901, OpenRouter :9902, Anthropic :9903, Gemini :9904, Mesh API :9905, Tavily :9906)
make mock

# terminal 2: the gateway, pointed at the mocks (migrations run on start)
source .env && GROQ_BASE_URL=http://127.0.0.1:9901/v1 OPENROUTER_BASE_URL=http://127.0.0.1:9902/v1 \
  ANTHROPIC_BASE_URL=http://127.0.0.1:9903/v1 GOOGLE_BASE_URL=http://127.0.0.1:9904 \
  MESHAPI_BASE_URL=http://127.0.0.1:9905/v1 TAVILY_BASE_URL=http://127.0.0.1:9906 make dev

# terminal 3: the dashboard
cd dashboard && pnpm install && pnpm dev     # http://localhost:3000
```

Sign in with Google (via Zer0) at http://localhost:3000/auth/login. There are no passwords or invites: access comes from your Zer0 router0 role, and you land in your Zer0 tenant's org (created on the tenant's first sign-in; to use an existing org instead, put its id in `ROUTER0_ZER0_TENANT_ORGS` before that). To be a platform admin: `UPDATE users SET role = 'admin' WHERE email = '<you>'` after the first sign-in. Then:

1. **Provider Keys:** the mock picks its behaviour from the key you add. Add Groq `mock-429-15-a` (label `groq-a`), Groq `mock-ok-b` (`groq-b`) and OpenRouter `mock-ok-or` (`or-main`).
2. **Tokens:** create `demo-svc` and copy the `r0-sk-...` token into `T` (it is shown once).
3. Call the gateway:

```bash
T=r0-sk-...
curl -s localhost:8080/v1/models -H "Authorization: Bearer $T"

curl -s -D - localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $T" -H 'Content-Type: application/json' \
  -d '{"model":"llama-3.3-70b","messages":[{"role":"user","content":"hi"}]}'
# 200, X-Router0-Provider: groq, X-Router0-Key: groq-b, X-Router0-Attempts: 2

curl -sN localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $T" -H 'Content-Type: application/json' \
  -d '{"model":"llama-3.3-70b","stream":true,"messages":[{"role":"user","content":"hi"}]}'

# force a provider (restricts AND orders)
curl -s -D - localhost:8080/v1/chat/completions -H "Authorization: Bearer $T" \
  -H 'X-Router0-Providers: openrouter' -H 'Content-Type: application/json' \
  -d '{"model":"llama-3.3-70b","messages":[{"role":"user","content":"hi"}]}'
```

4. **Requests page:** the request shows its failover trail (`groq-a` rate limited, then `groq-b` ok). **Routing page:** move OpenRouter above Groq and save; the next call is served by OpenRouter.

Mock key behaviours: `mock-ok*` (200, JSON and SSE), `mock-429-<secs>*` (429 + `Retry-After`), `mock-402*` (402), `mock-401*` (401), `mock-500*`, `mock-503*`, `mock-404*`, `mock-400*`, `mock-midstream*` (stream drops after two chunks).

### With real keys

Same flow without the `*_BASE_URL` overrides: add real Groq / OpenRouter keys and call with `"model":"llama-3.3-70b"` (any provider-specific id such as `meta-llama/llama-3.3-70b-instruct` also resolves).

## Anthropic, Gemini, Mesh API, tool calling, catalog and aliases

**Providers.** Add keys on the Provider Keys page (or `POST /api/keys`):

| Provider id | Key looks like | Base URL env (default) | Notes |
|-------------|----------------|------------------------|-------|
| `anthropic` | `sk-ant-...` | `ANTHROPIC_BASE_URL` (`https://api.anthropic.com/v1`) | native Messages API; OpenAI requests are translated, streaming included |
| `google` (alias `gemini`) | `AIza...` | `GOOGLE_BASE_URL` (`https://generativelanguage.googleapis.com`) | OpenAI-compatible chat endpoint plus native model listing |
| `meshapi` (aliases `aifiesta`, `mesh`) | `rsk_...` | `MESHAPI_BASE_URL` (`https://api.meshapi.ai/v1`) | OpenAI-compatible; vendor-prefixed ids such as `mistral/mistral-7b-instruct-v0` |

**Tool calling** is OpenAI-format and works the same on Groq, OpenRouter, Anthropic, Gemini and Mesh API, streaming included: send `tools` and `tool_choice`, get `finish_reason: "tool_calls"` with `tool_calls[].id`, send back the assistant turn and `role: "tool"` messages with `tool_call_id`. Gemini quirks (missing ids, repeated indexes, `stop` finish reason) and Anthropic's `tool_use`/`tool_result` blocks are normalised by the adapters.

**Using router0 from an OpenAI-compatible agent:** base URL `http://localhost:8080/v1`, API key = a service token (`r0-sk-...`), model = a canonical name from `GET /v1/models` (for example `claude-sonnet-5-5`, `gemini-2.5-flash`, `llama-3.3-70b`, `mistral-7b`). Pin a provider with `X-Router0-Providers: google` (or `anthropic`, `meshapi`/`aifiesta`/`mesh`).

**Model compatibility:** router0 adapts each attempt to the model that serves it, so a request does not fail on a parameter that model rejects. Claude models that deprecate sampling (Opus 4.7+, Sonnet 5+, Haiku 5+, Fable, Mythos) get no `temperature`/`top_p`; OpenAI reasoning models (`gpt-5*`, `o*`) get no `stop`; the response header `X-Router0-Dropped-Params` lists what was removed. A `json_schema` `response_format` sent to any Claude model is rewritten for Claude structured outputs (numeric bounds and other unsupported keywords move into the field `description`), and the native Anthropic adapter enforces it with structured outputs (`json_object` becomes an instruction). Rules live in `internal/providers/compat.go`; details in `spec/api.md` › Model compatibility. Failed attempts keep the provider's error message (secrets redacted, max 500 chars), shown in the dashboard's Requests trail and in analytics/MCP failure lists.

```python
from openai import OpenAI
c = OpenAI(base_url="http://localhost:8080/v1", api_key="r0-sk-...")
tools = [{"type": "function", "function": {"name": "get_weather", "parameters": {
    "type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"]}}}]
msgs = [{"role": "user", "content": "Weather in Paris?"}]
r = c.chat.completions.create(model="claude-sonnet-5-5", messages=msgs, tools=tools)
call = r.choices[0].message.tool_calls[0]
msgs += [r.choices[0].message, {"role": "tool", "tool_call_id": call.id, "content": '{"temp_c":18}'}]
print(c.chat.completions.create(model="claude-sonnet-5-5", messages=msgs, tools=tools).choices[0].message.content)
```

**Images (vision input).** A `user` message may mix text and `image_url` parts, OpenAI style; the order is kept:

```json
{"role": "user", "content": [
  {"type": "text", "text": "Photo 1: storefront"},
  {"type": "image_url", "image_url": {"url": "data:image/png;base64,iVBORw0..."}},
  {"type": "text", "text": "Photo 2: receipt"},
  {"type": "image_url", "image_url": {"url": "https://example.com/receipt.jpg"}}
]}
```

Anthropic gets native `image` blocks (base64 source with its `media_type`, or a URL source for `http(s)` URLs; JPEG, PNG, GIF and WebP only, max 5 MB per image). Gemini, Groq, OpenRouter, Mesh API, NVIDIA, Together and Baseten get the parts unchanged; a model that cannot take images answers `400 upstream_rejected_request` with the provider's message. Images are never silently dropped. Request bodies are capped at 20 MiB (`413 request_too_large`) and are never logged or stored. Text-only requests are unchanged.

**Catalog.** `/v1/models` lists chat models and embedding models (each with `router0.kind`, `chat` or `embedding`; `?kind=embedding` lists one kind). Image, audio and other models are discovered and kept (dashboard **Catalog** page, kind filter; `GET /api/catalog?kind=image`), but a request for one returns `404 model_not_found`. "Refresh now" (`POST /api/catalog/refresh`) re-lists every provider. A model a provider added after the last refresh is found on demand at request time (60 s per-model debounce).

**Aliases.** An alias is a name your services send as `model`; router0 routes it through ordered **steps**, each a model on one provider (or on any provider, in your routing order), and fails over from step to step. Manage them on the dashboard's **Aliases** page or with the API (owner/admin; `GET` for any member):

```bash
curl -X POST $ROUTER/api/aliases -H "Authorization: Bearer $JWT" -d '{
  "alias": "smart", "description": "support chat", "capabilities": ["chat", "tools"], "strategy": "ordered",
  "steps": [{"provider": "meshapi", "model": "claude-haiku-5-5"},
            {"provider": "anthropic", "model": "claude-haiku-4-5"},
            {"provider": null, "model": "llama-3.3-70b"}]}'
```

- `strategy`: `ordered` (steps in order), `round_robin` (each request starts at the next step), or `weighted` (`weight` per step; the first step is drawn by weight, weight 0 = fallback only).
- `capabilities` (`chat`, `vision`, `tools`, `json`, or only `embedding` for an embedding alias, see Embeddings): a request that needs one the alias does not declare (an image, `tools`, JSON mode) gets `400 capability_not_supported`. Steps whose model is known to lack a needed capability are skipped; a step whose model lacks a declared one cannot be saved, and unknown support is saved with a warning.
- Responses carry `X-Router0-Alias` and `X-Router0-Alias-Step` (0-based index of the step that served it); the response `model` is that step's model, and the request log records both.
- `PUT /api/aliases/smart` replaces the definition, `DELETE /api/aliases/smart` removes it, and `GET /api/catalog/providers` lists each provider's models with their capability flags. The old body `{"alias":"smart","canonical_model":"claude-sonnet-5-5"}` still creates a one-step alias. A name that equals an existing model is rejected with `422 alias_shadows_model`; a duplicate with `409 alias_conflict`.

**Embeddings.** `POST /v1/embeddings` is OpenAI-compatible: `model` (an embedding model or an embedding alias), `input` (a string, an array of strings, an array of token ids or an array of token-id arrays; at most 2048), optional `dimensions`, `encoding_format` (`float` or `base64`) and `user`. It routes like chat: provider order, key order, failover, cooldowns, token budgets and model allowlists, `X-Router0-*` headers, one request-log row (`kind = embedding`, input tokens, cost and `cost_source`). Today only **Mesh API** serves embeddings (Anthropic has no embeddings API; other providers get an adapter when an org adds a key for them). Prefer the provider id (e.g. `mistralai/mistral-embed`, `qwen/qwen3-embedding-8b`) as `model`: vectors are only comparable within one model, and a canonical name can stand for several provider ids (Mesh `intfloat/multilingual-e5-large` and `-instruct` share `multilingual-e5-large`). `dimensions` works only on models that support truncation (e.g. Qwen3 embeddings; `mistral-embed` answers `400 upstream_rejected_request`).

```bash
curl -s $ROUTER/v1/embeddings -H "Authorization: Bearer $T" -H 'Content-Type: application/json' \
  -d '{"model":"qwen/qwen3-embedding-8b","input":["first text","second text"],"dimensions":256}'
# {"object":"list","model":"qwen3-embedding-8b","data":[{"object":"embedding","index":0,"embedding":[…]},…],
#  "usage":{"prompt_tokens":4,"total_tokens":4}}
```

```python
c.embeddings.create(model="mistralai/mistral-embed", input=["a", "b", "c"]).data[2].embedding
```

An **embedding alias** declares only the `embedding` capability and its steps are embedding models (dashboard Aliases page: type "Embeddings"): `{"alias":"vectors","capabilities":["embedding"],"steps":[{"provider":"meshapi","model":"mistral-embed"}]}`. A chat request to an embedding alias, or an embeddings request to a chat alias, gets `400 capability_not_supported`; a chat model at `/v1/embeddings` (or an embedding model at chat) gets `404 model_not_found` saying which endpoint serves it. Analytics, the Requests page and the MCP usage tools filter and group by request kind (`kind=chat|embedding|search`, `group_by=kind`). Mock: the Mesh mock serves `/v1/embeddings` (`openai/text-embedding-3-small`, `mistral/mistral-embed`; any model id containing `fail-` answers 503).

**Web search.** `POST /v1/search` returns web results in the common search API format (Perplexity's Search API), whichever provider answers. Add a Tavily key (`tvly-...`, provider id `tavily`) on the Provider Keys page. Service tokens, budgets, failover, `X-Router0-*` headers and the request log (`kind = search`, about $0.008 per search) work as for chat; the provider priority list does not apply, and a token with a model allowlist needs `web-search` on it.

```bash
curl -s $ROUTER/v1/search -H "Authorization: Bearer $T" -H 'Content-Type: application/json' \
  -d '{"query":"Bengaluru metro","search_recency_filter":"week","max_results":5}'
# {"object":"search","id":"r0-…","results":[{"title":"…","url":"…","snippet":"…","date":"2026-12-28"},…]}
```

Options: `max_results`, `country` (`IN`), `search_domain_filter` (`["a.com","-b.com"]`; `-` excludes), `search_after_date_filter` and `search_before_date_filter` (`MM/DD/YYYY`), `search_recency_filter` (`day`, `week`, `month`, `year`), and router0's own `include_raw_content` (adds the page text as `raw_content`). Rules: `spec/api.md`. `date` can be `null`. Mock keys: `tvly-mock-ok-a`, `tvly-mock-432-a` (out of credits), `tvly-mock-empty-a` (no results).

**Mock keys** (Phase 2 mocks): Anthropic `mock-ok-anth`, `mock-credits-*` (400 "credit balance is too low" -> router0 402), `mock-529-*` (overloaded -> failover); Mesh keys may carry the prefix, e.g. `rsk_mock-429-15-a`. Select a scripted tool conversation by adding `[scenario:single]`, `[scenario:parallel]` or `[scenario:chain]` to the user message together with a `tools` list. `curl -X POST localhost:9902/_models -d '["acme/new-model-x"]'` changes a mock's model list (on-demand discovery demo).

## Budgets, balances and key state

**Monthly budgets.** `PATCH /api/keys/{id} {"monthly_budget_usd": 50}` (owner/admin; `null` removes it, `0` pauses the key; the smallest non-zero budget is `0.0001`). Each successful request adds its estimated cost to the key's spend for the current UTC month. Costs come from the provider's reported cost, else the provider's listing price in the catalog, else router0's price table (see Analytics and cost estimates). Once spend reaches the budget, the key is skipped (`skip_reason: budget_exhausted`). If no other key can serve the request, the client gets `402 insufficient_credits`. Budgets reset at 00:00 UTC on the 1st. The counter is rebuilt from the request log on startup and every hour. The keys page shows spend against budget (estimated) and has a budget editor. The Costs page shows a bar per key.

**Balances (OpenRouter).** router0 reads each active OpenRouter key's remaining balance (`GET /key`, plus `/credits` for keys without their own limit) on startup and every `ROUTER0_BALANCE_POLL_SECONDS` (600). The keys page "Poll balances" button, or `POST /api/keys/poll-balances`, does it on demand. A key at $0 is marked out of credits and skipped before it fails. The mark lasts one poll interval plus a minute, and a later poll with a positive balance clears it. A 402 from a live request is never cleared by a poll. Other providers have no per-key balance API and show "not available". On Cloud Run with request-based CPU (`--min-instances 0`), the periodic loop only runs while the service is handling traffic. The startup poll and the button still work.

**Service-token budgets.** `PATCH /api/tokens/{id} {"monthly_budget_usd": 25}` (Tokens page "Set monthly budget") caps what one calling app can spend per UTC month, whatever keys serve it. Over the cap, its requests get `402 token_budget_exceeded` before any provider is called; other tokens are unaffected. The counter is reconciled from the request log like key spend.

**Model allowlists per token.** `PATCH /api/tokens/{id} {"allowed_models": ["llama-3.3-70b", "fast"]}` (Tokens page, "Models" column) limits a token to those models or aliases (an alias is allowed when its name is listed, or every one of its step models is); anything else gets `403 model_not_allowed`, and `/v1/models` shows only the allowed ones. `null` allows every model again.

**Reset state.** `POST /api/keys/{id}/reset-state` (the keys page "Reset state" button) deletes a key's cooldown and out-of-credits rows, so the next request tries it again. It does not lift a budget; raise or remove the budget instead.

With the mocks: set a key's budget to `0.0001` and send requests until it shows "budget reached". To run the balance poll against the mock, run `curl -X POST localhost:9902/_balance -d 0`, then click "Poll balances": `or-main` shows "out of credits" and is skipped. Then run `-d 5` and poll again to clear it.

## Analytics and cost estimates

**Costs.** Each request is priced from the first available source, recorded as `cost_source` on the request log: the cost the provider reports in its response (`provider`), the per-model price in the provider's own model listing stored in the catalog (`catalog`; Mesh API, OpenRouter, Together), router0's built-in table of vendor list prices (`table`, `internal/pricing/pricing.go`), else `unknown`, shown as **unpriced** (not $0). Budgets use these estimates. On upgrade the gateway re-prices the existing request log once at start-up (`cost backfill:` log lines, table `cost_backfills`). See `spec/data.md` › Cost Estimation.

**Analytics page** (`/dashboard/analytics`, every org member): spend and tokens over time by agent (service token), model, provider or alias; month to date and a month-end projection; error rate, failovers and failed attempts; p50/p95 latency and time to first token per model and provider; a drilldown per agent with its budget, slowest and failed requests. API: `GET /api/analytics`, `GET /api/analytics/agents/{token_id}`. The same queries back the MCP tools `get_usage`, `get_usage_timeseries`, `get_reliability` and `get_latency`, so Zer0 can answer "what did sales0 spend this week?", "which model failed most yesterday?" and "how slow is gemini-4-argon on Mesh?".

The request log schema (stable, for export) is in `spec/data.md` › Request log schema. Nothing prunes it.

## How the gateway behaves

- **Model resolution:** the requested name is canonicalised (`llama-3.3-70b-versatile`, `meta-llama/llama-3.3-70b-instruct` and `Llama-3.3-70B` are the same model) and matched against the org's catalog, which is discovered from each provider's model list.
- **Routing:** providers in the org's priority order, keys in position order. `X-Router0-Providers: a,b` overrides the order for one request. Keys in cooldown (rate limited, out of credits) are skipped without a call; a transiently failing key is only moved to the end of the plan.
- **Failover:** any error moves on to the next candidate (max 8 attempts). Streaming fails over only before the first chunk; after that the client gets a `stream_interrupted` error event and `[DONE]`.
- **Response headers:** `X-Router0-Request-Id`, `-Canonical-Model`, `-Attempts` always; `-Provider`, `-Model`, `-Key`, `-Latency-Ms` on success; `Retry-After` on 429.
- **Privacy:** only metadata is stored (never prompts, responses, provider error bodies or keys).

| HTTP | `error.code` | Meaning |
|------|--------------|---------|
| 400 | `invalid_json`, `missing_model`, `unsupported_content`, `invalid_image`, `invalid_provider_override`, `invalid_parameter` (embeddings, search) | rejected before routing |
| 400 | `capability_not_supported` | the alias does not declare what the request needs (or is an embedding alias at chat / a chat alias at embeddings) |
| 413 | `request_too_large` | body over 20 MiB |
| 400 | `upstream_rejected_request` | every provider rejected the request itself |
| 401 | `invalid_api_key` | missing, unknown or revoked service token |
| 404 | `model_not_found` | no provider the org uses offers the model |
| 404 | `search_not_configured` | the org has no active web search key |
| 402 | `insufficient_credits` | nothing rate limited, at least one provider out of credits |
| 429 | `rate_limited` | at least one provider rate limited; `Retry-After` = soonest cooldown end |
| 503 | `all_providers_failed` | anything else (transient errors, auth failures) |

Precedence when several apply: 429 > 402 > 404 > 400 > 503. Every error body carries `error.router0.attempts`. Full contract: `spec/api.md`.

## Development

```bash
make test         # unit tests (creates router0_test if needed)
make build        # bin/router
make gate-phase1  # the full Phase 1 gate (see below)
make gate-phase2  # the full Phase 2 gate: Phase 1 + Anthropic/Gemini/Mesh/tool-calling/catalog tests
make smoke        # optional real-key smoke tests (TEST_GROQ_KEY, TEST_OPENROUTER_KEY, TEST_ANTHROPIC_KEY, TEST_GEMINI_KEY, TEST_MESHAPI_KEY)
make gate-phase10 # the full Phase 10 gate: every phase's tests, including web search
make smoke-search # live Tavily search (needs TAVILY_API_KEY, uses two credits)
```

The **Phase 1 gate** (`make gate-phase1`) builds, vets, runs unit tests, runs every `TestPhase1_*` integration test against the real Postgres database `router0_test` with mock providers, checks that go-redis is gone from `go.mod` and no legacy branding is left in the dashboard, and builds the dashboard. It needs only local Postgres.

Integration tests (`internal/integration`) drive `server.New`, the same route table `cmd/router` uses, over HTTP; providers are scripted mock servers from `internal/testutil/mockprovider`, selected through `GROQ_BASE_URL` / `OPENROUTER_BASE_URL` / `ANTHROPIC_BASE_URL` / `GOOGLE_BASE_URL` / `MESHAPI_BASE_URL` / `TAVILY_BASE_URL`. The OpenAI-SDK-style agent loop used by the tool-calling tests is `internal/testutil/agentloop`. Each test creates its own org and never truncates tables.

### Troubleshooting

- **`pnpm` fails on Node 22 on this machine** (broken asdf shim): prefix dashboard commands with `ASDF_NODEJS_VERSION=23.11.0`, e.g. `ASDF_NODEJS_VERSION=23.11.0 pnpm run build`. `make gate-phase1` / `gate-phase2` already do.
- **Go builds ignore modules:** asdf may set `GO111MODULE=off` globally; use `GO111MODULE=on` (the Makefile exports it).
- **Connection refused on `localhost:5432`:** use `127.0.0.1` in `DATABASE_URL`.

### Metrics and logs

`GET /metrics` (platform admin JWT only; Prometheus, `router0_*` names; see `config/alerts.yaml`). Budgets and balances: `router0_key_skips_total{provider,reason}` (`rate_limited`, `credits_exhausted`, `budget_exhausted`), `router0_spend_usd_total{provider}` (estimated), `router0_balance_polls_total{provider,result}`, `router0_spend_reconcile_total{status}`, `GET /health` (public; `{"status":"ok","version":"<short sha>","db":"ok"}`, 503 with `"status":"error"` when the database is down; `version` from `ROUTER0_VERSION`, set by the deploy, `dev` when unset). Logs are JSON on stdout with `service: router0`; one `request_completed` line per inference request.

### MCP endpoint (for Zer0)

The gateway (`router0-gateway`) serves `POST /mcp` (MCP, Streamable HTTP, JSON only) with tools `list_models` (chat and embedding models with their `kind`), `list_providers`, `get_credits` (balances, budgets and a run-out estimate per key), `get_usage` (spend by model, service-token name or provider; named periods or a custom `from`/`to` range), `get_usage_timeseries` (daily or hourly buckets) and `get_reliability` (errors by provider and type, failover counts, latency percentiles). It is disabled unless `ROUTER0_MCP_TOKEN` (bearer token, comma-separated list allowed, separate from `r0-sk-...` tokens) is set; `ROUTER0_MCP_ORG` (org UUID the token is bound to) is then required. Set the optional `ROUTER0_PUBLIC_URL` (router0's public base URL, the dashboard, e.g. `https://router0.example.com`) and every tool result carries `url`, an absolute link to the matching dashboard page; unset, results have no `url`. List tools follow the smallTech agent standard: `limit` defaults to 20 and is at most 50 (`list_models`: at most 200), and results carry `total` and `truncated`. Zer0 admins also get write tools (no `readOnlyHint`, so Zer0 asks the person to confirm first): `create_service_token` (value shown once, only in a DM between the asker and Zer0), `revoke_service_token`, `set_monthly_budget` (token or provider key), `set_provider_priority`, `set_provider_key_status` (enable/disable a key) and `set_model_alias`. They reuse the dashboard API's repositories and each success is audit-logged (`mcp: audit write`: sub, tool, ids; never secrets). No provider key values are returned. Details in `spec/api.md`.

### Sign-in and identity via Zer0

router0 implements the agent side of the Zer0 identity contract (v1). "Sign in with Google" via Zer0 is the only dashboard sign-in (there is no email/password login, registration or invite), and every `/mcp` tool call needs a valid `X-Zer0-Identity`. The gateway refuses to start unless the issuer, client id, client secret, tenant map and public URL are all set.

| Variable (gateway) | Meaning |
|---|---|
| `ROUTER0_ZER0_ISSUER` | Zer0's public base URL (OIDC issuer). Discovery and JWKS are read from it (JWKS cached 1 h, refetched once on an unknown `kid`). |
| `ROUTER0_ZER0_CLIENT_ID` / `ROUTER0_ZER0_CLIENT_SECRET` | router0's OIDC client at Zer0 (`client_id` = `router0`). |
| `ROUTER0_ZER0_TENANT_ORGS` | Zer0 tenant to router0 org, e.g. `smalltech=<org uuid>` (comma-separated for more). For sign-in it only picks the org a tenant gets when it has none yet; MCP calls need the tenant mapped to `ROUTER0_MCP_ORG`. |
| `ROUTER0_PUBLIC_URL` | router0's public URL (the dashboard); the OIDC redirect URI is this plus `/auth/zer0/callback` (override: `ROUTER0_ZER0_REDIRECT_URL`). |

**Dashboard sign-in.** The login page shows only "Sign in with Google". The gateway builds the authorization request (code + PKCE S256, `state`, `nonce`, `tenant` when exactly one is mapped), Zer0 redirects to the dashboard's `/auth/zer0/callback`, and the gateway redeems the code server-side with the client secret and verifies the ID token (signature, `iss`, `aud` = client id, `exp`/`iat` with 60 s skew, `nonce`, `email_verified`). The org is the tenant's: router0 orgs belong to Zer0 tenants (`orgs.zer0_tenant`), one org per tenant; a tenant with no org yet gets the one `ROUTER0_ZER0_TENANT_ORGS` names (now linked to it) or a new org named after it. router0 then finds the user by (tenant, Zer0 `sub`), else by verified email (and links it), else creates it (users have no password), puts it in the tenant's org and issues router0's own session (JWT plus refresh cookie). Platform admin is `users.role = 'admin'`, kept across sign-ins and set in the database. Logout ends the router0 session only.

**Role mapping.** router0 org roles: owner and admin can change tokens, keys, routing, aliases and the catalog; member is read-only. The org role follows Zer0's router0 role on every sign-in: `admin` to owner, `editor` to admin, `viewer` to member. No role means no access. A user who belongs to a different router0 org (e.g. a personal org from before Zer0 sign-in) is moved to the tenant's org; that org, its tokens and keys are left as they are (a router0 user has one org).

**MCP.** Zer0 sends `X-Zer0-Identity` with each `/mcp` call (next to the MCP bearer token). router0 verifies it (`aud` = `router0`, `typ` = `zer0-identity`), maps the tenant to an org, which must be `ROUTER0_MCP_ORG`, and needs at least `viewer` for reads and `admin` for writes (an `editor` is an org admin on the dashboard but cannot change settings through Zer0). A refusal is a tool result with `isError: true` and a plain reason; a call without the header is refused. Tokens are never logged; `sub`, `tenant`, tool and decision are.

**Register at Zer0:** client `router0`, redirect URI `<dashboard URL>/auth/zer0/callback` (production: the value of `ROUTER0_PUBLIC_URL` plus that path, e.g. `https://router0.smalltech.in/auth/zer0/callback`; locally `http://localhost:3000/auth/zer0/callback`).

## Layout

```
cmd/router/          gateway entry point (env, DB, migrations, background jobs)
cmd/mockprovider/    keyless mock providers for manual testing (:9901 to :9906)
cmd/loadtest/        simple load generator (ROUTER0_TOKEN=r0-sk-...)
internal/server/     the single route table (used by main and the tests)
internal/auth/ orgs/ tokens/       JWT, orgs, service tokens
internal/keys/ keystate/ catalog/  provider keys + priority, cooldown state, model catalog
internal/routing/ providers/       candidate plans + failover, provider adapters
internal/handlers/ metadata/ metrics/
internal/mcp/        MCP server (/mcp): reads, plus admin-only writes
internal/zer0/       Zer0 identity: X-Zer0-Identity checks, OIDC sign-in (discovery, JWKS, PKCE)
internal/testutil/mockprovider/    scripted OpenAI-compatible mock provider
internal/integration/              Phase 1 integration tests (build tag: integration)
migrations/          SQL migrations (run automatically on start)
dashboard/           Next.js dashboard
spec/                product and engineering specs
```

## Deployment example

`docker-compose.yml` is a **deployment example only** (a PostgreSQL service; there is no Redis). It is not used for local development or tests. Run the gateway binary (`make build`) next to any PostgreSQL 14+ and set `DATABASE_URL`, `AES_KEY`, `JWT_SECRET` (to rotate `AES_KEY`, see [Rotating AES_KEY](deploy/README.md#rotating-aes_key)); running several instances behind a load balancer is safe because Postgres is the source of truth for tokens and key state (expect up to a few seconds of key-state cache staleness, and up to 30 s for token revocation to reach other instances).
