-- SMA-159: cost provenance, time to first token, analytics indexes, cost backfill log.

-- Where a request's estimated_cost_usd came from: provider (reported in the
-- response), catalog (the provider's own model listing), table (router0's
-- built-in list prices) or unknown (no price; cost 0, shown as "unpriced").
-- NULL = nothing to price (no tokens), or a row logged before this migration
-- that the cost backfill has not re-priced yet.
ALTER TABLE request_metadata
  ADD COLUMN IF NOT EXISTS cost_source TEXT
    CHECK (cost_source IN ('provider','catalog','table','unknown')),
  ADD COLUMN IF NOT EXISTS ttft_ms INT;   -- streamed requests: ms to the first upstream chunk

-- Analytics filters by service token and reads attempts by time.
CREATE INDEX IF NOT EXISTS request_metadata_org_token_created
  ON request_metadata (org_id, service_token_id, created_at DESC);
CREATE INDEX IF NOT EXISTS request_attempts_org_created
  ON request_attempts (org_id, created_at DESC);

-- Catalog prices must come from the provider's listing. Google, Groq and NVIDIA
-- rows carried router0's own static prices (written by the adapters, which no
-- longer do so; those prices are now in the built-in table), Anthropic and
-- Mesh API rows none. Clear them; the next catalog refresh fills Mesh API prices
-- from its listing.
UPDATE org_model_catalog
   SET input_cost_per_mtok = NULL, output_cost_per_mtok = NULL
 WHERE provider IN ('google', 'groq', 'nvidia', 'anthropic', 'meshapi')
   AND (input_cost_per_mtok IS NOT NULL OR output_cost_per_mtok IS NOT NULL);

-- One row per cost backfill run (internal/metadata/backfill.go): what it changed.
CREATE TABLE IF NOT EXISTS cost_backfills (
  name         TEXT PRIMARY KEY,               -- backfill version, e.g. 2026-12-sma159
  started_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  finished_at  TIMESTAMPTZ,
  status       TEXT NOT NULL DEFAULT 'running', -- running | done | partial
  rows_changed BIGINT NOT NULL DEFAULT 0,
  summary      JSONB NOT NULL DEFAULT '{}'::jsonb
);
