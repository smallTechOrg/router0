# Capability: Web Search

Phase 10: `POST /v1/search` served by Tavily. Phase 11: Claude web search as the second provider. The HTTP contract (fields, response, errors) is in api.md › `POST /v1/search`; this file holds the rules behind it.

## What It Does

A backend service sends a search query with its service token and gets a provider-neutral list of web results. It does not know, or need to know, which search provider answered. First caller: the #local backend (city news in India), which filters the results itself.

## Inputs

| Input | Type | Source | Required |
|-------|------|--------|----------|
| Search request | JSON (api.md › `POST /v1/search`) | Request body | Yes (`query`) |
| `auth.Principal` (org, token) | — | Service-token middleware | Yes |
| `X-Router0-Providers` | comma list | Request header | No |
| Active keys of search providers, by position | `[]*keys.ProviderKey` | `keys.Repository.ActiveByOrgProvider` | Yes (at least one) |

## Outputs

| Output | Type | Destination |
|--------|------|-------------|
| Result list | JSON | Caller |
| `X-Router0-*` headers | headers | Caller |
| One request-log row (`kind = 'search'`) and one attempt row per candidate | rows | PostgreSQL (data.md › Web search) |
| Key and token month-to-date spend | micro-USD | PostgreSQL |

## External Calls

| System | Operation | On Failure |
|--------|-----------|------------|
| Tavily | `POST {TAVILY_BASE_URL}/search` | Classify (error-classification.md › Provider overrides), mark the key, next candidate |
| Tavily | `GET {TAVILY_BASE_URL}/usage` (key check; costs no credits; limited to 10 calls per 10 minutes) | 401 marks the key `error`; anything else is reported by the key test and changes nothing |
| PostgreSQL | keys, key state, token policy, request log | As for chat (routing-engine.md › External Calls) |
| Anthropic (Phase 11) | Claude web search with the org's API key | Classify, mark, next candidate |

## Business Rules

### Request

- Validation happens before routing and is not logged, as for embeddings. The one cross-field rule beyond dates: `country` with `topic: "news"` is refused, because Tavily applies `country` only to the general topic and silently dropping it would mislead the caller.
- `country` is lowercased and forwarded. router0 keeps no country list: a name Tavily does not know comes back as `400 upstream_rejected_request` with Tavily's message.
- `country` raises results from that country in the ranking; it does not exclude others. Callers filter for themselves. Filtering of any kind is not part of router0.

### Routing

- Search does not use the model catalog, aliases or the org's provider priority. Candidates are the org's active keys (position order) on providers whose adapter implements `providers.Searcher`.
- Default provider order is fixed for search: `tavily`, then `anthropic`. The org's priority list is about chat and could put Anthropic first, so it is not used. `X-Router0-Providers` restricts and orders providers for one request, as everywhere.
- The existing plan builder and executor run the plan: `routing.BuildPlan` gets one synthetic `catalog.Entry` per search provider (canonical `web-search`, provider model id = `Searcher.SearchModel()`), so failover, cooldowns, key budgets and the attempt limit are the ones chat uses.
- Per-attempt timeout is 30 s (`Executor.WithAttemptTimeout`). Assumed: a search that takes longer is better served by the next key than by the 120 s chat limit.
- An empty plan is `404 search_not_configured`, never a message about a model. In the attempt function, `model_unavailable` is turned into `transient` (code kept), so `routing.FinalError` cannot answer `model_not_found` for a search and no catalog row is touched.
- Tavily's rate limit is per account: several keys of one Tavily account share it, so extra keys help only when they belong to different accounts.

### Policy

- Same service tokens and token budgets as chat. A token with a model allowlist needs `web-search` on it (`403 model_not_allowed` otherwise); a token without one may search. `web-search` is a reserved name for this purpose; it is not listed by `GET /v1/models`.

### Results

- Provider order is kept (most relevant first). No de-duplication, re-ranking or filtering.
- `published_date` is normalised to RFC 3339 in UTC. Tavily sends an HTTP date (`Tue, 11 Mar 2025 17:00:00 GMT`); RFC 3339 and `YYYY-MM-DD` are accepted too, and anything unparseable becomes `null`. It is the provider's best estimate and may be the last-updated date.
- `start_date` / `end_date` do not remove results without a detectable date. Callers must handle `null`.
- A result without a `url` is dropped. An answer that is not JSON or has no `results` array is a transient failure (`invalid_response`) and the plan moves on. An empty array is a success.

### Cost

- Tavily reports the credits used (`usage.credits`); router0 prices them at the list price of $0.008 per credit. A basic search is 1 credit, which is also assumed when the field is missing. Rules in data.md › Cost Estimation.
- This is an estimate. On Tavily's free plan (1,000 credits a month) the real charge is zero, and monthly plans are cheaper per credit; router0 still counts $0.008 towards key and token budgets.

### Privacy

- The query, the domains, the results and page text are never stored or logged. Tavily error messages are stored like every provider's (sanitised), with two additions: the `input` value that Tavily echoes in 422 errors is never read, and any occurrence of the query in a message is replaced with `[query]` before the error leaves the adapter.

### Out of scope

Page extraction, crawling, caching, a search MCP tool, aliases for search, news filtering, search as a chat option.

## Success Criteria

- [ ] With one Tavily key, `POST /v1/search {"query":"…"}` returns 200 with results that each have `url`, `title`, `snippet` and `published_date` (RFC 3339 or `null`), no `content` key, and `X-Router0-Provider: tavily`, `X-Router0-Canonical-Model: web-search`. With `include_content: true` every result has `content` (string or `null`).
- [ ] The upstream body carries `search_depth: "basic"`, `include_published_date: true`, `include_usage: true` and the caller's options, and never `include_answer` or `auto_parameters`.
- [ ] Zero results → 200 with `"results": []`, logged as `success`.
- [ ] Every validation rule in api.md returns `400 invalid_parameter` with the right `param` and makes no provider call.
- [ ] Key A answers 432 and key B works → 200 from key B, trail `[A: insufficient_credits, B: success]`; the next request skips A without calling it.
- [ ] Only 432 or 433 keys → 402; a 429 with `Retry-After: 7` → 429 with `Retry-After: 7`; a 401 key gets status `error`. No error message contains "model not found".
- [ ] No search key → `404 search_not_configured`; `X-Router0-Providers: groq` → the same code, naming the header.
- [ ] With org priority `anthropic, tavily`, a search is still served by Tavily.
- [ ] A search logs `kind = search`, cost 0.008, `cost_source = table`, zero tokens; it is not counted in `unpriced_requests`. A token budget of $0.01 allows two searches and refuses the third with `402 token_budget_exceeded`; a key budget of $0.008 makes the second search skip that key.
- [ ] A token allowed only `llama-3.3-70b` gets `403 model_not_allowed`; after adding `web-search` it can search.
- [ ] A query containing `SENTINEL-QUERY-4b1e`, including against a mock that echoes it in a 400 error, appears in no text column of `request_metadata` or `request_attempts`.
- [ ] With a Tavily key in the org, `GET /v1/models` and chat routing are unchanged, and an unknown chat model makes no Tavily call.
