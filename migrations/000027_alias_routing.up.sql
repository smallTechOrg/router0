-- SMA-129: multi-step alias routing.
--
-- An alias now holds a description, declared capabilities, a strategy and an
-- ordered list of steps (provider + model + weight). The catalog learns
-- per-model capability flags (NULL = unknown), and the request log records the
-- alias and the step that served each attempt.

-- Per-model capability flags, filled by discovery from provider metadata.
ALTER TABLE org_model_catalog
  ADD COLUMN IF NOT EXISTS supports_vision BOOLEAN,   -- NULL = unknown
  ADD COLUMN IF NOT EXISTS supports_tools  BOOLEAN,
  ADD COLUMN IF NOT EXISTS supports_json   BOOLEAN;

ALTER TABLE org_model_aliases
  ADD COLUMN IF NOT EXISTS description  TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS capabilities TEXT[] NOT NULL DEFAULT '{chat}',
  ADD COLUMN IF NOT EXISTS strategy     TEXT NOT NULL DEFAULT 'ordered',
  ADD COLUMN IF NOT EXISTS updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW();
-- strategy is validated by the gateway against its strategy registry
-- (internal/routing/strategy.go: ordered, round_robin, weighted), so a new
-- strategy needs no migration.
ALTER TABLE org_model_aliases
  ADD CONSTRAINT org_model_aliases_capabilities_check
    CHECK (capabilities <@ ARRAY['chat','vision','tools','json','embedding']::text[]);
-- canonical_model stays: it is the first step's model, kept in sync on every
-- write so /v1/models alias_of and older readers keep working.

CREATE TABLE IF NOT EXISTS org_model_alias_steps (
  org_id   UUID NOT NULL,
  alias    TEXT NOT NULL,
  position INT  NOT NULL CHECK (position >= 0),
  provider TEXT,                       -- NULL = any provider, in the org's provider order
  model    TEXT NOT NULL,              -- canonical model id
  weight   INT  NOT NULL DEFAULT 1 CHECK (weight >= 0),
  PRIMARY KEY (org_id, alias, position),
  FOREIGN KEY (org_id, alias) REFERENCES org_model_aliases (org_id, alias) ON DELETE CASCADE ON UPDATE CASCADE
);

-- Existing aliases keep behaving exactly as before: one step {any provider,
-- canonical_model}, strategy ordered. Capabilities: chat plus every chat
-- capability its model is not known to lack (no catalog row says "no"), so a
-- tool, image or JSON request that works through an alias today keeps working.
-- At migration time the catalog flags are all unknown, so this is all four.
INSERT INTO org_model_alias_steps (org_id, alias, position, provider, model, weight)
SELECT a.org_id, a.alias, 0, NULL, a.canonical_model, 1
  FROM org_model_aliases a
 WHERE NOT EXISTS (SELECT 1 FROM org_model_alias_steps s WHERE s.org_id = a.org_id AND s.alias = a.alias);

UPDATE org_model_aliases a SET capabilities = ARRAY['chat']
  || CASE WHEN EXISTS (SELECT 1 FROM org_model_catalog c WHERE c.org_id = a.org_id AND c.canonical_model = a.canonical_model
                         AND c.kind = 'chat' AND c.supports_vision IS NOT FALSE)
            OR NOT EXISTS (SELECT 1 FROM org_model_catalog c WHERE c.org_id = a.org_id AND c.canonical_model = a.canonical_model AND c.kind = 'chat')
          THEN ARRAY['vision'] ELSE ARRAY[]::text[] END
  || CASE WHEN EXISTS (SELECT 1 FROM org_model_catalog c WHERE c.org_id = a.org_id AND c.canonical_model = a.canonical_model
                         AND c.kind = 'chat' AND c.supports_tools IS NOT FALSE)
            OR NOT EXISTS (SELECT 1 FROM org_model_catalog c WHERE c.org_id = a.org_id AND c.canonical_model = a.canonical_model AND c.kind = 'chat')
          THEN ARRAY['tools'] ELSE ARRAY[]::text[] END
  || CASE WHEN EXISTS (SELECT 1 FROM org_model_catalog c WHERE c.org_id = a.org_id AND c.canonical_model = a.canonical_model
                         AND c.kind = 'chat' AND c.supports_json IS NOT FALSE)
            OR NOT EXISTS (SELECT 1 FROM org_model_catalog c WHERE c.org_id = a.org_id AND c.canonical_model = a.canonical_model AND c.kind = 'chat')
          THEN ARRAY['json'] ELSE ARRAY[]::text[] END;

-- Observability: which alias was requested and which step served (and, per
-- attempt, which step the candidate came from). NULL for plain model requests.
ALTER TABLE request_metadata
  ADD COLUMN IF NOT EXISTS alias      TEXT,
  ADD COLUMN IF NOT EXISTS alias_step SMALLINT;
ALTER TABLE request_attempts
  ADD COLUMN IF NOT EXISTS alias_step SMALLINT;
