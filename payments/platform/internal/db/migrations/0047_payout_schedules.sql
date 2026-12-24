-- 0047: a merchant's standing payout (docs/02 §7.3): every day, week or month, what its balance has
-- above an amount goes to one Pix key. A merchant has one at a time; a new one ends the one before.
CREATE TABLE payout_schedules (
  id             TEXT        PRIMARY KEY,
  tenant_id      UUID        NOT NULL,
  merchant_id    TEXT        NOT NULL REFERENCES merchants (id),
  frequency      TEXT        NOT NULL CHECK (frequency IN ('daily', 'weekly', 'monthly')),
  weekday        SMALLINT    CHECK (weekday BETWEEN 1 AND 7),   -- weekly: 1 is Monday
  day            SMALLINT    CHECK (day BETWEEN 1 AND 31),      -- monthly: or the month's last day
  at             TEXT        NOT NULL CHECK (at ~ '^([01][0-9]|2[0-3]):[0-5][0-9]$'), -- in Brasília
  keep           BIGINT      NOT NULL CHECK (keep >= 0),        -- stays in the balance
  minimum        BIGINT      NOT NULL CHECK (minimum > 0),      -- less than this is not sent
  destination    JSONB       NOT NULL,
  created_by     TEXT        NOT NULL,                          -- device:…, api:…
  created_at     TIMESTAMPTZ NOT NULL,
  next_at        TIMESTAMPTZ,                                   -- moves in the transaction that takes the money
  last_at        TIMESTAMPTZ,
  last_payout_id TEXT REFERENCES payouts (id),
  skipped        TEXT CHECK (skipped IN ('below_minimum', 'payouts_frozen', 'merchant_not_active')), -- why the last one sent nothing
  refusals       INT         NOT NULL DEFAULT 0,                -- payouts the bank refused in a row
  ended_at       TIMESTAMPTZ,
  ended_reason   TEXT CHECK (ended_reason IN ('canceled', 'replaced', 'device_revoked', 'destination_refused', 'merchant_closed')),
  CHECK ((frequency = 'weekly') = (weekday IS NOT NULL)),
  CHECK ((frequency = 'monthly') = (day IS NOT NULL)),
  CHECK ((ended_at IS NULL) = (next_at IS NOT NULL)),
  CHECK ((ended_at IS NULL) = (ended_reason IS NULL))
);
CREATE UNIQUE INDEX payout_schedules_one ON payout_schedules (merchant_id) WHERE ended_at IS NULL;
CREATE INDEX payout_schedules_due ON payout_schedules (next_at) WHERE ended_at IS NULL;
CREATE INDEX payout_schedules_by_partner ON payout_schedules (tenant_id, created_at DESC, id DESC);

ALTER TABLE payouts ADD COLUMN schedule_id TEXT REFERENCES payout_schedules (id);

ALTER TABLE payout_schedules ENABLE ROW LEVEL SECURITY;
CREATE POLICY partner ON payout_schedules TO goonerspay_partner USING (tenant_id = current_setting('app.tenant')::uuid);
GRANT SELECT, INSERT, UPDATE ON payout_schedules TO goonerspay_partner;
