# API: router0

Base URL: `http(s)://<host>:8080`. Three auth schemes:

| Routes | Auth | Notes |
|--------|------|-------|
| `/v1/*` | `Authorization: Bearer r0-sk-…` (service token; legacy `zer0:sk-…` accepted) | Called by backend services |
| `/auth/*` | none / refresh cookie | Login, register |
| `/api/*` | `Authorization: Bearer <JWT>` | Dashboard; scoped to the caller's org (`org_id` claim) |
| `/admin/*`, `/metrics` | JWT with platform `role=admin` | Platform operator |
| `/health`, `/healthz`, `/` | none | Health check |

Org roles on `/api/*`: `owner` and `admin` may write; `member` may only read (GET). Writes by a `member` return `403 forbidden/org_role_required`. Resources of another org return `404` (never `403`).

---

## Inference (OpenAI-compatible)

### `POST /v1/chat/completions` — Phase 1

Request headers:

| Header | Required | Meaning |
|--------|----------|---------|
| `Authorization: Bearer r0-sk-…` | yes | Service token |
| `X-Router0-Providers: groq,openrouter` | no | Restricts AND orders providers for this request, overriding org priority. Case-insensitive; whitespace ignored; Provider aliases are accepted: `gemini` → `google`, and (Assumed) `aifiesta` / `mesh` → `meshapi` (Mesh API by Fiesta Labs, "AI Fiesta Agent Mesh"). Canonical provider ids are `groq`, `openrouter`, `anthropic`, `google`, `meshapi`, `nvidia`, `together`, `baseten`, and (Phase 10, search only) `tavily`. Unknown provider name → `400 invalid_provider_override`. Providers listed but without keys in the org are ignored. |

Body: standard OpenAI chat completion request. Fields forwarded: `model` (required, canonical or any provider-specific name), `messages`, `max_tokens`, `temperature`, `top_p`, `stop`, `stream`, `stream_options`, `tools`, `tool_choice`, `response_format`, `seed`, `user`. Unknown fields are ignored. Message `content` may be a string or an array of content parts. A text-only array is flattened to a string (parts joined with `\n`), so text requests reach providers exactly as before. **(Phase 6) Image input:** a `user` message may mix `{"type":"text","text":…}` and `{"type":"image_url","image_url":{"url":…,"detail"?:…}}` parts, where `url` is a base64 data URL (`data:image/<type>;base64,<data>`) or an `http(s)://` URL. The parts are kept in the caller's order and translated per provider (capabilities/provider-adapters.md › Phase 6). Rejected before routing with `400`: an image part in a non-`user` message, or any part type other than `text`/`image_url` (`unsupported_content`); a missing or malformed image URL (`invalid_image`). Audio, file and other part types remain out of scope.

Request body limit: **20 MiB** (Phase 6; was 10 MiB). Larger bodies get `413 request_too_large` before routing. 20 MiB holds about 14 MiB of image bytes after base64; Anthropic additionally caps each image at 5 MB and a request at 32 MB, and Cloud Run caps HTTP/1 request bodies at 32 MiB. Request bodies, including images, are never logged or stored.

Phase 1 forwards `tools`/`tool_choice`/`tool_calls`/`tool` messages unchanged to OpenAI-compatible providers (Groq, OpenRouter). Phase 2 translates them for Anthropic (native Messages API) and verifies them for Gemini and Mesh API, non-stream and stream (an OpenAI-SDK-style agent loop is a Phase 2 gate test).

**Success (non-streaming) — 200**

```json
{
  "id": "chatcmpl-…",
  "object": "chat.completion",
  "created": 1763640000,
  "model": "llama-3.3-70b",
  "choices": [{"index": 0, "message": {"role": "assistant", "content": "1, 2, 3"}, "finish_reason": "stop"}],
  "usage": {"prompt_tokens": 12, "completion_tokens": 7, "total_tokens": 19}
}
```

`model` is the canonical model name. Assumed: callers want the name they asked for; the provider-specific id is in `X-Router0-Model`.

Assistant tool calls are returned as `message.tool_calls` with `finish_reason: "tool_calls"`.

**Success (streaming) — 200, `Content-Type: text/event-stream`**

`data: {chat.completion.chunk}` lines in OpenAI format, ending with `data: [DONE]`. Chunk `model` = canonical name. When the caller sets `stream_options.include_usage`, the final chunk carries `usage`. router0 always asks the provider for usage so it can log tokens.

Failover in streaming happens only before the first chunk is written. If the upstream breaks after that, router0 writes one final `data: {"error":{"type":"upstream_error","code":"stream_interrupted","message":"…"}}` line followed by `data: [DONE]`, and logs the request as `error` with `error_code = stream_interrupted`.

**Response headers (success and error)**

| Header | Example |
|--------|---------|
| `X-Router0-Request-Id` | `r0-3f9c…` |
| `X-Router0-Canonical-Model` | `llama-3.3-70b` |
| `X-Router0-Provider` | `groq` (success only) |
| `X-Router0-Model` | `llama-3.3-70b-versatile` (success only) |
| `X-Router0-Key` | `groq-a` (key label; success only) |
| `X-Router0-Attempts` | `2` (attempted + skipped candidates) |
| `X-Router0-Latency-Ms` | `812` (non-streaming: total; streaming: time to first byte) |
| `Retry-After` | `12` (429 only) |
| `X-Router0-Alias` | `chain` (only when `model` named an org alias; success and error) |
| `X-Router0-Alias-Step` | `1` (alias requests, success only: 0-based index of the step that served, in the alias's definition order) |
| `X-Router0-Dropped-Params` | `temperature,top_p`, `tool_choice` (success only, when router0 removed request parameters the serving model rejects; see Model compatibility below) |

**Model compatibility (SMA-162).** Before each attempt router0 adapts the request to the candidate's model family (`internal/providers/compat.go`, rules keyed by the normalised provider model id, whichever provider serves it):

| Model family | Change |
|---|---|
| Claude Opus ≥ 4.7, Sonnet ≥ 5, Haiku ≥ 5, Fable, Mythos | `temperature` and `top_p` dropped (the API answers 400 "`temperature` is deprecated for this model"). Opus 4.6, Sonnet 4.6, Haiku 4.5 and older keep them. |
| Every Claude model | a `json_schema` `response_format` is rewritten for Claude structured outputs: `minimum`, `maximum`, `exclusiveMinimum`, `exclusiveMaximum`, `multipleOf`, `maxItems`, `uniqueItems`, `contains`, `minContains`, `maxContains`, `minProperties`, `maxProperties`, `patternProperties`, `propertyNames`, `not`, `minItems` other than 0/1 and unsupported string `format`s move into the field's `description` (e.g. `"(maximum: 1, minimum: 0)"`); `oneOf` becomes `anyOf`; every object gets `additionalProperties: false`. `minLength`, `maxLength`, `pattern`, `enum`, `const`, `anyOf`, `allOf`, `$ref`/`$defs` are kept (accepted). Property names are never touched. |
| OpenAI reasoning models (`gpt-5*`, `o1`/`o3`/`o4*`) | `stop` dropped ("Unsupported parameter: 'stop'"). |
| Claude Sonnet ≥ 5.5 (SMA-198) | a forced `tool_choice` (`"required"`, or an object naming a function) becomes `"auto"`; the tools are kept (the API answers 400 `tool_choice: type "tool" and "any" are not supported for this model`). The model usually calls the tool but may answer in text. |

Any other model that answers 400 with a message saying `tool_choice` is not supported is retried once, on the same key, with `tool_choice: "auto"` (SMA-198); the retry is one attempt in `router0.attempts`.

The caller's response body is unchanged; the dropped (or relaxed) parameters are reported in `X-Router0-Dropped-Params`.

For an alias request, `model` in the body and `X-Router0-Canonical-Model` are the serving step's canonical model, and on errors each `router0.attempts` entry also carries `alias_step` and `model`.

**Errors** (shape in architecture.md › Conventions; precedence in capabilities/error-classification.md)

| HTTP | `type` | `code` | When |
|------|--------|--------|------|
| 400 | `invalid_request_error` | `invalid_json`, `missing_model`, `unsupported_content`, `invalid_image`, `invalid_provider_override` | Request rejected before routing |
| 400 | `invalid_request_error` | `empty_message` (`param`: `messages`, or `messages[i].content`) | No messages, or a user message without content (empty or whitespace-only text and no image). Claude rejects these, so router0 refuses them for every model before routing; the request is logged (SMA-204). Assistant messages with tool calls and tool results may be empty. |
| 400 | `invalid_request_error` | `capability_not_supported` (`param: "model"`) | The request needs a capability (vision: an `image_url` part; tools: `tools`/`functions`; json: `response_format` `json_object`/`json_schema`) that the requested alias does not declare, or the alias is an embedding alias (use `POST /v1/embeddings`). No provider is called. Plain model names are never refused this way. |
| 413 | `invalid_request_error` | `request_too_large` | Body over 20 MiB; rejected before routing |
| 401 | `authentication_error` | `invalid_api_key` | Missing, unknown, or revoked service token |
| 404 | `invalid_request_error` | `model_not_found` (`param: "model"`) | No org provider (after header filter) offers the model, or every attempted provider answered "model not found". For an alias: no step has a candidate left (message names the alias, e.g. "No step of the alias 'x' has a model that supports vision.") A model that exists only as another kind says so ("The model 'x' is not a chat model (embedding models are served by POST /v1/embeddings).") |
| 402 | `insufficient_credits` | `insufficient_credits` | No candidate rate-limited, and at least one candidate out of credits / budget |
| 429 | `rate_limit_error` | `rate_limited` | At least one candidate rate-limited (attempted or in cooldown). `Retry-After` = soonest cooldown end, seconds, ≥ 1 |
| 400 | `invalid_request_error` | `upstream_rejected_request` | Every attempt was rejected as a bad request (provider 400/422); `message` carries the first provider's error message |
| 503 | `upstream_error` | `all_providers_failed` | Anything else (transient, auth, mixed) |

Example 429:

```http
HTTP/1.1 429 Too Many Requests
Retry-After: 12
X-Router0-Request-Id: r0-3f9c…

{"error":{"message":"All 3 keys serving 'llama-3.3-70b' are rate limited. Retry after 12s.","type":"rate_limit_error","param":null,"code":"rate_limited",
  "router0":{"request_id":"r0-3f9c…","attempts":[
    {"provider":"groq","key":"groq-a","outcome":"skipped","class":"rate_limit","retry_after_s":12},
    {"provider":"groq","key":"groq-b","outcome":"error","class":"rate_limit","retry_after_s":40},
    {"provider":"openrouter","key":"or-main","outcome":"error","class":"rate_limit","retry_after_s":60}]}}}
```

### `POST /v1/embeddings` — SMA-160

OpenAI-compatible embeddings, routed exactly like chat completions: the same service-token auth, `X-Router0-Providers` override, token budgets (`402 token_budget_exceeded`), model allowlists (`403 model_not_allowed`), provider priority, key order, cooldowns, failover (max attempts), error classes and precedence, request log, cost estimate and `X-Router0-*` response headers (`X-Router0-Latency-Ms` is the total). There is no streaming.

Body:

| Field | Required | Meaning |
|-------|----------|---------|
| `model` | yes | An **embedding** model (canonical name or provider-specific id, e.g. `mistral-embed` or `mistralai/mistral-embed`) or an embedding alias. `GET /v1/models` lists them with `router0.kind = "embedding"`. Vectors from different models are not comparable: prefer the provider-specific id, which always resolves to exactly that model. |
| `input` | yes | A non-empty string, an array of non-empty strings, an array of token ids, or an array of non-empty token-id arrays. At most 2048 items. Forwarded unchanged. |
| `dimensions` | no | Positive integer, forwarded; only models that support truncation honour it (others answer 400, `upstream_rejected_request`). |
| `encoding_format` | no | `float` (default) or `base64` (little-endian float32s, as OpenAI). router0 converts if a provider ignores it. |
| `user` | no | Forwarded. |

Other fields are ignored. Validation failures are `400 invalid_request_error` with code `invalid_parameter` and `param` = the field (`missing_model` for a missing model, `invalid_json`, `413 request_too_large` over 20 MiB), before routing and not logged (as for chat).

**Success — 200**

```json
{"object":"list","model":"mistral-embed",
 "data":[{"object":"embedding","index":0,"embedding":[0.0123,-0.0456,…]},
         {"object":"embedding","index":1,"embedding":[…]}],
 "usage":{"prompt_tokens":8,"total_tokens":8}}
```

`data` is in input order (`index` 0..n-1); `model` is the canonical model (for an alias, the serving step's model). A provider answer with a different number of vectors than inputs is treated as a transient failure and the plan moves on.

**Routing.** A plain name resolves with `kind = embedding` (`CatalogResolver.ResolveKind` / `ResolveModelKind`), on providers that have an embeddings adapter (`providers.Embedder`): today **Mesh API** (`POST {MESHAPI_BASE_URL}/embeddings`, OpenAI-compatible, `X-Mesh-Version` pinned). Providers without one are left out of the plan; a model offered only by them gets `404 model_not_found`. A chat model gets `404 model_not_found` ("The model 'x' is not an embedding model …"). An alias must be an embedding alias (`capabilities: ["embedding"]`); a chat alias gets `400 capability_not_supported` ("The alias 'x' is a chat alias; it cannot serve embeddings …"). Embedding aliases use their steps and strategy like chat aliases, including `X-Router0-Alias` / `X-Router0-Alias-Step`.

**Logging and cost.** One request-log row with `kind = 'embedding'`, `input_tokens` = `usage.prompt_tokens`, `output_tokens` = 0 and the cost estimate (provider-reported cost, else the catalog's input price, else the built-in table, else `unknown`), like chat.

### `POST /v1/search` — Phase 10

Web search. Not an OpenAI endpoint: the request and response follow the common search API format (Perplexity's Search API, which LiteLLM's gateway also uses for Tavily, Exa, Brave and others). Callers are therefore not tied to a provider; the adapters absorb the differences. The only router0 extension is `include_raw_content`, which adds `raw_content` to each result. Errors keep router0's format. Same service-token auth, `X-Router0-Providers` override, token budgets (`402 token_budget_exceeded`), key order, cooldowns, failover, error classes and precedence, request log and `X-Router0-*` response headers as embeddings (`X-Router0-Canonical-Model` is always `web-search`; `X-Router0-Model` is the provider's search mode, `search-basic` for Tavily). There is no `model` field, no alias and no streaming. Rules: capabilities/web-search.md.

Body:

| Field | Required | Meaning |
|-------|----------|---------|
| `query` | yes | Non-empty string (whitespace only is empty). The common format also allows an array; router0 does not: it is a 400 telling the caller to send one query. |
| `max_results` | no | Integer 1–20, default 10. Fewer may come back. |
| `country` | no | ISO 3166-1 alpha-2 code, e.g. `IN` (case-insensitive). Anything but two ASCII letters is a 400. Ranks results from that country higher; does not exclude others. A code the provider does not know is `400 upstream_rejected_request`; the message names the code. |
| `search_domain_filter` | no | Array of at most 200 strings of 1–253 characters. `example.com` includes a domain, `-example.com` excludes it; both may be mixed. `-` alone is a 400. |
| `search_after_date_filter`, `search_before_date_filter` | no | `MM/DD/YYYY`, by publish date. The before date may not be earlier than the after date. Results without a detectable date are **not** removed. |
| `search_recency_filter` | no | `day`, `week`, `month` or `year`. `hour`, which the common format allows, is a 400: no provider here supports it. Together with either date filter it is a 400. |
| `include_raw_content` | no | router0 extension. Boolean, default `false`. `true` adds each page's full text as `raw_content` (much larger responses). |

JSON `null` means "not given" for every field except `query`. These fields of the common format are not supported, and any value but `null` is a 400 naming the field, so that nothing is silently ignored: `max_tokens_per_page`, `search_type`, `search_language_filter`, `latitude`, `longitude`, `snapshot_as_of`, `last_updated_after_filter`, `last_updated_before_filter`, `display_server_time`. Unknown fields are ignored.

Validation failures are `400 invalid_request_error` / `invalid_parameter` with `param` = the field (`search_before_date_filter` for a reversed window, `search_recency_filter` for recency with a date filter), `400 invalid_json`, or `413 request_too_large` over 20 MiB; they come before routing and are not logged (as for embeddings).

**Success — 200**

```json
{"object":"search","id":"r0-3f9c…","results":[
  {"title":"Metro line opens","url":"https://example.com/metro","snippet":"The new line …",
   "date":"2026-12-28","raw_content":"Full page text …"},
  {"title":"Road works","url":"https://example.org/roads","snippet":"Work starts …",
   "date":null,"raw_content":null}]}
```

`id` is the router0 request id, the same as `X-Router0-Request-Id`. `results` is in the provider's order, most relevant first. No results is a success with an empty array. `date` is `YYYY-MM-DD` (UTC) or `null`; it is the provider's best estimate and can be the last-updated date, so callers must handle `null` and wrong dates. The common format's `last_updated` is left out, because router0 would have to guess it. `snippet` is a string, or `null` if the serving provider gives none (in the common format it is always a string). `raw_content` is present only when `include_raw_content` is `true`, and is `null` when the page text is unavailable. The serving provider is in the headers only.

**Errors:** as for chat, except that nothing refers to a model:

| HTTP | `type` | `code` | When |
|------|--------|--------|------|
| 404 | `invalid_request_error` | `search_not_configured` (`param`: null) | The org has no active key for a search provider ("Web search is not set up for this organization: an org owner/admin can add a Tavily key on the Provider Keys page."), or none among the providers in `X-Router0-Providers` (the message names the header) |
| 403 | `invalid_request_error` | `model_not_allowed` (`param`: null) | The token has a model allowlist without `web-search` ("This service token may not use web search. An org owner/admin can add \"web-search\" to its allowed models on the Tokens page.") |
| 402, 429, 400, 503 | as for chat | `insufficient_credits`, `rate_limited`, `upstream_rejected_request`, `all_providers_failed` | Every candidate failed; messages say `'web-search'`. `model_not_found` is never returned |

**Logging and cost.** One request-log row with `kind = 'search'`, `canonical_model = 'web-search'`, zero tokens and an estimated cost of $0.008 per Tavily credit (one per search; data.md › Cost Estimation). The query and the results are never stored or logged.

### `GET /v1/models` — Phase 1 (SMA-160: embedding models)

Lists the caller org's catalog, one entry per canonical model that router0 can serve and that is available on at least one provider the org has an active key for: **chat** models (`router0.kind = "chat"`) and, since SMA-160, **embedding** models on providers with an embeddings adapter (`router0.kind = "embedding"`). `?kind=chat` or `?kind=embedding` lists one kind (`400 invalid_kind` otherwise). Image, audio/TTS/music/transcription, computer-use/robotics/guard and similar models are never listed (model-catalog.md › Model kinds). A name that is both a chat and an embedding model is listed once, as chat.

```json
{"object":"list","data":[
  {"id":"llama-3.3-70b","object":"model","created":1763640000,"owned_by":"router0",
   "router0":{"kind":"chat","providers":[
     {"provider":"groq","provider_model_id":"llama-3.3-70b-versatile"},
     {"provider":"openrouter","provider_model_id":"meta-llama/llama-3.3-70b-instruct"}]}},
  {"id":"mistral-embed","object":"model","created":1763640000,"owned_by":"router0",
   "router0":{"kind":"embedding","providers":[{"provider":"meshapi","provider_model_id":"mistralai/mistral-embed"}]}}]}
```

Phase 2 adds org aliases as extra entries with `"router0":{"alias_of":"claude-sonnet-5-5"}`. Since SMA-129 an alias is listed when at least one of its steps is servable; `alias_of` is the first servable step's model, and `router0.alias` = `{"strategy","capabilities","steps":[{"provider"|null,"model","weight"}]}`. An alias's `router0.kind` is `embedding` for an embedding alias (its steps are matched against embedding models), else `chat`. With a token allowlist, an alias is listed when its name, or every one of its step models, is allowed.

---

## Authentication

The only way to sign in is **Sign in with Google via Zer0** (below). There is no email/password login, registration or invite: `POST /auth/login`, `POST /auth/register` and `POST /admin/invites` are removed (404). The `users`, `invites`, `orgs` and `org_members` tables and rows are kept.

### `POST /auth/refresh`, `POST /auth/logout`

`/auth/refresh` reads the `refresh_token` cookie set at sign-in and returns `{"access_token"}`; `/auth/logout` clears it. Access tokens carry an `org_id` claim. A JWT without `org_id` is accepted; middleware then loads the org from `org_members`.

### `GET /auth/me` — Phase 1 (changed)

`{"id","email","role","status","org":{"id","name","role"}}`

### Sign in with Google via Zer0 (Zer0 identity contract v1, part B)

Configured by `ROUTER0_ZER0_ISSUER`, `ROUTER0_ZER0_CLIENT_ID`, `ROUTER0_ZER0_CLIENT_SECRET`, `ROUTER0_ZER0_TENANT_ORGS` and the redirect URI (`ROUTER0_ZER0_REDIRECT_URL`, default `ROUTER0_PUBLIC_URL` + `/auth/zer0/callback`). All are required: the gateway refuses to start without them.

- `GET /auth/config` → `{"google_sign_in": bool}` (true in any running gateway; the login page shows the Google button when it is).
- `POST /auth/zer0/start` (no body) → `{"authorization_url","flow"}`. The URL is Zer0's `authorization_endpoint` (from discovery) with `response_type=code`, `client_id`, `redirect_uri`, `scope=openid email profile`, `state`, `nonce`, `code_challenge` (S256) and `tenant` when exactly one tenant is mapped. `flow` is opaque: state, nonce and PKCE verifier sealed with AES-GCM (key derived from `JWT_SECRET`), valid 10 minutes. The dashboard keeps it in `sessionStorage`. `404 zer0_disabled` when off; `502 zer0_unavailable` when discovery fails.
- `POST /auth/zer0/exchange` `{"code","state","flow"}` → 200 `{"access_token","refresh_token","user":{"id","email","role","status"},"org":{"id","name","role"}}` and the `refresh_token` cookie. Steps: open `flow`; `state` must match; redeem `code` at the `token_endpoint` (client_secret_basic, `redirect_uri`, `code_verifier`); verify the ID token (RS256 via JWKS, `iss`, `aud` = client id, `exp`/`iat` with 60 s skew, `nonce`, `email_verified` true); map `tenant` to its org (`orgs.zer0_tenant`; else the `ROUTER0_ZER0_TENANT_ORGS` org, now linked; else a new org named after the tenant); map roles (admin: owner, editor: admin, viewer: member, on every sign-in); find or create the user and make it a member of that org only (moved from any other org); issue router0's own session. Errors (`error.code`): 400 `missing_fields`, `invalid_flow`, `state_mismatch`; 502 `code_exchange_failed`; 401 `invalid_id_token`, `nonce_mismatch`; 403 `email_unverified`, `tenant_not_mapped` (the `ROUTER0_ZER0_TENANT_ORGS` org is missing or belongs to another tenant), `no_access`, `account_disabled`; 409 `identity_conflict` (the email is linked to another Zer0 `sub`).

User matching: `users.zer0_tenant` + `users.zer0_sub`, else the verified email (lower-cased), which is then linked; else a new user (platform role `user`; users have no password: the `password_hash` column was dropped in migration 30, SMA-176). Org role from the Zer0 router0 role, applied on every sign-in: `viewer` → `member`, `editor` → `admin`, `admin` → `admin`; an existing `owner` stays `owner`; no role → `no_access`.

The dashboard's callback page is `/auth/zer0/callback` (register `<dashboard URL>/auth/zer0/callback` at Zer0). It passes `code`, `state` and `flow` to a NextAuth credentials provider, which calls `/auth/zer0/exchange` server-side.

---

## Service Tokens — Phase 1

### `GET /api/tokens`

```json
{"tokens":[{"id":"…","name":"billing-worker","prefix":"r0-sk-7Hk2pQ9xLm3a","created_at":"…","created_by":"a@b.co","last_used_at":"…","revoked_at":null,"legacy":false}]}
```
Revoked tokens are included (sorted after live ones) so the log stays explainable.

### `POST /api/tokens` (owner/admin)

Body `{"name":"billing-worker"}` — 1–64 chars `[A-Za-z0-9._-]`. 201:
```json
{"id":"…","name":"billing-worker","token":"r0-sk-7Hk2pQ9xLm3aV8…","prefix":"r0-sk-7Hk2pQ9xLm3a","created_at":"…"}
```
`token` is returned only here. 409 `token_name_exists` if a live token has the name. 422 invalid name.

### `DELETE /api/tokens/{id}` (owner/admin)

Revokes (sets `revoked_at`, evicts the token from the in-process cache; other instances within 30 s). 204. Revoking an already-revoked token is 204 (idempotent). 404 for another org's token.

---

## Provider Keys — Phase 1 (org-scoped)

### `GET /api/providers`

Registered adapters, for the add-key form: `{"providers":[{"id":"groq","label":"Groq"},{"id":"openrouter","label":"OpenRouter"},{"id":"google","label":"Gemini"},{"id":"meshapi","label":"Mesh API"},…]}`. Labels come from a static map in `handlers/keys.go`. An unknown id falls back to the id itself. Phase 10 adds `{"id":"tavily","label":"Tavily (web search)"}`.

### `GET /api/keys`

```json
{"keys":[{"id":"…","provider":"groq","label":"groq-a","key_hint":"gsk_ab12…","position":0,
  "status":"active","last_tested_at":"…","last_test_result":"ok",
  "state":{"blocked":true,"reason":"rate_limited","retry_after_s":9,"models":["llama-3.3-70b-versatile"]},
  "created_at":"…"}]}
```
`state` is read from `provider_key_state` via keystate. Sorted by provider priority, then `position`.

### `POST /api/keys` (owner/admin)

Body `{"provider":"groq","key":"gsk_…","label":"groq-a"}` (`model_id` still accepted for baseten). Valid providers: every registered adapter (`groq`, `openrouter`, `google`, `nvidia`, `together`, `baseten`; Phase 2 adds `anthropic`, `meshapi`; Phase 10 adds `tavily`; aliases `gemini`, `aifiesta`, `mesh` are accepted and normalised to `google` / `meshapi` (Assumed)). 201 returns the key record (no secret). Side effects: appended at the end of the provider's key order; provider appended to the org priority if new; catalog discovery for (org, provider) is triggered asynchronously. 409 duplicate label; 422 missing fields / invalid provider.

### `DELETE /api/keys/{id}` (owner/admin) — 204, sets `status='disabled'`.

### `POST /api/keys/{id}/test` (owner/admin)

Calls the adapter's `ListModels` with the key (no tokens spent). 200 `{"status":"ok","latency_ms":143,"model_count":21}` or `{"status":"error","class":"auth","message":"…"}`. On `ok`, sets `status='active'` (re-enables a key in `error`) and refreshes the catalog for that provider. A search-only provider (Tavily, Phase 10) lists no models: `ok` comes with `model_count: 0` and no catalog refresh follows. Tavily allows 10 such checks per 10 minutes; beyond that the test reports class `rate_limit` and the key stays as it was.

### `PATCH /api/keys/{id}` (owner/admin) — Phase 3

Body `{"label":"…","monthly_budget_usd":50}` (`null` clears budget).

### `POST /api/keys/{id}/reset-state` (owner/admin) — Phase 3

Deletes the key's `provider_key_state` rows (cooldown/credits/budget) and evicts the key-state cache. 204.

### `PATCH /api/tokens/{id}` (owner/admin) — Phase 4

Phase 5 adds `allowed_models`: an array of up to 200 model or alias names (canonicalised and de-duplicated; empty is 422 `invalid_allowed_models`), or `null` for every model. Either field may be sent alone. A request for a model the token may not use is `403` `invalid_request_error` / `model_not_allowed` with `param: "model"`; `/v1/models` lists only allowed models. The name `web-search` allows `POST /v1/search` (Phase 10).

Body `{"monthly_budget_usd": 25}` (`null` clears it; 0 pauses the token; otherwise at least 0.0001). Live tokens of the caller's org only (404 otherwise). 200 with the token as listed by `GET /api/tokens` (never the secret). `GET /api/tokens` entries gain `monthly_budget_usd` and `month_spend_usd` (estimated, current UTC month). Over budget, `/v1/chat/completions` (and `/v1/embeddings`, `/v1/search`) answers `402` with `error.type = "insufficient_credits"`, `error.code = "token_budget_exceeded"` and no attempts, before any provider is called.

### `POST /api/keys/poll-balances` (owner/admin) — Phase 3

Polls the balances of the org's active OpenRouter keys now (same code as the background poll). 200 `{"polled": n}`.

`GET /api/keys` entries gain (Phase 3) `monthly_budget_usd` (number|null), `month_spend_usd` (estimated, current UTC month) and `balance` `{supported, status: ok|exhausted|error|unsupported|pending, remaining_usd, limit_usd, usage_usd, polled_at}`. A key over its budget reports `state.reason = "budget_exhausted"`. `PATCH` validation: `monthly_budget_usd` is 0, at least 0.0001, or null (422 `invalid_budget`); unknown fields are 422 `unknown_field`.

---

## Routing Priority — Phase 1

### `GET /api/routing/priority`

```json
{"providers":[
  {"provider":"groq","position":0,"keys":[{"id":"k1","label":"groq-a","position":0},{"id":"k2","label":"groq-b","position":1}]},
  {"provider":"openrouter","position":1,"keys":[{"id":"k3","label":"or-main","position":0}]}]}
```
Only providers with at least one non-disabled key are listed.

### `PUT /api/routing/priority` (owner/admin)

Body:
```json
{"providers":["openrouter","groq"],"key_order":{"groq":["k2","k1"]}}
```
- `providers` must be a permutation of the providers returned by GET (422 `invalid_priority` otherwise).
- `key_order` is optional per provider; when present it must be a permutation of that provider's non-disabled key ids (422 `invalid_key_order`).
- Applied in one transaction. 200 returns the GET body.

---

## Catalog

### `GET /api/catalog` — Phase 1 API, Phase 2 page

```json
{"models":[{"canonical":"llama-3.3-70b","kind":"chat","providers":[
   {"provider":"groq","provider_model_id":"llama-3.3-70b-versatile","source":"discovered","available":true,"last_seen_at":"…"},
   {"provider":"openrouter","provider_model_id":"meta-llama/llama-3.3-70b-instruct","source":"discovered","available":true,"last_seen_at":"…"}]}],
 "refreshes":[{"provider":"groq","last_refreshed_at":"…","last_status":"ok","model_count":21}],
 "aliases":[]}
```
Query `?q=llama` filters canonical names by substring; (P2) `?kind=chat|image|audio|embedding|other` filters by model kind (default: all kinds, so the dashboard can show and filter them; `/v1/models` lists only the servable kinds, chat and embedding). `kind` is one of those five values.

### `POST /api/catalog/refresh` (owner/admin) — Phase 1

Body optional `{"provider":"groq"}`; default all providers with keys. Runs discovery synchronously (30 s cap) with the provider's first active key. 200 returns `refreshes`. If a refresh is already running (in-process mutex) that provider is reported with `"last_status":"in_progress"`.

### Aliases — Phase 2, multi-step since SMA-129

Reads for any org member; writes owner/admin (`403 org_role_required` for members). Rules: model-catalog.md › Aliases.

Alias object:

```json
{"alias":"chain","description":"support chat","capabilities":["chat","tools"],"strategy":"ordered",
 "steps":[{"provider":"meshapi","model":"claude-haiku-5-5","weight":1},
          {"provider":null,"model":"claude-haiku-4-5","weight":1}],
 "canonical_model":"claude-haiku-5-5","created_at":"…","updated_at":"…"}
```

`provider: null` = any provider in the org's order. `canonical_model` is the first step's model (kept for older clients).

An alias is a **chat alias** (capabilities from `chat`, `vision`, `tools`, `json`; `chat` is always added) or, since SMA-160, an **embedding alias** (`capabilities: ["embedding"]`, served by `POST /v1/embeddings`). `embedding` cannot be combined with the others (`422 invalid_capabilities`). A chat alias's steps must be chat models and an embedding alias's steps embedding models on a provider router0 can call for embeddings (`422 model_not_offered` naming the kind, e.g. "… (\"llama-3.3-70b\" is not an embedding model; …)"; a pinned provider without an embeddings adapter is `422 capability_not_supported`). An alias name may not equal a chat or an embedding model (`alias_shadows_model`), nor `web-search`, which is reserved for `POST /v1/search` (`alias_reserved`, Phase 10).

- `GET /api/aliases` → `{"aliases":[alias…]}` ordered by name.
- `GET /api/aliases/{alias}` → alias, or 404 `alias_not_found`.
- `POST /api/aliases` (owner/admin) body `{"alias","description"?,"capabilities"?,"strategy"?,"steps":[{"provider"?,"model","weight"?}]}` → 201 alias plus `"warnings":[…]`. Defaults: capabilities `["chat"]`, strategy `ordered`, weight 1. The legacy body `{"alias","canonical_model"}` (no `steps`) still creates a single any-provider step; its target need not exist yet.
- `PUT /api/aliases/{alias}` (owner/admin): full replace of description, capabilities, strategy and steps; same body (an `alias` field, if sent, must match the path: aliases cannot be renamed) → 200 alias plus `warnings`; 404 if absent.
- `DELETE /api/aliases/{alias}` (owner/admin) → 204; 404 if absent.

Errors: `400 invalid_body`; `409 alias_conflict`; `422` with code `invalid_alias`, `alias_shadows_model`, `alias_reserved`, `invalid_description`, `invalid_capabilities`, `invalid_strategy`, `invalid_steps`, `unknown_provider`, `provider_not_configured`, `model_not_offered`, `duplicate_step`, `invalid_weight`, `capability_not_supported` (a step's model is "no" for a declared capability). `warnings` are plain sentences naming the step (`steps[1]: … support for vision is unknown; …`).

### `GET /api/catalog/providers` — SMA-129

The alias editor's pickers: every provider with an active key in the org (except search-only ones, Phase 10), with its chat models and (SMA-160) its embedding models when router0 can call the provider for embeddings (one per kind and canonical model; `kind` = `chat` | `embedding`, chat first) and their capability flags (`true`, `false`, `null` = unknown), plus the strategies and capabilities an alias can use.

```json
{"providers":[{"provider":"meshapi","models":[
   {"kind":"chat","model":"claude-haiku-5-5","provider_model_id":"anthropic/claude-haiku-5.5","available":true,
    "capabilities":{"vision":true,"tools":true,"json":null}},
   {"kind":"embedding","model":"mistral-embed","provider_model_id":"mistralai/mistral-embed","available":true,
    "capabilities":{"vision":null,"tools":null,"json":null}}]}],
 "strategies":["ordered","round_robin","weighted"],
 "capabilities":["chat","vision","tools","json","embedding"]}
```

---

## Request Log — Phase 1

### `GET /api/requests`

Query: `limit` (default 50, max 200), `before` (RFC3339 cursor on `created_at`), `status` (`success|error`), `kind` (`chat|embedding|search`, SMA-160, search: Phase 10), `model` (canonical), `alias` (SMA-129), `token_id`.

Each request has `kind`: `chat` (`/v1/chat/completions`), `embedding` (`/v1/embeddings`) or `search` (`/v1/search`).

Each request has `alias` (the requested alias, `null` for a plain model) and `alias_step` (the step that served it, `null` if none); each trail entry of an alias request has `alias_step`.

```json
{"requests":[{"request_id":"r0-3f9c…","created_at":"…","token_name":"billing-worker",
  "canonical_model":"llama-3.3-70b","provider":"groq","provider_model_id":"llama-3.3-70b-versatile","key_label":"groq-b",
  "status":"success","http_status":200,"error_code":null,"stream":true,
  "latency_ms":812,"input_tokens":12,"output_tokens":7,"estimated_cost_usd":0.0000126,"attempt_count":2,
  "trail":[
    {"order":0,"provider":"groq","key_label":"groq-a","outcome":"error","class":"rate_limit","http_status":429,
     "error_code":"rate_limit_exceeded","error_message":"Rate limit reached for model …","latency_ms":95},
    {"order":1,"provider":"groq","key_label":"groq-b","outcome":"success","latency_ms":717}]}],
 "next_before":"…"}
```

Failed trail entries carry `error_code` (the provider's structured code) and `error_message` (the provider's message, secrets redacted, ≤ 500 bytes; SMA-162) when the provider sent them.

Each request also has `cost_source` (`provider` | `catalog` | `table` | `unknown` = unpriced, `null` = nothing to price; data.md › Cost Estimation) and `ttft_ms` (streamed requests: ms to the first token, else `null`) (SMA-159).

### `GET /api/requests/{request_id}` — same object for one request; 404 for another org's request.

### `GET /api/costs` — existing endpoint, now grouped by org (provider, canonical model, key label) over the last 30 days. It also returns `by_token`: one row per service token (`token_id`, `token_name`, `revoked`, `request_count`, `error_count`, `estimated_cost_usd`), most expensive first.

Each `costs` row also has `unpriced_requests` (requests with tokens but no known price; their cost is missing from `estimated_cost_usd`).

## Analytics — SMA-159 (any org member; read only)

Same queries as the MCP usage, reliability and latency tools (`internal/analytics`). Window: `range` = `24h` | `7d` (default) | `30d`, or `from` (+ optional `to`; RFC 3339 or `YYYY-MM-DD`, a date-only `to` includes that day; max 92 days). Filters: `token_id`, `model` (canonical), `provider` (serving provider; the attempt's provider for attempt lists), `alias`, `kind` (`chat` | `embedding` | `search`, SMA-160, search: Phase 10). Buckets are UTC hours for spans up to 48 h, else days. Cost counts successful requests; `unpriced_requests` counts requests with tokens but no price (missing, not $0). 400 `invalid_parameter` for a bad window or filter.

A **stats** object: `key` (group rows), `requests`, `errors`, `error_rate`, `input_tokens`, `output_tokens`, `estimated_cost_usd`, `unpriced_requests`, `failover_requests` (`attempt_count > 1`), `recovered_by_failover`, `latency_ms` {`p50`, `p95`} (successful requests), `ttft_ms` {`p50`, `p95`} (successful streamed requests), `streamed_requests`.

### `GET /api/analytics`

Query: window, filters, `group_by` (`token` | `model` | `provider` | `alias` | `kind`; default `model`) for `series_by_group`.

```json
{"range":"7d","from":"…","to":"…","bucket":"day","group_by":"token","filters":{},
 "totals":{stats}, "month":{"month":"2026-12","spend_usd":12.3,"projected_usd":61.9,"days_elapsed":6.2,"days_in_month":31,"unpriced_requests":0,"method":"…"},
 "series":[{"start":"…","requests":…,"errors":…,"input_tokens":…,"output_tokens":…,"estimated_cost_usd":…,"unpriced_requests":…,"failover_requests":…}],
 "series_by_group":[{"start":"…","key":"sales0-2026-12", …}],
 "breakdown":{"token":[stats],"model":[stats],"provider":[stats],"alias":[stats],"kind":[stats]},
 "latency":[stats keyed "<model> @ <provider>"],
 "failures":[{"provider":"anthropic","model":"claude-haiku-5-5","outcome":"error","error_type":"rate_limit","http_status":429,"provider_error_code":"rate_limit_error","error_message":"Number of request tokens has exceeded your per-minute rate limit …","count":3,"requests":3,"recovered":3,"last_at":"…"}],
 "final_errors":[{"error_code":"rate_limited","http_status":429,"count":1}],
 "error_causes":[{"key":"c1","error_code":"upstream_rejected_request","http_status":400,"model":"claude-sonnet-5-5","agent":"sales0-2026-12","provider":"meshapi","provider_error_code":"invalid_request","error_message":"The model returned the following errors: tool_choice: …","count":13,"share":0.62,"rate_contribution":0.0017,"last_at":"…"}],
 "error_series_by_cause":[{"start":"…","key":"c1","errors":4}],
 "recent_failovers":[request (as /api/requests, with trail)],
 "options":{"tokens":[{"id":"…","name":"…","revoked":false}],"models":[],"providers":[],"aliases":[]}}
```

`series` is zero-filled; `series_by_group` has non-empty buckets only. `month` ignores the window: month-to-date spend and a straight-line month-end projection (spend ÷ days elapsed, at least 1, × days in month). `breakdown` lists at most 50 rows per group, most expensive first; `options` are the values seen in the window. `error_causes` (SMA-198) groups failed requests by router0 error code and status, model, agent (`agent` = service token name, SMA-204), and the last failed attempt's provider, provider error code and message (words containing a digit are masked when grouping, so ids do not split a cause; `error_message` is the most recent one, sanitised; `null` for requests refused before any provider was called). The 8 most frequent causes are listed, most frequent first, keyed `c1`…; the rest merge into `"key":"other"`. `share` is the cause's fraction of failed requests and `rate_contribution` its fraction of all requests in the window, so the contributions sum to `totals.error_rate`. `error_series_by_cause` counts each cause's failed requests per bucket (non-empty buckets only).

### `GET /api/analytics/agents/{token_id}`

One service token (404 for another org's token): window and filters as above, plus `token` {`id`, `name`, `revoked`, `monthly_budget_usd`, `month_spend_usd`}, `totals`, `month`, `series`, `series_by_model`, `models` (stats per "model @ provider"), `final_errors`, `failures`, `slowest` (10 slowest successful requests), `recent_failed` (10 most recent errors).

`GET /api/pool` and `GET /api/attempts` are removed in Phase 1 (the trail is embedded in `/api/requests`).

---

## Admin (platform) — existing, adjusted in Phase 1

| Method | Path | Change |
|--------|------|--------|
| `POST` | `/admin/invites` | Removed: access comes from Zer0 roles (Sign in with Google via Zer0) |
| `GET` | `/admin/users` | Each user gains `org: {id, name, role}` |
| `GET` | `/admin/orgs` | New: list orgs with member, token, key counts |
| `GET`/`POST` | `/admin/provider-keys`, `/admin/models`, `/admin/discovery`, `/admin/perf-test` | Unchanged (legacy global discovery) |
| `POST` | `/admin/pool/reset`, `GET /admin/pool/{user_id}` | Removed in Phase 1 (pools no longer exist) |

## MCP (for Zer0) — served by `router0-gateway`

`POST /mcp`: MCP over Streamable HTTP, stateless, JSON responses only (no SSE, no session id), JSON-RPC 2.0: `initialize` (echoes the client's `protocolVersion` if `2025-06-18` or `2025-03-26`, else `2025-06-18`), `notifications/initialized` (202), `ping`, `tools/list`, `tools/call`. No batches. `GET /mcp` answers 405. Reference contract: tools0 `spec/mcp.md`.

**Auth:** `Authorization: Bearer <ROUTER0_MCP_TOKEN>` (comma-separated list allowed; compared in constant time). Separate from `r0-sk-…` service tokens. Unset or empty = endpoint disabled, every call 401 with a JSON-RPC error body. The token is bound to one org by `ROUTER0_MCP_ORG` (org UUID; required when a token is set, otherwise the endpoint stays disabled), so no argument can name another org.

Every read tool has `annotations.readOnlyHint: true` and an `inputSchema`; results carry `structuredContent` plus the same JSON as text. Bad arguments and backend failures are `isError: true` results. No tool returns provider keys, key ids or token hashes; read tools show service tokens by name only, and only `create_service_token` returns a token value. Read tools do not declare Zer0's injected `audience`, `conversation` and `asker_slack_id` (router0 data is org-level, not per-asker); write tools declare `asker_slack_id`, and `create_service_token` also declares `audience` and `conversation`. Write tools are listed below.

**Caller identity (Zer0 identity contract v1, part A):** Zer0 also sends `X-Zer0-Identity: <JWT>`. On `tools/call` router0 verifies it: RS256 with a key from `{ROUTER0_ZER0_ISSUER}` discovery/JWKS (cached ≤ 1 h, one refetch on an unknown `kid`), `iss`, `aud` = `router0`, `exp`/`iat` (60 s skew, `exp - iat` ≤ 300 s), `typ` = `zer0-identity`. The `tenant` claim must map (`ROUTER0_ZER0_TENANT_ORGS`) to `ROUTER0_MCP_ORG`. Read tools need role `viewer` or higher; write tools need `admin` (refused for `viewer`/`editor` with "Changing router0 settings needs the router0 role admin in Zer0 (you have editor). Ask a Zer0 admin."). A write whose `asker_slack_id` differs from the identity's `slack_user_id` claim is refused. A refusal is a normal result with `isError: true` and a plain reason (for example "You don't have access to router0. Ask a Zer0 admin."), never a JSON-RPC error. A call without the header is refused ("This router0 call carries no Zer0 identity…"). `tools/list` is not filtered. Logs carry `sub`, `tenant`, tool and decision, never the token.

**Dashboard links:** when the optional env var `ROUTER0_PUBLIC_URL` (router0's public base URL, the dashboard: absolute `http(s)`, no query or fragment) is set, every result has `url`, the absolute link to the matching dashboard page, and every item that has its own page carries `url` too (service-token groups of `get_usage` and `get_latency` with `group_by=token`: `/dashboard/analytics/agents/<token id>`). Unset or invalid: `url` is omitted.

**Lists** (smallTech agent standard, SMA-121): list tools take `limit` (default 20, at most 50) and every result has `total` (all matches, before the limit) and `truncated` (`true` when more matched than were returned). Documented exception: `list_models` (`limit` default 50, at most 200: there are hundreds of models). `get_reliability` holds several lists, so its `total` is an object with each list's full row count.

**Time window** (`get_usage`, `get_usage_timeseries`, `get_reliability`, `get_latency`): either `period` (`today`, `yesterday`, `7d`, `30d`, `this_month`, `last_month`; `today`/`yesterday` are UTC days) or a custom range `from` + optional `to` (UTC; `YYYY-MM-DD` or RFC 3339). Not both. A date-only `to` includes that whole day, an RFC 3339 `to` is exclusive, the default and upper bound is now. `from` must be in the past and before `to`; the range is at most 92 days. Results echo the resolved `from`/`to` and `period` (`custom` for a range).

**Filters** (`get_usage`, `get_usage_timeseries`, `get_reliability`, `get_latency`): `token?` (service-token name: the exact name, or every token named `<token>-…`, so `sales0` matches `sales0-2026-12`; the result lists `matched_tokens`), `model?` (exact canonical model), `provider?` (`mesh`/`aifiesta` normalise to `meshapi`, `gemini` to `google`; for `get_reliability`'s attempt lists it filters the attempt's provider), `alias?`, `kind?` (`chat` | `embedding` | `search`: chat completions, embeddings or web search requests, SMA-160, search: Phase 10); each at most 200 characters; echoed in `filters`. The usage, reliability and latency tools run the dashboard Analytics page's queries (`internal/analytics`), and their `url` is `/dashboard/analytics`. Usage rows and totals carry `unpriced_requests` (requests with tokens but no known price; their cost is missing, not zero), and cost counts successful requests.

| Tool | Arguments | Result | `url` page |
|---|---|---|---|
| `list_models` | `query?`, `kind?` (`chat` \| `embedding`; default both), `limit?` (1–200, default 50; the documented exception) | `models` [`id`, `kind` (`chat` \| `embedding`), `providers`, `alias_of?`, and for aliases `strategy`, `capabilities`, `steps` [`provider` (`any` = org order), `model`, `weight`]], `total`, `truncated` | `/dashboard/catalog` |
| `list_providers` | `limit?` (1–50, default 20) | `providers` [`provider`, `keys`, `active_keys`, `month_spend_usd`], `month`, `total`, `truncated` | `/dashboard/keys` |
| `get_credits` | `limit?` (1–50, default 20) | `keys` [`provider`, `label`, `status`, `month_spend_usd`, `monthly_budget_usd`, `balance_status`, `remaining_usd`, `limit_usd`, `balance_polled_at`, `runout_estimate`] (`total`, `truncated`; only OpenRouter has live balances), `runout_method` | `/dashboard/keys` |
| `get_usage` | time window (default `30d`), filters, `group_by?` (`model` default, `token` = service-token name, `provider`, `alias`, `kind`), `limit?` (1–50, default 20) | `groups` [`key`, `requests`, `errors`, `input_tokens`, `output_tokens`, `estimated_cost_usd`, `unpriced_requests`, `url?` (token groups)] by cost desc, `totals` (sums over all matching requests), `total` (groups that matched), `truncated`, `filters`, `from`, `to`, `matched_tokens?`; with `group_by=token` or a `token` filter also `tokens_url` (`/dashboard/tokens`) | `/dashboard/analytics` |
| `get_usage_timeseries` | time window (default `30d`), filters, `bucket?` (`auto` default, `hour`, `day`) | `bucket`, `buckets` [`start`, `requests`, `errors`, `input_tokens`, `output_tokens`, `estimated_cost_usd`, `unpriced_requests`] oldest first, zero-filled, `totals`, `total` (number of buckets), `truncated` (always `false`), `filters`, `from`, `to` | `/dashboard/analytics` |
| `get_reliability` | time window (default `7d`), filters, `limit?` (1–50 rows per list, default 20) | `summary`, `final_errors`, `providers`, `attempt_failures`, `models`, `attempt_details`, `total` {`final_errors`, `providers`, `attempt_failures`, `models`, `attempt_details`}, `truncated`, `filters`, `from`, `to`, `requests_url` (`/dashboard/requests`) (below) | `/dashboard/analytics` |
| `get_latency` | time window (default `7d`), filters, `group_by?` (`model_provider` default, `model`, `provider`, `token`, `alias`), `limit?` (1–50, default 20) | `rows` [`key`, `requests`, `errors`, `streamed_requests`, `latency_ms` {`p50`, `p95`}, `ttft_ms` {`p50`, `p95`}, `url?` (token rows)] slowest p95 first, `total`, `truncated`, `filters`, `from`, `to` | `/dashboard/analytics` |

`get_usage_timeseries` buckets are UTC. `auto` is hourly for ranges up to 48 hours, else daily. `hour` is refused for ranges over 7 days, so a result has at most 169 hourly or 93 daily buckets.

`get_reliability` reads only what the request log stores:

- `summary`: `requests`, `errors`, `error_rate`, `failover_requests` (requests whose log shows more than one provider key tried or skipped, `attempt_count > 1`), `recovered_by_failover` (of those, succeeded), `failed_after_failover`, `success_latency_ms` {`p50`, `p90`, `p95`, `p99`} (end-to-end latency of successful requests; `null` without any).
- `final_errors` [`error_code`, `http_status`, `count`]: what callers received.
- `providers` [`provider`, `attempts_ok`, `attempts_error`, `attempts_skipped`, `success_latency_ms`]: per upstream attempt (`request_attempts`), latency of successful attempts.
- `attempt_failures` [`provider`, `outcome` (`error` or `skipped`), `error_type`, `count`]: `error_type` is the error class (`rate_limit`, `insufficient_credits`, `auth`, `model_unavailable`, `bad_request`, `transient`) for errors and the skip reason (`rate_limited`, `credits_exhausted`, `budget_exhausted`, …) for skipped keys.

- `models` [`model` ("<canonical model> @ <provider>"; provider `none` = nothing could serve it), `requests`, `errors`, `error_rate`]: requests that ended in an error, most errors first (answers "which model failed most").
- `attempt_details` [`provider`, `model` (provider model id), `outcome`, `error_type`, `http_status`, `provider_error_code`, `error_message` (the provider's message on the group's latest attempt that stored one), `count`, `requests`, `recovered`, `last_at`]: failed and skipped attempts in detail, with how many of the affected requests a later attempt still served.

`get_latency`: `latency_ms` is end-to-end latency of successful requests (request received to last byte); `ttft_ms` is time to the first upstream chunk of successful streamed requests (`null` without any). Both are p50/p95 over the window.

Not available because it is not stored: error message text and provider error bodies, per-attempt cost, and requests the recorder dropped. Time to first token is recorded from SMA-159 on (older rows have none).

`get_credits.runout_estimate` is an estimate, `null` unless the key has a polled balance (`remaining_usd`, last poll not `error`) and spend in the last 7 days: {`estimate: true`, `burn_usd_per_day`, `basis_days`, `days_left`, `runout_date`}. Method (also returned as `runout_method`): `burn_usd_per_day` = estimated cost of the key's successful requests in the last 7 days ÷ days covered (`basis_days`: 7, or the time since the key's first request in that window, minimum 1); `days_left` = `remaining_usd` ÷ `burn_usd_per_day`, counted from `balance_polled_at`, capped at 3650. It assumes a constant rate and ignores top-ups and spend outside router0. There is no balance history, so the burn rate comes from the request log, not from balance deltas.

Costs are router0's estimates from the request log, not provider invoices.

### MCP write tools (Zer0 admins)

Org-admin changes, made through the same repositories as the dashboard API (`/api/tokens`, `/api/keys`, `/api/routing/priority`, `/api/aliases`), so validation and cache eviction match. Annotations carry no `readOnlyHint` (`destructiveHint` true for revoke and key status), so Zer0 shows the person a Confirm/Cancel card and calls the tool only after Confirm. Each needs Zer0 role `admin`. Every result has `changed` (one sentence: what changed, before -> after) plus `url` (dashboard page). Every success logs one `mcp: audit write` line with `tool`, `org_id`, `sub`, `tenant`, `asker_slack_id` and the ids involved (token id/name, key id/provider, alias); never token values. Users linked to the caller's Zer0 identity (`users.zer0_tenant`/`zer0_sub`) are recorded as `created_by`/`revoked_by` where the tables have one.

| Tool | Arguments | Result | `url` page |
|---|---|---|---|
| `create_service_token` | `name` (1–64 of `[A-Za-z0-9._-]`, unique among live tokens), injected `asker_slack_id`, `audience`, `conversation` | `token` {`id`, `name`, `prefix`, `monthly_budget_usd`, `revoked`}, `token_value` (shown once), `note` | `/dashboard/tokens` |
| `revoke_service_token` | `token` (live token name, or id), `asker_slack_id` | `token`, `already_revoked` | `/dashboard/tokens` |
| `set_monthly_budget` | `target` (`token` \| `provider_key`), `name` (token name/id or key label), `provider?` (to pick between keys with the same label), `monthly_budget_usd` (0–99999999.9999, rounded to 4 decimals) or `remove_budget: true`, `asker_slack_id` | `before`, `after` (token, or key {`provider`, `label`, `status`, `monthly_budget_usd`}) | `/dashboard/tokens` or `/dashboard/keys` |
| `set_provider_priority` | `providers?` (providers to move to the front, in order; the rest keep their order), `key_order?` {provider: [key labels to move to the front]}, at least one, `asker_slack_id` | `before`, `after` [{`provider`, `keys` (labels in order)}] | `/dashboard/routing` |
| `set_provider_key_status` | `key` (label), `provider?`, `action` (`enable` \| `disable`), `asker_slack_id` | `before`, `after` (key) | `/dashboard/keys` |
| `set_model_alias` | `alias`, `model`, `asker_slack_id` | `alias` {`alias`, `model`}, `previous_model?` | `/dashboard/aliases` |

- `create_service_token` creates the token only when the reply is private to the asker: `conversation.is_dm` is true and `audience.members` is exactly the asker (`slack_user_id` = `asker_slack_id`, and = the identity's `slack_user_id` claim when present). Otherwise (channel, group DM, missing or unclear audience) nothing is created and the result is `isError` with "… Ask in a DM with Zer0; nothing was created."
- `revoke_service_token` evicts the verifier's cache, so the token fails with 401 at once. Revoking a revoked token (by id) is a no-op reported as `already_revoked: true`.
- `set_monthly_budget` evicts the token's budget cache or the key's state cache, so the new budget applies to the next request. `0` blocks all spend.
- `set_provider_key_status`: `enable` sets a key in status `error` back to `active` and clears its cooldowns and credits-exhausted mark (as "Reset state" on the dashboard); a key over budget stays blocked. `disable` is the dashboard's Delete: the key leaves routing for good and cannot be enabled again (add it again on the dashboard).
- `set_model_alias` adds an alias or repoints an existing one (the dashboard's POST `/api/aliases` still refuses an existing alias). Same rules: alias 1–64 of `a-z0-9._:-`, not a catalog model name or `web-search`, target canonicalised and not itself an alias. It writes a single any-provider step (capabilities: chat plus what the target is known to support, or `["embedding"]` when the target is only an embedding model; a repointed alias keeps its description and capabilities unless the target is of the other kind, chat vs embedding, when it takes the new target's). An alias with several steps is refused with "… routes through several steps; change it on the Aliases page …".

## Operational

- `GET /health` (also `/healthz` and `/`), public → `{"status":"ok","version":"3f2c1a9","db":"ok"}`; 503 with `"status":"error","db":"error"` when Postgres is unreachable. `version` is the deployed commit (short SHA) from `ROUTER0_VERSION`, set by the deploy; `dev` when unset (smallTech agent standard, SMA-176).
- `GET /metrics` (platform admin JWT; it shows spend and traffic across every org) → Prometheus; metric names in capabilities/observability.md.
