# Data: router0

Existing migrations `000001`–`000013` are applied and are not edited. All changes are forward migrations numbered from `000014` (Phase 1: 000014–000019, Phase 2: 000020, Phase 3: 000021–000022; later: 000023–000030; Phase 10: 000031). Each has an `.up.sql` and a `.down.sql`; down migrations drop what the up added (backfilled data in existing tables is left in place).

## Entity Relationships (after Phase 1)

```
orgs (1) ──< org_members >── (1) users
orgs (1) ──< service_tokens
orgs (1) ──< provider_keys          (position = key order within provider)
orgs (1) ──< org_provider_priority  (position = global provider order)
orgs (1) ──< org_model_catalog      (canonical_model → provider + provider_model_id)
orgs (1) ──< org_catalog_refreshes
provider_keys (1) ──< provider_key_state (cooldowns; Phase 1)
orgs (1) ──< request_metadata (1) ──< request_attempts   [joined on zer0_request_id]
orgs (1) ──< org_model_aliases      (Phase 2) (1) ──< org_model_alias_steps (SMA-129)
provider_keys (1) ──< provider_key_balances, provider_key_spend (Phase 3)
users (1) ──< invites [created_by]; invites.org_id → orgs (optional)
```

## Existing Entities (unchanged unless noted)

| Table | Status in router0 |
|-------|-------------------|
| `users` | Kept. `zer0_key_hash` / `zer0_key_prefix` become nullable (000015); new users get no per-user key. `role` = platform role (`user`/`admin`); org role lives in `org_members`. |
| `invites` | Kept. Gains `org_id`, `org_role` (000014). |
| `provider_keys` | Kept. Gains `org_id`, `position` (000016). `user_id` now means "created by". Soft delete via `status='disabled'` remains. |
| `request_metadata` | Kept. Gains org/token/canonical/trail columns (000018). `zer0_request_id` keeps its legacy name and stores `r0-…` ids. |
| `request_attempts` (000013) | Kept. Gains outcome/skip columns (000018). |
| `pool_scores`, `model_perf_stats`, `rate_limit_observations` | Legacy; no longer written on the request path; their writer code is deleted in Phase 1; tables dropped in Phase 3 (000022). |
| `provider_models`, `admin_provider_keys`, `provider_rate_limits` | Legacy global admin discovery used by `/dashboard/admin/models`; untouched; not used for routing. |

## Phase 1 Migrations

### 000014_create_orgs

```sql
CREATE TABLE orgs (
  id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  name       TEXT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE TABLE org_members (
  org_id     UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  role       TEXT NOT NULL DEFAULT 'member' CHECK (role IN ('owner','admin','member')),
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  PRIMARY KEY (org_id, user_id)
);
CREATE UNIQUE INDEX org_members_one_org_per_user ON org_members(user_id);
ALTER TABLE invites ADD COLUMN org_id UUID REFERENCES orgs(id) ON DELETE CASCADE,
                    ADD COLUMN org_role TEXT CHECK (org_role IN ('admin','member'));
-- Backfill: one org per existing user, user is owner.
-- (PL/pgSQL DO block: for each user, INSERT orgs(name = users.email) RETURNING id; INSERT org_members(org_id, user_id, 'owner'))
```

Assumed: one org per user in Phase 1–3 (enforced by the unique index on `org_members.user_id`). Multi-org membership would drop that index and add an org switcher; not planned.

### 000015_create_service_tokens

```sql
CREATE TABLE service_tokens (
  id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  org_id       UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  name         TEXT NOT NULL,                       -- e.g. "billing-worker"
  token_prefix TEXT NOT NULL,                       -- first 12 chars after the scheme prefix; display + legacy lookup
  token_hash   TEXT NOT NULL UNIQUE,                -- sha256 hex (new) or bcrypt (legacy)
  hash_alg     TEXT NOT NULL DEFAULT 'sha256' CHECK (hash_alg IN ('sha256','bcrypt')),
  created_by   UUID REFERENCES users(id) ON DELETE SET NULL,
  last_used_at TIMESTAMPTZ,
  revoked_at   TIMESTAMPTZ,
  revoked_by   UUID REFERENCES users(id) ON DELETE SET NULL,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX service_tokens_org_name_live ON service_tokens(org_id, name) WHERE revoked_at IS NULL;
CREATE INDEX service_tokens_prefix_legacy ON service_tokens(token_prefix) WHERE hash_alg = 'bcrypt';
CREATE INDEX service_tokens_org ON service_tokens(org_id, created_at DESC);
ALTER TABLE users ALTER COLUMN zer0_key_hash DROP NOT NULL,
                  ALTER COLUMN zer0_key_prefix DROP NOT NULL;
-- Backfill legacy keys so existing zer0:sk- callers keep working:
INSERT INTO service_tokens (org_id, name, token_prefix, token_hash, hash_alg, created_by)
SELECT m.org_id, 'legacy-default', u.zer0_key_prefix, u.zer0_key_hash, 'bcrypt', u.id
FROM users u JOIN org_members m ON m.user_id = u.id
WHERE u.zer0_key_hash IS NOT NULL AND u.zer0_key_hash <> '$2a$12$dummy';
```

Assumed: existing `zer0:sk-` keys are migrated into `service_tokens` as `legacy-default` (bcrypt) and keep working until revoked in the dashboard; no new bcrypt tokens are ever created.

### 000016_org_provider_routing

```sql
ALTER TABLE provider_keys ADD COLUMN org_id UUID REFERENCES orgs(id) ON DELETE CASCADE,
                          ADD COLUMN position INT NOT NULL DEFAULT 0;
UPDATE provider_keys k SET org_id = m.org_id FROM org_members m WHERE m.user_id = k.user_id;
ALTER TABLE provider_keys ALTER COLUMN org_id SET NOT NULL;
-- position backfill: row_number() OVER (PARTITION BY org_id, provider ORDER BY created_at) - 1
CREATE INDEX provider_keys_org_provider_pos ON provider_keys(org_id, provider, position);
CREATE UNIQUE INDEX provider_keys_org_provider_label ON provider_keys(org_id, provider, label) WHERE status <> 'disabled';

CREATE TABLE org_provider_priority (
  org_id     UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  provider   TEXT NOT NULL,
  position   INT  NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  PRIMARY KEY (org_id, provider),
  UNIQUE (org_id, position)
);
-- Backfill: per org, distinct providers of non-disabled keys, alphabetical, positions 0..n-1.
```

Rules:
- Priority and key order are replaced as a whole by `PUT /api/routing/priority` in one transaction (DELETE then INSERT for priority; UPDATE positions for keys), so the unique constraint never conflicts mid-update.
- A provider that has keys but no priority row is appended after ranked providers in alphabetical order. Assumed.
- A newly added key gets `position = max(position)+1` within its org+provider.

### 000017_org_model_catalog

```sql
CREATE TABLE org_model_catalog (
  id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  org_id               UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  canonical_model      TEXT NOT NULL,
  provider             TEXT NOT NULL,
  provider_model_id    TEXT NOT NULL,
  kind                 TEXT NOT NULL DEFAULT 'chat' CHECK (kind IN ('chat','embedding','image','audio','other')),  -- Phase 1 created it with ('chat','embedding'); P2 000020 widens it. 'chat' rows are served by /v1/chat/completions, 'embedding' rows (on providers with an embeddings adapter) by /v1/embeddings (SMA-160); others exist for the catalog page filter
  source               TEXT NOT NULL DEFAULT 'discovered' CHECK (source IN ('discovered','on_demand','manual')),
  context_window       INT,
  input_cost_per_mtok  NUMERIC(20,8),
  output_cost_per_mtok NUMERIC(20,8),
  is_available         BOOLEAN NOT NULL DEFAULT true,
  first_seen_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  last_seen_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  UNIQUE (org_id, provider, provider_model_id)
);
CREATE INDEX org_model_catalog_lookup ON org_model_catalog(org_id, canonical_model) WHERE is_available;

CREATE TABLE org_catalog_refreshes (
  org_id            UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  provider          TEXT NOT NULL,
  last_refreshed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  last_status       TEXT NOT NULL,          -- ok | error
  last_error_class  TEXT,                   -- providers.ErrorClass on error
  model_count       INT NOT NULL DEFAULT 0,
  PRIMARY KEY (org_id, provider)
);
```

Rules:
- A discovery run for (org, provider) upserts every listed model (`is_available = true, last_seen_at = NOW()`) and sets `is_available = false` for that org+provider's rows not in the listing.
- The catalog is per org because model visibility depends on the key (e.g. OpenRouter free vs paid, Groq org-specific models).
- When an attempt returns `model_unavailable`, that single row is set `is_available = false` until the next discovery run.

### 000018_request_log_org

```sql
ALTER TABLE request_metadata
  ALTER COLUMN user_id DROP NOT NULL,
  ADD COLUMN org_id             UUID REFERENCES orgs(id) ON DELETE CASCADE,
  ADD COLUMN service_token_id   UUID REFERENCES service_tokens(id) ON DELETE SET NULL,
  ADD COLUMN canonical_model    TEXT,
  ADD COLUMN provider_key_label TEXT,
  ADD COLUMN attempt_count      SMALLINT NOT NULL DEFAULT 0,
  ADD COLUMN http_status        SMALLINT,
  ADD COLUMN error_code         TEXT,           -- final router0 code: rate_limited, insufficient_credits, ...
  ADD COLUMN stream             BOOLEAN NOT NULL DEFAULT false;
CREATE INDEX request_metadata_org_created ON request_metadata(org_id, created_at DESC);
CREATE UNIQUE INDEX request_metadata_request_id ON request_metadata(zer0_request_id) WHERE zer0_request_id IS NOT NULL;

ALTER TABLE request_attempts
  ALTER COLUMN user_id DROP NOT NULL,
  ADD COLUMN org_id              UUID REFERENCES orgs(id) ON DELETE CASCADE,
  ADD COLUMN provider_key_label  TEXT,
  ADD COLUMN outcome             TEXT NOT NULL DEFAULT 'error' CHECK (outcome IN ('success','error','skipped')),
  ADD COLUMN skip_reason         TEXT,          -- rate_limited | credits_exhausted | transient_cooldown | budget_exhausted
  ADD COLUMN retry_after_s       INT,
  ADD COLUMN provider_error_code TEXT;          -- provider's structured code/type, ≤200 chars
UPDATE request_attempts SET outcome = CASE WHEN status = 'success' THEN 'success' ELSE 'error' END;
```

Column meanings in router0:
- `request_metadata.provider` / `model` = winning provider and its `provider_model_id` (`'none'` when all failed); `canonical_model` = resolved canonical name (or the raw requested name when not found).
- `request_metadata.status` = `success` | `error`.
- `request_attempts.model` = `provider_model_id`; `error_class` = `providers.ErrorClass`; `provider_error_code` = provider error code/type (≤ 200 chars); `error_message` = the provider's error message text, sanitised (secrets redacted, ≤ 500 bytes; SMA-162), never the raw body.
- Retention: indefinite; nothing prunes the request log (see Request log schema › Retention).

### 000019_provider_key_state

Holds per-key cooldown / exhausted state. Postgres is the source of truth; `internal/keystate` keeps a 2 s write-through in-memory read cache in front of it.

```sql
CREATE TABLE provider_key_state (
  provider_key_id   UUID NOT NULL REFERENCES provider_keys(id) ON DELETE CASCADE,
  org_id            UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  kind              TEXT NOT NULL CHECK (kind IN ('rate_limited','credits_exhausted','transient_cooldown','budget_exhausted')),
  scope_model       TEXT NOT NULL DEFAULT '',   -- provider_model_id for rate_limited; '' = whole key
  until_at          TIMESTAMPTZ NOT NULL,       -- cooldown_until / exhausted_until
  reason            TEXT,                       -- provider_429, provider_402, provider_code:<code>, balance_poll, budget
  last_error_class  TEXT,                       -- providers.ErrorClass that caused it
  updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  PRIMARY KEY (provider_key_id, kind, scope_model)
);
CREATE INDEX provider_key_state_until ON provider_key_state(until_at);
```

Rules:
- `Mark` = `INSERT … ON CONFLICT (provider_key_id, kind, scope_model) DO UPDATE SET until_at = GREATEST(provider_key_state.until_at, EXCLUDED.until_at), reason = EXCLUDED.reason, last_error_class = EXCLUDED.last_error_class, updated_at = NOW()` (PG 9.5+), then update the local cache.
- `CheckMany` = one `SELECT … WHERE provider_key_id = ANY($1) AND until_at > NOW()` per request (cache hit → no query).
- A row is active only while `until_at > NOW()`; expired rows are ignored and deleted by `keystate.Sweep` (`DELETE … WHERE until_at < NOW() - INTERVAL '1 hour'`), which `main.go` runs hourly.
- Rate-limit state is per key **and model**, because providers such as Groq limit per model. Credits and transient states are per key (`scope_model = ''`).
- Auth failures are not stored here. They set `provider_keys.status = 'error'`, `last_test_result = 'auth_error'`, which removes the key from plans until a successful `POST /api/keys/{id}/test`.
- (P3) Reset-state = `DELETE FROM provider_key_state WHERE provider_key_id = $1` + cache invalidation.

## Phase 2 Migration

### 000020_org_model_aliases

```sql
CREATE TABLE org_model_aliases (
  org_id          UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  alias           TEXT NOT NULL,          -- stored lowercased, e.g. "fast", "smart", "gpt-4o"
  canonical_model TEXT NOT NULL,
  created_by      UUID REFERENCES users(id) ON DELETE SET NULL,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  PRIMARY KEY (org_id, alias)
);
```

The same migration widens the kind constraint so non-chat models can be stored and filtered:

```sql
DO $$ DECLARE c TEXT; BEGIN
  SELECT conname INTO c FROM pg_constraint
   WHERE conrelid = 'org_model_catalog'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  IF c IS NOT NULL THEN EXECUTE format('ALTER TABLE org_model_catalog DROP CONSTRAINT %I', c); END IF;
END $$;
ALTER TABLE org_model_catalog ADD CONSTRAINT org_model_catalog_kind_check
  CHECK (kind IN ('chat','embedding','image','audio','other'));
```

The down migration deletes rows whose kind is not `chat`/`embedding` and restores the original constraint. Existing rows are unchanged (they are `chat` or `embedding`); the next refresh re-classifies and fills in the new kinds. Gemini keeps provider id `google` and Mesh API uses the new provider id `meshapi` (plain text column, no migration needed; see provider-adapters.md).

## Multi-step alias routing (SMA-129)

### 000027_alias_routing

```sql
ALTER TABLE org_model_catalog
  ADD COLUMN supports_vision BOOLEAN,   -- NULL = unknown; from the provider listing on each refresh
  ADD COLUMN supports_tools  BOOLEAN,
  ADD COLUMN supports_json   BOOLEAN;

ALTER TABLE org_model_aliases
  ADD COLUMN description  TEXT NOT NULL DEFAULT '',
  ADD COLUMN capabilities TEXT[] NOT NULL DEFAULT '{chat}',   -- CHECK ⊆ {chat,vision,tools,json,embedding}
  ADD COLUMN strategy     TEXT NOT NULL DEFAULT 'ordered',    -- validated against the routing strategy registry, no CHECK
  ADD COLUMN updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW();
-- canonical_model stays and always equals the first step's model.

CREATE TABLE org_model_alias_steps (
  org_id   UUID NOT NULL,
  alias    TEXT NOT NULL,
  position INT  NOT NULL CHECK (position >= 0),   -- 0-based; what X-Router0-Alias-Step reports
  provider TEXT,                                  -- NULL = any provider, in org provider order
  model    TEXT NOT NULL,                         -- canonical model id
  weight   INT  NOT NULL DEFAULT 1 CHECK (weight >= 0),
  PRIMARY KEY (org_id, alias, position),
  FOREIGN KEY (org_id, alias) REFERENCES org_model_aliases (org_id, alias) ON DELETE CASCADE ON UPDATE CASCADE
);

ALTER TABLE request_metadata ADD COLUMN alias TEXT, ADD COLUMN alias_step SMALLINT;   -- NULL for plain models
ALTER TABLE request_attempts ADD COLUMN alias_step SMALLINT;
```

Backfill: every existing alias gets one step `(position 0, provider NULL, model = canonical_model, weight 1)`, `strategy = 'ordered'`, and capabilities `chat` plus each of `vision`, `tools`, `json` that its model is not known to lack (no available chat row says `false`). At migration time no row has flags, so that is all four, which keeps every request that works through an alias today working (model-catalog.md › Aliases). Writes replace an alias's steps in one transaction (delete, then insert in order).

The down migration drops the steps table, the new alias, catalog and request-log columns; each alias keeps its `canonical_model` (= its first step), so it is a single-target alias again.

## Analytics and pricing (SMA-159)

### 000028_analytics_pricing

```sql
ALTER TABLE request_metadata
  ADD COLUMN cost_source TEXT CHECK (cost_source IN ('provider','catalog','table','unknown')),  -- NULL = nothing to price
  ADD COLUMN ttft_ms INT;                                       -- streamed requests: ms to the first upstream chunk
CREATE INDEX request_metadata_org_token_created ON request_metadata (org_id, service_token_id, created_at DESC);
CREATE INDEX request_attempts_org_created ON request_attempts (org_id, created_at DESC);
-- Catalog prices must come from a provider listing: clear router0's own static prices that adapters wrote for
-- google/groq/nvidia (now in the built-in table) and any anthropic/meshapi values.
UPDATE org_model_catalog SET input_cost_per_mtok = NULL, output_cost_per_mtok = NULL
 WHERE provider IN ('google','groq','nvidia','anthropic','meshapi');
CREATE TABLE cost_backfills (name TEXT PRIMARY KEY, started_at TIMESTAMPTZ, finished_at TIMESTAMPTZ,
  status TEXT,            -- running | done | partial (skipped; retried at next start)
  rows_changed BIGINT, summary JSONB);
```

Down drops the columns, indexes and table; cleared catalog prices are not restored.

## Embeddings (SMA-160)

### 000029_request_kind

```sql
ALTER TABLE request_metadata
  ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'chat' CHECK (kind IN ('chat','embedding'));
```

Which endpoint a request used. Existing rows are chat completions; the constant default makes the change metadata-only (no table rewrite, PostgreSQL 11+). Down drops the column. Embedding requests log `input_tokens` = the provider's `usage.prompt_tokens`, `output_tokens` = 0, `stream` = false, and are priced by input tokens like any request (Cost Estimation). Analytics, the request log API and the MCP usage tools filter (`kind`) and group (`group_by=kind`) by it.

## Web search (Phase 10)

### 000031_request_kind_search

```sql
-- up: look the CHECK up in pg_constraint (as 000020 does) and drop it, then:
ALTER TABLE request_metadata ADD CONSTRAINT request_metadata_kind_check
  CHECK (kind IN ('chat','embedding','search'));
-- down: search rows must go before the narrower CHECK can come back:
UPDATE request_metadata SET kind = 'chat' WHERE kind = 'search';
-- then drop the constraint the same way and add CHECK (kind IN ('chat','embedding')).
```

The down migration relabels search rows instead of deleting them: the spend counters are rebuilt hourly from this table (credit-tracking.md), so deleting rows would lower this month's key and token spend. They stay recognisable by `canonical_model = 'web-search'`; a later up does not restore their kind.

A search row has `canonical_model = 'web-search'`, `provider` = the serving search provider, `model` = its search mode (`search-basic` for Tavily; the Claude model id in Phase 11), `input_tokens` = `output_tokens` = 0 (Tavily), `stream` = false, `alias` NULL. The query, options, results and result count are not stored; the one exception is the country code in the adapter's own "no name for this country" error message. No table or column is added; `org_model_catalog` gets no rows for a search-only provider.

### Request log schema (stable, export-ready)

One row per inference request in `request_metadata`, one row per considered candidate (tried or skipped) in `request_attempts`, joined on `zer0_request_id` (+ `org_id`). Columns are only ever added; names and meanings below are stable for an export (BigQuery or other). Prompts, responses, provider error bodies and keys are never stored.

`request_metadata` (request level):

| Column | Type | Meaning |
|---|---|---|
| `created_at` | timestamptz | when the request was logged (end of the request) |
| `org_id` | uuid | org |
| `service_token_id` | uuid | calling service token (the agent); name in `service_tokens.name` (NULL after token deletion) |
| `zer0_request_id` | text | router0 request id `r0-…` (`X-Router0-Request-Id`) |
| `canonical_model` | text | resolved canonical model (or the requested name when unresolved) |
| `alias` / `alias_step` | text / smallint | requested alias and the 0-based step that served it (NULL for plain models) |
| `provider` | text | serving provider, `none` when nothing served it |
| `model` | text | the serving provider's model id |
| `provider_key_id` / `provider_key_label` | uuid / text | serving key (never key material) |
| `status` | text | `success` \| `error` |
| `http_status` / `error_code` | smallint / text | what the caller received; router0 error code on errors |
| `attempt_count` | smallint | candidates tried or skipped (> 1 = failover) |
| `input_tokens` / `output_tokens` | int | provider-reported usage |
| `estimated_cost_usd` (= `cost_usd`) | numeric(14,8) | cost estimate, see Cost Estimation |
| `cost_source` | text | `provider` \| `catalog` \| `table` \| `unknown`; NULL = nothing to price |
| `latency_ms` | int | end-to-end, request received to last byte |
| `ttft_ms` | int | streamed requests: request received to the first upstream chunk (NULL when not streamed or nothing served) |
| `stream` | boolean | streamed request |
| `kind` | text | `chat` (`/v1/chat/completions`) \| `embedding` (`/v1/embeddings`) \| `search` (`/v1/search`, Phase 10); SMA-160, older rows `chat` |

`request_attempts` (attempt level): `zer0_request_id`, `org_id`, `attempt_order`, `alias_step`, `provider`, `model` (provider model id), `provider_key_id`, `provider_key_label`, `outcome` (`success`/`error`/`skipped`), `error_class` (router0 class), `skip_reason`, `provider_error_code` (provider's structured code, ≤ 200 chars), `http_status`, `retry_after_s`, `latency_ms`, `created_at`.

Daily summary tables are not needed: every analytics query reads these two tables through the `(org_id, created_at)` and `(org_id, service_token_id, created_at)` indexes and is fast at current volume (about a thousand requests a day in December 2026). Add a daily rollup keyed by (org, day, token, model, provider, alias) if a 30-day query passes ~1 s.

**Retention.** Nothing prunes the request log: no job deletes `request_metadata` or `request_attempts` rows (the only periodic delete is `provider_key_state`, expired cooldowns). History is removed only by cascade: deleting an org deletes its request log (`ON DELETE CASCADE`), and a deleted service token leaves its requests with `service_token_id` NULL (`ON DELETE SET NULL`); tokens are revoked, not deleted, by the API.

## Phase 3 Migrations

### 000021_key_budgets_balances

```sql
ALTER TABLE provider_keys ADD COLUMN monthly_budget_usd NUMERIC(12,4);   -- NULL = no budget
CREATE TABLE provider_key_balances (
  provider_key_id UUID PRIMARY KEY REFERENCES provider_keys(id) ON DELETE CASCADE,
  org_id          UUID NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
  remaining_usd   NUMERIC(14,6),          -- NULL = provider reports unlimited
  limit_usd       NUMERIC(14,6),
  usage_usd       NUMERIC(14,6),
  status          TEXT NOT NULL,          -- ok | exhausted | error | unsupported
  polled_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE TABLE provider_key_spend (
  provider_key_id UUID NOT NULL REFERENCES provider_keys(id) ON DELETE CASCADE,
  month           DATE NOT NULL,          -- first day of the UTC month
  spend_micro_usd BIGINT NOT NULL DEFAULT 0,
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  PRIMARY KEY (provider_key_id, month)
);
```

### 000022_drop_legacy_pool

Drops `pool_scores`, `model_perf_stats`, `rate_limit_observations` (legacy code that wrote them is deleted in Phase 1). Down migration recreates them empty.

## PostgreSQL Compatibility

Target: PostgreSQL 14 (developer's local Homebrew `postgresql@14`) and newer. All existing migrations (000001–000013) and every planned one (000014–000022) were checked. They use only: `gen_random_uuid()` (core since PG 13), partial and unique indexes, `CHECK`, `ON CONFLICT`, `ADD COLUMN IF NOT EXISTS`, `DO $$ … $$` PL/pgSQL blocks, and window functions. No PG 15+ features are used (`MERGE`, `UNIQUE NULLS NOT DISTINCT`, SQL/JSON `JSON_TABLE`/`IS JSON`, `security_invoker` views). Nothing was flagged. Rule for future migrations: do not use PG 15+ syntax.

## In-Memory State (per process, not persisted)

| State | Where | TTL / bound | Phase |
|-------|-------|-------------|-------|
| Service-token cache `sha256 → {org_id, token_id, name}` | `internal/tokens` (uses `internal/cache`) | 30 s TTL, 10 000 entries LRU; entry deleted immediately on revoke by this process | 1 |
| Key-state read cache | `internal/keystate` | 2 s TTL; write-through on `Mark` | 1 |
| Catalog refresh mutex per (org, provider) | `internal/catalog` | held for the refresh (≤ 30 s); skips if already running | 1 |
| `last_used_at` write throttle per token | `internal/tokens` | 1 min | 1 |
| On-demand miss debounce per (org, canonical) | `internal/catalog` | 60 s | 2 |
| Month spend cache per key | `internal/keystate` | 5 s; source of truth `provider_key_spend` | 3 |

Assumed: single instance is the deployment target. With several instances, Postgres stays correct. In-memory staleness is bounded by the TTLs above: key state ≤ 2 s; token revocation ≤ 30 s on instances other than the one that handled the revoke. Two instances may refresh the same catalog concurrently; the upserts are idempotent.

The legacy pool-router rate-limit counters and pool state are dropped, not ported. Fixed-priority routing does not need them; anything that must persist (cooldowns, spend) is in Postgres.

## Data Lifecycle

- **Org:** created at registration (invite without `org_id`) with the registrant as `owner`. Never deleted through the UI.
- **Service token:** created by an org owner/admin; full token shown once; revocation sets `revoked_at` and evicts the token from this process's cache, so it takes effect on the next request on this instance and within 30 s on any other instance.
- **Provider key:** created/disabled by org owner/admin; disabling removes it from plans immediately (plans are built per request).
- **Catalog rows:** written by discovery (on key add, on `POST /api/catalog/refresh`, every 6 h, and in Phase 2 on demand); flagged unavailable, never hard-deleted.
- **Request metadata / attempts:** insert-only, async after the response completes; never contain prompt or response content.

## Cost Estimation (SMA-159)

`internal/pricing` prices every request; the first available source wins and is stored in `request_metadata.cost_source`:

| `cost_source` | Where the price comes from |
|---|---|
| `provider` | the cost the provider reported in its response (`usage.cost` or a top-level/streamed-chunk `cost`, number or numeric string; OpenRouter, and Mesh API on streamed chunks per its SDK) |
| `catalog` | the per-model list price from the provider's own model listing, stored in `org_model_catalog.input_cost_per_mtok` / `output_cost_per_mtok` (Mesh API `pricing.prompt_usd_per_1m`/`_per_1k`, OpenRouter, Together) |
| `table` | router0's built-in table of vendor list prices (`internal/pricing/pricing.go`, sources and date in the file). Keyed by canonical model, so a reseller without a listed price is estimated at the vendor's list price; provider-specific entries (`groq:…`, `nvidia:…`) win. Supports prompt-length tiers (Claude Haiku 5.5 over 100K input tokens, Gemini 3.1 Pro over 200K) and dated prices (Gemini 3.6/3.8 Flash from 2027-01-01). |
| `unknown` | no price anywhere: cost 0, shown as **unpriced** (dashboard, MCP `unpriced_requests`), never as $0 |
| NULL | nothing to price (no tokens, e.g. a request that failed before any provider answered) |

`estimated_cost_usd` (= `cost_usd`) = input × in-price + output × out-price per million (embedding requests have no output tokens; the table has OpenAI's `text-embedding-3-small` / `-3-large` / `ada-002` input prices). Cached-token discounts are not modelled (router0 does not record cached tokens), so estimates for heavily cached workloads are high. Budgets (`provider_key_spend`, `service_token_spend`) add successful requests' estimates. For streaming, adapters send `stream_options: {"include_usage": true}` so token counts come from the provider's final usage chunk.

**Web search (Phase 10).** Tavily bills credits, not tokens, so a search is priced by `pricing.Search(provider, credits)`: the credits Tavily reports in `usage.credits` (1 when the field is missing: a basic search) × $0.008, Tavily's pay-as-you-go list price. `cost_source = 'table'`, because the credits come from the provider but the price is router0's. Such a row has a cost and no tokens: it is never `unknown` (unpriced), it counts towards key and token budgets, and the backfill below never touches it (it only revisits rows with tokens). It is an estimate: the free plan (1,000 credits a month) costs nothing and monthly plans cost less per credit.

**Backfill.** `metadata.Backfill` (`internal/metadata/backfill.go`, version `2026-12-sma159`) re-prices rows with tokens whose `cost_source` is NULL (logged before 000028) or `unknown`: catalog price, else the table (the price in force at the group's latest request); with no price it keeps an old non-zero estimate (source `catalog`) or marks `unknown`. Provider-reported, catalog and table prices recorded since are never touched. The gateway runs it once at start-up, before serving, after a synchronous refresh of the catalogs whose listings carry prices (if a refresh fails it is skipped and retried at the next start), then rebuilds this month's spend counters. Each run is recorded in `cost_backfills` (before/after totals per org, all time and this month; every re-priced (org, provider, model) group; groups without a price; keys/tokens whose corrected month spend reached their budget) and logged (`cost backfill: …`). Hourly, stragglers (rows an older revision wrote during a rollout, unknown rows whose model has since gained a price) are re-priced the same way; a record is written only when something changed.
