-- SMA-284: /v1/search. The request log's kind gains search (web search).
DO $$ DECLARE c TEXT; BEGIN
  FOR c IN SELECT conname FROM pg_constraint
   WHERE conrelid = 'request_metadata'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%'
  LOOP
    EXECUTE format('ALTER TABLE request_metadata DROP CONSTRAINT %I', c);
  END LOOP;
END $$;
ALTER TABLE request_metadata ADD CONSTRAINT request_metadata_kind_check
  CHECK (kind IN ('chat','embedding','search'));
