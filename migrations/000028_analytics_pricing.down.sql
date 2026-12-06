DROP TABLE IF EXISTS cost_backfills;
DROP INDEX IF EXISTS request_attempts_org_created;
DROP INDEX IF EXISTS request_metadata_org_token_created;
ALTER TABLE request_metadata DROP COLUMN IF EXISTS ttft_ms, DROP COLUMN IF EXISTS cost_source;
-- Cleared catalog prices are not restored (the adapters no longer write them).
