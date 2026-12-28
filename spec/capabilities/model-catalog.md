# Capability: Model Catalog

Phase 1: auto-discovery for Groq and OpenRouter, canonical names, `/v1/models`, refresh API. Phase 2: discovery for Anthropic, Gemini, and Mesh API, model-kind classification so that `/v1/models` is chat-only, org aliases, on-demand discovery, catalog page (canonical model → providers, kind filter, refresh).

## What It Does

Builds, per org, a map from **canonical model name** to the providers (and provider-specific model ids) that the org's keys can actually reach. Callers ask for the canonical name, and the routing engine asks the catalog which providers serve it.

## Inputs

| Input | Source |
|-------|--------|
| Provider `/models` listings via `Provider.ListModels(ctx, apiKey)` | Each provider's API, called with the org's first usable key |
| Requested model string | `POST /v1/chat/completions` body |
| Aliases (P2; multi-step since SMA-129) | `org_model_aliases`, `org_model_alias_steps` |

## Outputs

| Output | Destination |
|--------|-------------|
| `org_model_catalog` rows, `org_catalog_refreshes` rows | PostgreSQL |
| `[]catalog.Entry` for a requested model | Routing engine |
| `/v1/models` list, `/api/catalog` view | HTTP |

## External Calls

| System | Operation | On Failure |
|--------|-----------|------------|
| Provider `GET {base}/models` | List models (Groq, OpenRouter in P1; Anthropic `GET {base}/models` paginated, Gemini `GET /v1beta/models`, Mesh API `GET {MESHAPI_BASE_URL}/models` = `https://api.meshapi.ai/v1/models` in P2) | Record `last_status='error'` with class; keep existing rows; on `auth` mark key `error` and try the provider's next key |
| In-process mutex per (org, provider) | `TryLock` for the refresh (≤ 30 s) | Already held → report `in_progress`, do not start a second refresh (across instances a duplicate refresh is harmless: idempotent upserts) |

## Business Rules

### Canonicalisation — `catalog.Canonicalize(provider, id)`

Deterministic. The same function applies to provider listings and to caller-supplied names, so a caller who sends a provider-specific id still resolves.

1. `s = lower(trim(id))`.
2. Override table (`internal/catalog/overrides.go`, `map[[2]string]string` keyed by `{provider or "", s}`) → return the mapped value if present.
3. Strip a leading `models/` (Gemini listing format).
4. Split off an OpenRouter-style variant `:<tag>` (e.g. `:free`, `:beta`, `:nitro`, `:thinking`) and re-attach it at the end. Assumed: variants are distinct canonical models (`llama-3.3-70b:free` ≠ `llama-3.3-70b`) because they have different limits and prices.
5. Strip a vendor prefix: keep the text after the last `/` (`meta-llama/llama-3.3-70b-instruct` → `llama-3.3-70b-instruct`).
6. `meta-llama-` prefix → `llama-` (Together/NVIDIA style).
7. Repeatedly strip trailing tokens: date stamps (`-YYYYMMDD`, `-YYYY-MM-DD`), pure-digit segments of 3–5 digits (`-001`, `-0125`, `-32768`, `-8192`), whole-number version tags `-v<N>` with no dot (`-v0`, `-v2`; P2), and the suffixes `-latest`, `-versatile`, `-instruct`, `-instant`, `-chat`, `-it`, `-hf`. Tags with a dot (`-v0.1`, `-v0.3`) are kept, because they name distinct releases. Assumed: a bare `-v0`/`-v1` (as in Mesh's `mistral/mistral-7b-instruct-v0`) is a packaging tag rather than a distinct model.
8. Family rule: for `claude-*`, replace `.` with `-` (`claude-sonnet-4.5` → `claude-sonnet-4-5`; `claude-sonnet-5-5-20261001` → `claude-sonnet-5-5`). Other families keep dots (`llama-3.3-70b`).
9. Collapse repeated `-`; trim `-`.

Examples (fixture table for unit tests):

| Provider | Provider model id | Canonical |
|----------|-------------------|-----------|
| groq | `llama-3.3-70b-versatile` | `llama-3.3-70b` |
| openrouter | `meta-llama/llama-3.3-70b-instruct` | `llama-3.3-70b` |
| openrouter | `meta-llama/llama-3.3-70b-instruct:free` | `llama-3.3-70b:free` |
| groq | `llama-3.1-8b-instant` | `llama-3.1-8b` |
| openrouter | `meta-llama/llama-3.1-8b-instruct` | `llama-3.1-8b` |
| groq | `mixtral-8x7b-32768` | `mixtral-8x7b` |
| groq | `gemma2-9b-it` | `gemma2-9b` |
| anthropic | `claude-sonnet-5-5-20261001` | `claude-sonnet-5-5` |
| openrouter | `anthropic/claude-sonnet-5.5` | `claude-sonnet-5-5` |
| google | `models/gemini-2.5-flash` | `gemini-2.5-flash` |
| google | `gemini-1.5-flash-001` | `gemini-1.5-flash` |
| meshapi | `mistral/mistral-7b-instruct-v0` | `mistral-7b` |
| meshapi | `meta-llama/llama-3.3-70b-instruct` | `llama-3.3-70b` |
| meshapi | `anthropic/claude-sonnet-5.5` | `claude-sonnet-5-5` |
| openrouter | `mistralai/mistral-7b-instruct-v0.1` | `mistral-7b-instruct-v0.1` |
| (caller) | `Llama-3.3-70B-Versatile` | `llama-3.3-70b` |

Mesh API ids are vendor-prefixed exactly like OpenRouter's (`mistral/mistral-7b-instruct-v0`, from Mesh's documented curl sample), so `Canonicalize("meshapi", id)` takes the same path as OpenRouter ids: lowercase, strip the `vendor/` prefix (step 5), then the shared suffix/version normalisation (step 7). No Mesh-specific override is needed.

Assumed: the exact Anthropic ids and every Mesh API id other than `mistral/mistral-7b-instruct-v0` above are illustrative; the rules, not the specific ids, are what the tests check.

### Discovery

- Triggers (Phase 1): key added (async); `POST /api/keys/{id}/test` ok; `POST /api/catalog/refresh`; periodic job every `ROUTER0_CATALOG_REFRESH_HOURS` (6) for every (org, provider) with an active key; server startup for (org, provider) pairs never refreshed.
- Search-only providers (Phase 10: Tavily; `providers.ServesModels` is false) have no models. The periodic and startup passes, the on-demand refresh and the refresh after a key test skip them, because their key check is limited to 10 calls per 10 minutes. The refresh on key add still runs, as does an explicit `POST /api/catalog/refresh`; both record `model_count: 0`. They stop at the provider's first working key, so a wrong key is marked `error` at once only when no working key comes before it, and otherwise by the first search that uses it.
- Key choice: the provider's active keys in `position` order. The first key whose listing succeeds is used.
- Kind (P2, `catalog.ClassifyKind(provider, id, methods)` in `internal/catalog/kind.go`): see **Model kinds** below. Phase 1 behaviour (ids containing `embed` → `embedding`; Groq `whisper*`, `distil-whisper*`, `*tts*`, `*guard*` skipped; everything else `chat`) is replaced in Phase 2 by storing every listed model with its kind instead of skipping any.
- OpenRouter: the current filter that keeps only `:free` models is removed; all listed models are stored. Assumed: paid models are wanted; whether a key can afford them shows up at request time as 402.
- OpenRouter `ListModels` must use `OPENROUTER_BASE_URL` (currently hard-coded), so tests can mock it.
- Upsert all listed rows (`is_available=true`, `last_seen_at=NOW()`, pricing/context from the listing or `groqPricing`), then mark unlisted rows of that org+provider `is_available=false`. Write `org_catalog_refreshes`.
- An attempt that ends `model_unavailable` sets just that row `is_available=false`.

### Capability flags (SMA-129)

Each catalog row carries three tri-state flags, `supports_vision`, `supports_tools`, `supports_json` (`NULL` = unknown), taken from the provider's listing on every refresh (a listing that stops stating a flag makes it unknown again). `providers.ModelInfo.Caps` carries them from the adapters:

| Provider | vision | tools | json |
|----------|--------|-------|------|
| Mesh API | `input_modalities` contains `image` (or `supports_vision`) | `supports_tools` (or `tools`/`functions` in `supported_parameters`) | `response_format`/`structured_outputs` in `supported_parameters`, or a `supports_json_mode`-style flag |
| OpenRouter | `architecture.input_modalities` contains `image` | `supported_parameters` has `tools` | `supported_parameters` has `response_format` or `structured_outputs` |
| Anthropic | Models API `capabilities.image_input.supported` | yes (every listed Claude model; router0 translates tools) | Models API `capabilities.structured_outputs.supported`; when absent, yes for model families with structured outputs (Haiku 4.5+, Sonnet 4.5+, Opus 4.1+, Fable, Mythos), else unknown (SMA-162: `response_format` is translated) |
| Groq, Gemini, NVIDIA, Together, Baseten | unknown | unknown | unknown |

A field the listing omits stays unknown. Alias validation and request-time step skipping use these flags (routing-engine.md › Alias plans); plain-model requests ignore them.

### Aliases (P2; multi-step since SMA-129)

An alias is an org-level name, free to choose and shareable across services. It holds:

- `description` (≤ 500 characters);
- `capabilities`: a set of `chat`, `vision`, `tools`, `json`, `embedding`. An alias is either a **chat alias** (`chat` is always added) or an **embedding alias** (exactly `["embedding"]`, served by `POST /v1/embeddings`; SMA-160): `embedding` combined with any other capability is `invalid_capabilities`. Chat requests to an embedding alias and embeddings requests to a chat alias get `400 capability_not_supported`. Steps must be models of the alias's kind (chat or embedding), and an embedding step's provider must have an embeddings adapter. (An alias stored before SMA-160 with both `chat` and `embedding` is a chat alias.);
- `strategy`: `ordered` (default), `round_robin` or `weighted`, validated against the routing strategy registry (no database constraint, so a new strategy needs no migration);
- `steps`: 1–10 ordered `{provider (null = any provider, in org order), model (canonical id), weight (int ≥ 0, used by weighted)}`. A step (P, M) means "call M on P with P's keys".

`canonical_model` is kept and always equals the first step's model, so `Resolver.Resolve` (one-level alias → first step) and older readers keep working.

Validation (`Repository.CheckSteps`, on create and full replace):

- the name: 1–64 of `a-z0-9._:-`, lowercased, must not equal a chat model's canonical name or provider id in the org catalog (unchanged rule, `422 alias_shadows_model`), and must not canonicalise to `web-search`, which is reserved for `POST /v1/search` (Phase 10, `422 alias_reserved`);
- at least one and at most 10 steps; a provider must be a registered adapter (`unknown_provider`) with an active key in the org (`provider_not_configured`); the model (canonicalised; provider-specific ids accepted) must be a chat model that provider offers, or for an any-provider step that some org provider with a key offers (`model_not_offered`, any availability: a row marked unavailable after a failure is accepted with a warning); a step may not name another alias (`invalid_steps`); no exact duplicate (provider, model) (`duplicate_step`); weights ≥ 0 and, for `weighted`, at least one positive (`invalid_weight`);
- capabilities: a step whose model says **no** for a declared capability on every considered provider is refused (`capability_not_supported`); unknown is accepted with a warning in the response, as is an any-provider step where some providers say no (those are skipped for requests that need the capability).

Single-target writes keep their old rules: the legacy `POST /api/aliases {"alias","canonical_model"}` body and the MCP `set_model_alias` tool store one any-provider step, the target need not exist yet, and the capabilities are `chat` plus what the target is known to support. `set_model_alias` repoints only a single-step alias (keeping its description and capabilities); an alias with several steps is edited on the Aliases page.

Migration `000027` turns every existing alias into `strategy=ordered` with one step `{null, canonical_model}`. Its capabilities are `chat` plus each of `vision`, `tools`, `json` that its model is not known to lack. No catalog row has flags at migration time, so that is all four. Assumed: declaring only `{chat}` would turn tool, image and JSON-mode calls that work through an alias today into 400s; an owner can narrow the set on the Aliases page.

### Model kinds (P2)

Providers list non-chat models next to chat models. Observed live: Gemini's listing returned image, TTS, and music models, which polluted `/v1/models`. Every discovered model is stored with a `kind`; only `kind='chat'` rows are resolvable and listed in `/v1/models`. The other kinds are kept so the Catalog page can show them (kind filter) and so a request for one gives a clear `404 model_not_found` rather than an upstream error. Of the non-chat kinds, router0 serves only `embedding` (`POST /v1/embeddings`, SMA-160). Web search (Phase 10) is not a model kind: `search` is a request kind in the log (data.md › Web search) and never appears in the catalog.

`ClassifyKind` is deterministic. Input: provider, the raw id lowercased (after stripping `models/` and any `vendor/` prefix), and, for Gemini's native listing, `supportedGenerationMethods`. Rules in order, first match wins:

| # | Rule | Kind |
|---|------|------|
| 1 | Gemini only: `methods` is present and does not contain `generateContent` or `streamGenerateContent` | `other` (`embedContent`-only → `embedding`) |
| 2 | id contains `embed` | `embedding` |
| 3 | id contains `image`, `imagen`, `dall-e`, `veo`, or `video` | `image` |
| 4 | id contains `tts`, `transcribe`, `whisper`, `lyria`, `music`, `speech`, `audio`, or `-live` (word-boundary-insensitive substring test; `whisper` also covers `distil-whisper`) | `audio` |
| 5 | id contains `computer-use`, `robotics`, `guard`, `moderation`, or `rerank` | `other` |
| 6 | otherwise | `chat` |

Fixture rows (unit tests): `models/gemini-2.5-flash` → chat; `models/gemini-2.5-flash-image` → image; `models/gemini-2.5-flash-preview-tts` → audio; `models/lyria-realtime-exp` → audio; `models/gemini-2.5-computer-use-preview` → other; `models/gemini-robotics-er-1.5-preview` → other; `models/text-embedding-004` → embedding; groq `whisper-large-v3` → audio; groq `llama-guard-4-12b` → other; groq `playai-tts` → audio; openrouter `openai/gpt-image-1` → image; meshapi `openai/dall-e-3` → image; meshapi `mistral/mistral-7b-instruct-v0` → chat; anthropic `claude-sonnet-5-5` → chat.

Assumed: name-pattern classification is good enough because no provider's listing marks kind uniformly; a chat model whose id accidentally contains a pattern (for example a hypothetical `…-guardian-chat`) is misclassified, and the fix is a one-line exception in `overrides.go` (override table value `kind:chat`). Assumed: `-live` models are native-audio Gemini sessions that the OpenAI-compatible chat endpoint cannot serve.

### Resolution — `Resolver.Resolve(ctx, orgID, requested)`

1. (P2) `a = lower(trim(requested))`; if `org_model_aliases(org, a)` exists → `canonical = target` (one level, no chains; the target is the alias's first step model). The inference handler routes aliases itself (routing-engine.md › Alias plans) and resolves each step's model with `ResolveModel`, which is this procedure without step 1.
2. Otherwise `canonical = Canonicalize("", requested)`.
3. Rows = `org_model_catalog WHERE org_id AND canonical_model = canonical AND is_available AND kind = 'chat'`, restricted to providers with ≥1 active key.
4. Per provider, pick exactly one `provider_model_id`: (a) the one equal to `lower(trim(requested))` if present, else (b) the shortest, then (c) lexicographically smallest.
5. (P2) No rows → on-demand discovery. Assumed: the brief's "retroactively add based on request" means re-listing the org's providers at request time and adding the model if a provider now offers it. It does not mean guessing or creating rows for models no provider lists. Steps: if the in-memory miss-debounce entry for (org, canonical) is absent, set it (60 s TTL) and refresh every provider of the org whose last refresh is older than 60 s (parallel, 10 s total cap), then repeat steps 3–4. Rows inserted by this path get `source='on_demand'`. If the entry already exists, skip refreshing (debounce) and return not found.
6. Still no rows → `nil, nil` → routing returns `404 model_not_found`.

### `/v1/models`

Lists distinct available **chat** canonical models and (SMA-160) **embedding** models on providers with an embeddings adapter (plus aliases in P2) with providers and `router0.kind`, as in api.md; `?kind=` narrows to one. Ordered alphabetically. Image, audio and other kinds are never listed here; `GET /api/catalog` returns them (filterable by `kind`) for the dashboard.

## Success Criteria

- [ ] Unit: every row of the fixture table above passes `Canonicalize`.
- [ ] Integration: with mock Groq listing `llama-3.3-70b-versatile` and mock OpenRouter listing `meta-llama/llama-3.3-70b-instruct`, adding one key for each makes `GET /v1/models` (service token) contain `llama-3.3-70b` with both providers, within 3 s of the key add.
- [ ] A chat request with `model: "meta-llama/llama-3.3-70b-instruct"` resolves to canonical `llama-3.3-70b` and, if Groq is first, is served by Groq `llama-3.3-70b-versatile` (header `X-Router0-Model`).
- [ ] When the mock Groq listing drops a model and `POST /api/catalog/refresh` runs, the row becomes `is_available=false` and the model no longer resolves to Groq.
- [ ] A listing call with a key that gets 401 marks that key `error`, and discovery succeeds with the provider's next key.
- [ ] (P2) Unit: every `ClassifyKind` fixture row above passes.
- [ ] (P2) Integration: after discovery against the Gemini mock (whose listing includes image, TTS, music, computer-use, robotics, and embedding models) and the Mesh mock, `GET /v1/models` contains only chat models; `GET /api/catalog?kind=image` and `?kind=audio` list the filtered ones.
- [ ] (P2) A chat request for a model that exists only as a non-chat kind → `404 model_not_found`.
- [ ] (P2) A mock provider that starts listing `new-model-x` after the org's last refresh: the first request for `new-model-x` succeeds via on-demand discovery, and the row has `source='on_demand'`.
- [ ] (P2) A second unknown-model request within 60 s does not call any provider `/models` again (mock call counter).
- [ ] (P2) Alias `fast → llama-3.3-70b`: a request with `model: "fast"` is served, and the response `model` is `llama-3.3-70b`.
- [ ] (SMA-129) Discovery stores the capability flags from a Mesh / Anthropic / OpenRouter listing, and a later listing without them resets them to unknown (`internal/catalog/alias_steps_db_test.go`, `internal/providers/caps_test.go`).
- [ ] (SMA-129) Every validation rule above has a case with its error code (`TestCheckStepsValidation`, `TestPhase7_AliasAPI`).
- [ ] (SMA-129) Migration 000027 on a database with single-target aliases gives each one any-provider ordered step and the capabilities above; down and up again work (`internal/db/migrate_alias_test.go`).
