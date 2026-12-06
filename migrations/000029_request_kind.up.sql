-- SMA-160: /v1/embeddings. The request log records which endpoint a request
-- used: chat (/v1/chat/completions) or embedding (/v1/embeddings). Existing
-- rows are all chat completions. A constant default makes this a metadata-only
-- change (no table rewrite) on PostgreSQL 11+.
ALTER TABLE request_metadata
  ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'chat'
    CHECK (kind IN ('chat','embedding'));
