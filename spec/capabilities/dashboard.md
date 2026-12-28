# Capability: Dashboard

Phase 1: rename to router0, tokens page, org-scoped keys with order and state, routing priority page, request log with failover trail, overview. Phase 2: catalog page and aliases. Phase 3: drag-and-drop priority, key budgets and balances, reset key state.

## What It Does

The Next.js 14 app where org members manage router0: service tokens, provider keys, provider priority and key order, model catalog, and the request log.

## Inputs

| Input | Source |
|-------|--------|
| NextAuth session holding the Go-issued JWT (`org_id` claim) | `dashboard/lib/auth.ts` |
| Go API (`/api/*`, `/auth/*`, `/admin/*`) via rewrites to `:8080` | `dashboard/lib/api.ts` |

## Outputs

Pages, plus API calls for writes. No data is stored in the browser except NextAuth cookies.

## External Calls

| System | Operation | On Failure |
|--------|-----------|------------|
| Go gateway | typed fetch wrappers in `lib/api.ts` | Inline red error banner with `error.message`; 401 → redirect to `/auth/login` |

## Business Rules

### Navigation (sidebar, brand "router0")

`Overview` (`/dashboard`) · `Tokens` · `Provider Keys` · `Routing` · `Requests` · `Catalog` (P2) · `Costs` · `Admin` (platform admins only: users/orgs, legacy models; no invites, access comes from Zer0).

### Overview (`/dashboard`) — Phase 1

Replaces the pool-status page. Cards: live tokens, active keys by provider, requests and error rate in the last 24 h (from `/api/requests`), and a copyable quick-start snippet:
```
curl $ROUTER0_URL/v1/chat/completions -H "Authorization: Bearer r0-sk-…" \
  -H "Content-Type: application/json" -d '{"model":"llama-3.3-70b","messages":[{"role":"user","content":"hi"}]}'
```
(SMA-160) A second copyable snippet shows `POST /v1/embeddings` with an array input (`{"model":"mistralai/mistral-embed","input":["first text","second text"]}`), with a note on `dimensions`, `encoding_format`, `router0.kind` in `/v1/models` and a link to Aliases. (Phase 10) A third snippet shows `POST /v1/search` (`{"query":"Bengaluru metro","search_recency_filter":"week","max_results":5}`), with a note that it needs a Tavily key and a link to Provider Keys.

A new user with no tokens sees a "Create your first service token" call-to-action linking to Tokens.

### Tokens (`/dashboard/tokens`) — Phase 1

Table: name, prefix (`r0-sk-XXXXXXXXXXXX…`), created by, created, last used, status (`live` / `revoked` / `legacy`). The "Create token" form takes a name. On success a modal shows the full token once, with a copy button and the text "This token will not be shown again." Each live row has a "Revoke" button with a confirm dialog. Write controls are hidden for `member` role.

### Provider Keys (`/dashboard/keys`) — Phase 1

Grouped by provider in priority order. Per key: label, hint, status badge (`active` green / `error` red / state badges: `rate limited · 12s` amber, `out of credits` red, `cooling down` grey), last test result, and buttons ▲ ▼ (key order; each click sends `PUT /api/routing/priority` with the new `key_order`), Test, and Remove. The add-key form has a provider select (from the registered providers; labels "Groq", "OpenRouter", "Gemini", "Anthropic", "Mesh API (Fiesta Labs)", …), the key, and a label. The page polls `GET /api/keys` every 10 s so state badges expire visibly. (Phase 10) Tavily appears as "Tavily (web search)" with the placeholder `tvly-…`; its add and test notices say the key was accepted and do not mention models.

### Routing (`/dashboard/routing`) — Phase 1

An ordered list of providers that have keys, with ▲ ▼ buttons and Save (`PUT /api/routing/priority`). A help box explains the order and the `X-Router0-Providers` header override, with an example. P3: drag-and-drop replaces the arrows (arrows kept for keyboard accessibility). (Phase 10) The help box adds that this order does not apply to web search, which always tries Tavily first.

### Requests (`/dashboard/requests`) — Phase 1

Table (newest first, 50 per page, "Load older" uses `before`): time, token, canonical model, provider, key label, status (badge with HTTP code and `error_code`), latency, tokens in/out, attempts. Clicking a row expands the failover trail as a horizontal chain: `groq/groq-a ✕ rate_limit 429 (95 ms) → groq/groq-b ✓ (717 ms)`. Skipped candidates show `⤼ skipped: rate_limited 9s`. Filters: status, kind (chat / embeddings, SMA-160; web search, Phase 10), model, alias (SMA-129), token. Embedding requests carry an "embeddings" badge next to the model, searches a "web search" badge. An auto-refresh toggle (10 s). (SMA-129) An **Alias** column shows the requested alias and the step that served it (`chain · step 1`); trail entries of an alias request are prefixed with their step (`#0 meshapi/mesh-a ✕ …`).

### Catalog (`/dashboard/catalog`) — Phase 2

Search box (`?q=`) and a **kind filter** (`all | chat | image | audio | embedding | other`, default `chat`; calls `GET /api/catalog?kind=`). A table of canonical model → provider chips (`groq · llama-3.3-70b-versatile`, `meshapi · mistral/mistral-7b-instruct-v0`), with unavailable ones struck through, plus kind and last seen. Non-chat kinds are shown for visibility only and carry a note "not served by router0". A "Refresh now" button (`POST /api/catalog/refresh`) shows the per-provider refresh status and time. Aliases section (SMA-129): a read-only summary (name → steps, strategy) with a "Manage aliases" link to the Aliases page.

### Aliases (`/dashboard/aliases`) — SMA-129

Sidebar entry after Catalog. Read-only for members (no New / Edit / Delete controls).

- **List** (`GET /api/aliases`): name and description, strategy, capability chips, number of steps and a step summary (`meshapi: claude-haiku-5-5 → any: claude-haiku-4-5`, with weights for weighted), last update.
- **Create / edit form** (owner/admin; `POST /api/aliases`, `PUT /api/aliases/{alias}`): name (fixed when editing), description, a **type** (Chat or Embeddings, SMA-160; switching clears the step models), for chat aliases the capability checkboxes (chat always on, vision, tools, json; an embedding alias declares only `embedding`), strategy select with a one-line explanation, and step rows numbered from 0 (as the header): provider dropdown ("Any provider" plus providers with active keys, from `GET /api/catalog/providers`), model dropdown filtered by the alias type (chat or embedding models), the provider and the declared capabilities (models known to lack one are hidden; unknown support is marked in the option), weight input only for weighted, ↑ / ↓ reorder, Remove, Add step (max 10). Inline notes per step: red when the model lacks a declared capability (save will be refused), amber when support is unknown.
- **Warnings** returned by a save are shown in an amber box until dismissed.
- **Delete** asks inline (Delete? Callers get 404 · Delete · Cancel), no browser dialog.

### Analytics (`/dashboard/analytics`) — SMA-159

Sidebar entry before Costs. Every org member sees it; it only reads (budgets and settings stay owner/admin on their own pages). Data from `GET /api/analytics` (api.md › Analytics).

- **Filter row** above everything: time range buttons 24h · 7d (default) · 30d · Custom (UTC date pickers, `to` inclusive), then Agent (service token), Model, Provider and Alias selects filled with the values seen in the window, a Request kind select (Chat / Embeddings, SMA-160; Web search, Phase 10), and Clear filters.
- **Headline tiles:** estimated spend in the window (with the unpriced count, amber when > 0), month to date with the month-end projection (method in the tooltip), requests with error rate and failovers, tokens in/out, latency p50/p95, time to first token p50/p95 with the streamed-request count.
- **Spend and tokens over time:** two stacked bar charts (hourly up to 48 h, else daily) split by Agent · Model · Provider · Alias · Kind (toggle). Charts are plain SVG: categorical colours in a fixed order (validated for the dark surface), the top seven keys by spend keep their colour across both charts, the rest fold into "Other"; a legend for two or more series and a hover tooltip per bar with the breakdown and total.
- **Error rate over time:** single line with a hover crosshair; the tooltip adds requests, errors and failovers.
- **Breakdown tables** by agent (names link to the drilldown), model, provider, alias and request kind (SMA-160): requests, errors (rate), tokens, estimated cost with "+N unpriced", share bar.
- **Latency by model and provider:** p50/p95 latency, p50/p95 TTFT, streamed count.
- **Failovers:** failed and skipped attempts by provider, provider model, error type, HTTP status and provider code (attempts, recovered/affected requests, last seen); what callers received (final error codes); recent requests that failed over with their trail.

Unpriced (cost source `unknown`) is never shown as $0: tables and tiles show "+N unpriced", the Requests page shows an "unpriced" badge in its Est. cost column (tooltip: the cost source), and the Costs page marks rows with unpriced requests.

### Agent drilldown (`/dashboard/analytics/agents/{token id}`) — SMA-159

From the Agent table. Same filter row (without the agent select). Tiles: spend in the window (+unpriced), the token's budget bar for this month (`SpendBar`) with the projection, requests/errors/failovers, latency and TTFT. Spend per bucket by model (stacked bars), models used (per model @ provider, with share), latency by model and provider, failed and skipped attempts, what it received, the 10 slowest successful requests and the 10 most recent failed requests, each with its failover trail. Data from `GET /api/analytics/agents/{token_id}`.

### Costs (`/dashboard/costs`) — existing, org-scoped; P3 adds per-key month-to-date spend vs budget bars.

### Admin (`/dashboard/admin`) — organizations and users (the invite form is removed: access comes from Zer0 roles).

### Styling and errors

Tailwind, the existing dark neutral palette and `StatusBadge` component. All writes show a success toast or an inline error. No page crashes on a failed fetch.

## Success Criteria

- [ ] `pnpm run build` succeeds with zero type errors.
- [ ] No visible "Zer0" / "zer0" string remains in `dashboard/app` or `dashboard/components` (`grep -ri zer0 dashboard/app dashboard/components` is empty).
- [ ] Manual: create a token → modal shows the full `r0-sk-…` once; reload → only the prefix shows; revoke → status `revoked`.
- [ ] Manual: two Groq keys; ▼ on the first swaps them; reload keeps the order; the next request's trail starts with the new first key.
- [ ] Manual: Routing page reorder + Save → the next request tries the new first provider.
- [ ] Manual: after a failover request, Requests shows attempts = 2 and the expanded trail names both keys with outcome and class.
- [ ] Manual: a `member` user sees no Create / Revoke / Add / Remove / Save controls.
- [ ] (SMA-129) Aliases page: create a 3-step ordered alias (Mesh, Anthropic, any), the list shows 3 steps and the summary; switching to weighted shows weight inputs; a member sees the list without controls; Delete asks inline; the Requests page shows the alias and serving step.
- [ ] (P2) Catalog page: kind filter `image`/`audio` lists the Gemini image/TTS/music mock models and the default `chat` view does not; "Refresh now" updates the per-provider status; it lists `llama-3.3-70b` with both providers; adding alias `fast` shows it in the list and in `/v1/models`.
- [ ] (Phase 10) Manual: after a search, Requests shows a "web search" badge and an estimated cost of $0.008 (not "unpriced"); the kind filter on Requests and Analytics narrows to searches.
