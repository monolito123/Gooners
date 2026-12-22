-- 0031: replacing a merchant's root key after it is lost or compromised (docs/03 §4.4).

-- Money leaves a merchant's accounts (payouts, payments abroad, crypto withdrawals, transfers)
-- only while no freeze is in force: a reason with no end, or one whose end has not come.
ALTER TABLE merchants ADD COLUMN payouts_frozen_reason TEXT CHECK (payouts_frozen_reason IN ('root_key_compromised', 'root_key_changed')),
  ADD COLUMN payouts_frozen_until TIMESTAMPTZ;

CREATE TABLE root_rebinds (
  id            TEXT        PRIMARY KEY,
  tenant_id     UUID        NOT NULL,
  merchant_id   TEXT        NOT NULL REFERENCES merchants (id),
  cause         TEXT        NOT NULL CHECK (cause IN ('lost', 'compromised')),
  status        TEXT        NOT NULL DEFAULT 'requested' CHECK (status IN ('requested', 'approved', 'rejected', 'completed')),
  old_root      CHAR(64)    NOT NULL,
  new_root      CHAR(64),
  verification  TEXT        NOT NULL,              -- how the representative was identified again
  requested_by  TEXT        NOT NULL,
  requested_at  TIMESTAMPTZ NOT NULL,
  decided_by    TEXT,
  decided_at    TIMESTAMPTZ,
  decision_note TEXT,
  completed_at  TIMESTAMPTZ,
  -- Four eyes: whoever asked for it can withdraw it, never approve it.
  CONSTRAINT root_rebinds_four_eyes CHECK (status IN ('requested', 'rejected') OR lower(decided_by) <> lower(requested_by))
);
CREATE UNIQUE INDEX root_rebinds_open ON root_rebinds (merchant_id) WHERE status IN ('requested', 'approved');
CREATE INDEX root_rebinds_by_merchant ON root_rebinds (merchant_id, requested_at);

-- The code that enrolls the phone bringing the new root key belongs to its rebind.
ALTER TABLE enrollment_codes ADD COLUMN rebind_id TEXT REFERENCES root_rebinds (id);
CREATE INDEX enrollment_codes_unused ON enrollment_codes (merchant_id) WHERE used_at IS NULL;
