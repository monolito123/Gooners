-- 0032: the kill switch (docs/05 §2.4): versions of the merchant apps, and of the card SDKs
-- inside them, that may not go on. PCI MPoC asks for one.

CREATE TABLE version_blocks (
  id           TEXT        PRIMARY KEY,
  component    TEXT        NOT NULL CHECK (component ~ '^[a-z0-9][a-z0-9-]{0,39}$'),  -- android, ios or a card SDK
  from_version TEXT        CHECK (from_version ~ '^\d{1,9}(\.\d{1,9}){0,3}$'),       -- absent: from the first one
  to_version   TEXT        CHECK (to_version ~ '^\d{1,9}(\.\d{1,9}){0,3}$'),         -- absent: and every later one
  effect       TEXT        NOT NULL CHECK (effect IN ('no_card', 'update')),
  reason       TEXT        NOT NULL,
  blocked_by   TEXT        NOT NULL,
  blocked_at   TIMESTAMPTZ NOT NULL,
  lifted_by    TEXT,
  lifted_at    TIMESTAMPTZ,
  lifted_note  TEXT,
  -- An app told to update needs a version to update to.
  CHECK (effect <> 'update' OR to_version IS NOT NULL AND component IN ('android', 'ios'))
);
CREATE INDEX version_blocks_in_force ON version_blocks (blocked_at) WHERE lifted_at IS NULL;

-- What each phone runs, as it said at its last login (GoonersPay-App).
ALTER TABLE devices ADD COLUMN app_versions TEXT, ADD COLUMN app_seen_at TIMESTAMPTZ;
