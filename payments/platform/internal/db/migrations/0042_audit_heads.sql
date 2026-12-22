-- 0042: the audit trail leaves the database every hour. The chain's head is signed and published (kind
-- 7716, docs/03 §6.3a), and its rows are copied to WORM storage in the same rhythm, not once a day.

-- Who knows the row before could test a guess about the next one against its published hash (that a
-- case was opened about them). So each new row has a random salt. Its digest also says how long each
-- field is: no character in one can move the border to the next. Rows from before keep their digest.
ALTER TABLE ops_audit ADD COLUMN salt TEXT;

DROP FUNCTION ops_audit_digest(TEXT, BIGINT, UUID, TEXT, TEXT, TEXT, JSONB, TIMESTAMPTZ);
CREATE FUNCTION ops_audit_digest(salt TEXT, prev TEXT, seq BIGINT, tenant UUID, actor TEXT, action TEXT, target TEXT, detail JSONB, at TIMESTAMPTZ)
RETURNS TEXT LANGUAGE sql STABLE AS $$
  SELECT encode(sha256(convert_to(CASE WHEN salt IS NULL THEN string_agg(f, '|' ORDER BY n)
      ELSE octet_length(salt) || ':' || salt || string_agg(octet_length(convert_to(f, 'UTF8')) || ':' || f, '' ORDER BY n) END, 'UTF8')), 'hex')
  FROM unnest(ARRAY[prev, seq::text, COALESCE(tenant::text, ''), actor, action, target, COALESCE(detail::text, 'null'),
    to_char(at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')]) WITH ORDINALITY AS t (f, n)
$$;

CREATE OR REPLACE FUNCTION ops_audit_chain() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  last_seq  BIGINT;
  last_hash TEXT;
BEGIN
  PERFORM pg_advisory_xact_lock(771500);
  SELECT seq, hash INTO last_seq, last_hash FROM ops_audit ORDER BY seq DESC LIMIT 1;
  NEW.seq := COALESCE(last_seq, 0) + 1;
  NEW.salt := replace(gen_random_uuid()::text || gen_random_uuid()::text, '-', '');
  NEW.prev_hash := COALESCE(last_hash, repeat('0', 64));
  NEW.hash := ops_audit_digest(NEW.salt, NEW.prev_hash, NEW.seq, NEW.tenant_id, NEW.actor, NEW.action, NEW.target, NEW.detail, NEW.at);
  RETURN NEW;
END $$;

-- The heads published, one at most each hour.
CREATE TABLE audit_heads (
  seq      BIGINT PRIMARY KEY,                             -- the last row it covers
  head     TEXT   NOT NULL,                                -- that row's hash
  event_id TEXT   NOT NULL UNIQUE REFERENCES nostr_events (id)
);

-- A copy is a stretch of the chain, whenever it was taken. Those of whole days stay as they are.
ALTER TABLE audit_exports DROP COLUMN day;
ALTER TABLE audit_exports ADD PRIMARY KEY (object_key);
