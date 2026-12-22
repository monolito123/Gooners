-- 0034: Bitcoin dates the daily transparency roots (docs/03 §6.6). One OpenTimestamps proof per
-- root, over the root event's id: the calendars' promises, then the path to the block that
-- confirms one.
CREATE TABLE root_opentimestamps (
  log_date     DATE        PRIMARY KEY REFERENCES transparency_roots (log_date),
  proof        BYTEA,                                      -- a .ots file; NULL until a calendar answers
  block_height BIGINT,                                     -- NULL until Bitcoin confirms
  block_hash   TEXT,
  block_time   TIMESTAMPTZ,
  tried_at     TIMESTAMPTZ NOT NULL
);
