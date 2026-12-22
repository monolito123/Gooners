-- 0030: limits on what the platform advances (docs/07 §1.4): the rolling reserve, the reasons
-- that lower a merchant's risk tier, and the daily monitoring ratios (docs/01 §7.3).

-- A receivable is claimed before its money moves: by an advance, by its scheduled release, or by
-- the cancellation of its sale. So nothing pays it twice, and concurrent sales and payouts share
-- one exposure limit. Every release of a receivable posts under one key ("receivable:<id>"), so
-- the ledger refuses a second one whatever its route. A cancellation claims every receivable of
-- its sale, paid or not. A claim left behind by a process that stopped lapses at claimed_until:
-- if its journal was posted it is finished, and otherwise the receivable is free again.
ALTER TABLE receivables
  ADD COLUMN reserve       BIGINT      NOT NULL DEFAULT 0 CHECK (reserve >= 0), -- the advance's part held in the reserve
  ADD COLUMN claim         TEXT        CHECK (claim IN ('advance', 'scheduled', 'cancel')),
  ADD COLUMN claimed_until TIMESTAMPTZ,
  ADD CONSTRAINT receivables_claim CHECK ((claim IS NULL) = (claimed_until IS NULL));
CREATE INDEX receivables_claimed ON receivables (claimed_until) WHERE claimed_until IS NOT NULL;
CREATE INDEX receivables_advancing ON receivables (tenant_id, merchant_id) INCLUDE (amount) WHERE claim = 'advance';
CREATE INDEX receivables_exposure ON receivables (tenant_id, merchant_id, settles_on) INCLUDE (amount) WHERE status = 'advanced';
CREATE INDEX receivables_recent ON receivables (tenant_id, merchant_id, created_at) INCLUDE (amount, status);

-- The rolling reserve: one lot per advance that held one. Money a merchant owes that its wallet
-- cannot cover is taken from the oldest lots; the rest returns to the wallet on releases_on.
-- A lot's next journal is written down (move, move_amount, moves) before it is posted, so a
-- posting that was interrupted is finished, never lost or repeated.
CREATE TABLE reserve_lots (
  receivable_id BIGINT      PRIMARY KEY REFERENCES receivables (id),
  tenant_id     UUID        NOT NULL,
  merchant_id   TEXT        NOT NULL REFERENCES merchants (id),
  amount        BIGINT      NOT NULL CHECK (amount > 0),
  remaining     BIGINT      NOT NULL CHECK (remaining >= 0 AND remaining <= amount),
  releases_on   DATE        NOT NULL,
  move          TEXT        CHECK (move IN ('release', 'use', 'cancel')), -- cancel: its sale is being cancelled
  move_amount   BIGINT      CHECK (move_amount > 0),
  moves         INT         NOT NULL DEFAULT 0,  -- journals posted so far, for the next one's key
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK ((move IS NULL) = (move_amount IS NULL))
);
CREATE INDEX reserve_lots_open ON reserve_lots (tenant_id, merchant_id, releases_on) WHERE remaining > 0;
CREATE INDEX reserve_lots_due ON reserve_lots (releases_on) WHERE remaining > 0;
CREATE INDEX reserve_lots_moving ON reserve_lots (receivable_id) WHERE move IS NOT NULL;

-- Why a merchant's risk tier is lower than its plan's. Each open reason lowers it one level;
-- an operator clears a reason once it is dealt with.
CREATE TABLE risk_downgrades (
  id          TEXT        PRIMARY KEY,
  tenant_id   UUID        NOT NULL,
  merchant_id TEXT        NOT NULL REFERENCES merchants (id),
  reason      TEXT        NOT NULL CHECK (reason IN ('dispute_ratio', 'fraud_spike', 'ticket_shift', 'journal_fork', 'kyb_change')),
  detail      JSONB,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  cleared_at  TIMESTAMPTZ,
  cleared_by  TEXT,
  clear_note  TEXT
);
CREATE UNIQUE INDEX risk_downgrades_open ON risk_downgrades (merchant_id, reason) WHERE cleared_at IS NULL;

-- Each day's dispute ratios, for the merchants with a dispute in the 30 days before.
CREATE TABLE merchant_monitoring (
  tenant_id     UUID        NOT NULL,
  merchant_id   TEXT        NOT NULL REFERENCES merchants (id),
  programme     TEXT        NOT NULL,
  day           DATE        NOT NULL,
  disputes      BIGINT      NOT NULL,
  sales         BIGINT      NOT NULL,
  ratio_bps     BIGINT      NOT NULL,
  threshold_bps BIGINT      NOT NULL,
  level         TEXT        NOT NULL CHECK (level IN ('ok', 'watch', 'over')),
  PRIMARY KEY (tenant_id, merchant_id, programme, day)
);
CREATE INDEX merchant_monitoring_by_day ON merchant_monitoring (day, level);

-- The same for the whole platform, since schemes also monitor the acquirer's portfolio, and
-- the share of card attempts that look like card testing (Visa's enumeration measure).
CREATE TABLE platform_monitoring (
  programme TEXT   NOT NULL,
  day       DATE   NOT NULL,
  events    BIGINT NOT NULL,
  total     BIGINT NOT NULL,
  ratio_bps BIGINT NOT NULL,
  PRIMARY KEY (programme, day)
);
CREATE INDEX disputes_recent ON disputes (created_at);
CREATE INDEX risk_confirmed_fraud ON risk_assessments (reviewed_at) WHERE review_status = 'fraud';

-- When an active merchant's CNPJ registration was last read again (docs/07 §1.4, "KYB changes").
ALTER TABLE merchants ADD COLUMN registration_checked_at TIMESTAMPTZ;

-- Jobs that run once a day, by the day they last ran for.
CREATE TABLE daily_jobs (
  job    TEXT        NOT NULL,
  day    DATE        NOT NULL,
  ran_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (job, day)
);
