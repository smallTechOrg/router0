# Capability Index: router0

| # | Capability | File | Phase |
|---|-----------|------|-------|
| 1 | Orgs, Auth & Onboarding | [auth-onboarding.md](./auth-onboarding.md) | 1 |
| 2 | Service Tokens | [service-tokens.md](./service-tokens.md) | 1 |
| 3 | Provider Key Management (keys, key order, provider priority) | [provider-key-management.md](./provider-key-management.md) | 1 (budgets/reset/polish: 3) |
| 4 | Model Catalog (discovery, canonical names; aliases + on-demand: 2; capability flags, multi-step aliases: 7) | [model-catalog.md](./model-catalog.md) | 1 / 2 / 7 |
| 5 | Routing Engine (plan, failover, streaming; alias strategies: 7) | [routing-engine.md](./routing-engine.md) | 1 / 7 |
| 6 | Error Classification & Key State | [error-classification.md](./error-classification.md) | 1 (Anthropic/Gemini rules: 2) |
| 7 | Provider Adapters | [provider-adapters.md](./provider-adapters.md) | 1 (Groq, OpenRouter) / 2 (Anthropic, Gemini, Mesh API) |
| 8 | Dashboard | [dashboard.md](./dashboard.md) | 1 / 2 (catalog page) / 3 (polish) / 7 (aliases page) |
| 9 | Observability (request log, metrics, logs) | [observability.md](./observability.md) | 1 |
| 10 | Credit Tracking (balance polling, monthly budgets) | [credit-tracking.md](./credit-tracking.md) | 3 |
| 11 | Web Search (`POST /v1/search`) | [web-search.md](./web-search.md) | 10 (Tavily) / 11 (Claude web search) |

## Dependency Map

```
Orgs, Auth & Onboarding
  ├── Service Tokens ───────────────┐
  └── Provider Key Management       │
         ├── Model Catalog          │
         │       │                  ▼
         └───────┴──► Routing Engine ◄── Error Classification & Key State ◄── Provider Adapters
                            │
                            ├──► Observability (request log + trail)
                            └──► Credit Tracking (P3, feeds key state)
Web Search (P10): Service Tokens + Keys + Routing Engine (executor) + a search adapter; bypasses Model Catalog
Dashboard: UI over Auth, Tokens, Keys/Priority, Catalog, Request Log
```

## Phase 1 Primary Journey (user-testable, mock providers or real keys)

Admin invites user → user registers (org created) → adds two Groq keys and one OpenRouter key → catalog auto-discovers models → sets priority `groq → openrouter` and Groq key order → creates service token `demo-svc` → calls `POST /v1/chat/completions` with `model: "llama-3.3-70b"` (streaming and not) → served by Groq key 1; when it is throttled, served by Groq key 2 or OpenRouter → when every key is throttled, gets `429 rate_limited` + `Retry-After`; out of credits → `402`; unknown model → `404` → request log shows provider, key label, latency, tokens, status, and failover trail → revokes the token → next call `401`.

## Phase 2 Expansion

Anthropic native adapter with full tool-calling translation (user priority; non-stream and stream, tested with an OpenAI-SDK-style agent loop), Gemini tool-calling conformance, Mesh API adapter (`meshapi`, `rsk_` keys, vendor-prefixed model ids), chat-only `/v1/models` via model-kind classification, catalog page (canonical model → providers, kind filter, refresh), org aliases, and on-demand discovery for unknown models.

## Phase 3 Expansion

Balance polling (OpenRouter), per-key monthly USD budgets, priority/key UI polish (drag-and-drop, reset key state), and deletion of the legacy pool/scorer code.

## Phases 10 and 11 Expansion

Web search: owner adds a Tavily key → a service calls `POST /v1/search` → results come back in the common search API format, logged, priced and counted against budgets like any request (Phase 10). Claude web search on the org's Anthropic key takes over when Tavily cannot serve (Phase 11).
