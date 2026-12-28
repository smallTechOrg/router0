# Capability: Web Search

Phase 10: `POST /v1/search` served by Tavily. Phase 11: Claude web search as the second provider. The HTTP contract (fields, response, errors) is in api.md › `POST /v1/search`; this file holds the rules behind it.

## What It Does

A backend service sends a search query with its service token and gets a provider-neutral list of web results. It does not know, or need to know, which search provider answered. First caller: the #local backend (city news in India), which filters the results itself.

The request and response use the common search API format: Perplexity's Search API, which LiteLLM's gateway also uses for Tavily, Exa, Brave and others. Callers are not tied to a provider or to router0; the adapters absorb the differences. The only router0 extension is the request field `include_raw_content`.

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

- Validation happens before routing and is not logged, as for embeddings. Nothing the caller asks for is dropped silently: fields of the common format that router0 does not support are refused by name (list in api.md). Unknown fields are ignored.
- `search_recency_filter` with a date filter is refused, because the two could contradict each other.
- `country` is a two-letter code. The handler checks only its form; the adapter turns it into what the provider expects. Tavily wants country names, so its adapter has a map. A code Tavily has no name for is a `bad_request` from the adapter, without a network call, and the caller gets `400 upstream_rejected_request` naming the code.
- `search_domain_filter` mixes included and excluded (`-`) domains in one list; the adapter splits it for the provider.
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
- `date` is `YYYY-MM-DD` in UTC. Tavily sends an HTTP date (`Tue, 11 Mar 2025 17:00:00 GMT`) as `published_date`; RFC 3339 and `YYYY-MM-DD` are accepted too, and anything unparseable becomes `null`. It is the provider's one best estimate and may be the last-updated date. The common format's `last_updated` is left out rather than guessed.
- `snippet` is `null` when the provider gives none; the common format always has a string. Claude (Phase 11) gives one only for results it cites (roadmap.md › Phase 11).
- The date and recency filters do not remove results without a detectable date. Callers must handle `null`.
- A result without a `url` is dropped. An answer that is not JSON or has no `results` array is a transient failure (`invalid_response`) and the plan moves on. An empty array is a success.

### Cost

- Tavily reports the credits used (`usage.credits`); router0 prices them at the list price of $0.008 per credit. A basic search is 1 credit, which is also assumed when the field is missing. Rules in data.md › Cost Estimation.
- This is an estimate. On Tavily's free plan (1,000 credits a month) the real charge is zero, and monthly plans are cheaper per credit; router0 still counts $0.008 towards key and token budgets.

### Privacy

- The query, the `search_domain_filter` entries, the results and page text are never stored or logged. Tavily error messages are stored like every provider's (sanitised), with two additions: the `input` value that Tavily echoes in 422 errors is never read, and any occurrence of the query or of a `search_domain_filter` entry (without the leading `-`) in a message is replaced with `[query]` or `[domain]` before the error leaves the adapter.

### Out of scope

Page extraction, crawling, caching, a search MCP tool, aliases for search, news filtering, search as a chat option.

## Success Criteria

- [ ] With one Tavily key, `POST /v1/search {"query":"…"}` returns 200 with `object: "search"`, `id` equal to `X-Router0-Request-Id`, results that each have `title`, `url`, `snippet` and `date` (`YYYY-MM-DD` or `null`), no `raw_content` or `last_updated` key, and `X-Router0-Provider: tavily`, `X-Router0-Canonical-Model: web-search`. With `include_raw_content: true` every result has `raw_content` (string or `null`).
- [ ] The upstream body carries `search_depth: "basic"`, `include_published_date: true`, `include_usage: true` and the caller's options under Tavily's names, and never `include_answer` or `auto_parameters`.
- [ ] `country: "in"` and `"IN"` both reach Tavily as `india`; `search_domain_filter: ["a.com", "-b.com"]` as `include_domains: ["a.com"]` and `exclude_domains: ["b.com"]`; `search_after_date_filter: "12/01/2026"` as `start_date: "2026-12-01"`; `search_recency_filter: "week"` as `time_range: "week"`.
- [ ] A two-letter code Tavily has no name for → `400 upstream_rejected_request` naming the code, with no call to Tavily.
- [ ] Each of these is a `400 invalid_parameter` with the field as `param`: a `query` array, `country: "india"`, `search_domain_filter: ["-"]`, `search_recency_filter: "hour"` or together with a date filter, a reversed date window (`search_before_date_filter`), and every unsupported field of the common format. The same optional fields sent as `null`, and unknown fields, change nothing.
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
