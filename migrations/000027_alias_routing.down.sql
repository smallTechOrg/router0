ALTER TABLE request_attempts DROP COLUMN IF EXISTS alias_step;
ALTER TABLE request_metadata DROP COLUMN IF EXISTS alias_step, DROP COLUMN IF EXISTS alias;

-- An alias goes back to a single target: its first step's model (canonical_model
-- is kept in sync with it, so nothing to copy).
DROP TABLE IF EXISTS org_model_alias_steps;
ALTER TABLE org_model_aliases
  DROP CONSTRAINT IF EXISTS org_model_aliases_capabilities_check,
  DROP COLUMN IF EXISTS updated_at,
  DROP COLUMN IF EXISTS strategy,
  DROP COLUMN IF EXISTS capabilities,
  DROP COLUMN IF EXISTS description;

ALTER TABLE org_model_catalog
  DROP COLUMN IF EXISTS supports_json,
  DROP COLUMN IF EXISTS supports_tools,
  DROP COLUMN IF EXISTS supports_vision;
