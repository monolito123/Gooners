-- 0036: a Pix charge ends for certain, and a Pix nobody was waiting for goes back to its payer.

ALTER TABLE payment_intents
  ADD COLUMN pix_expires_at      TIMESTAMPTZ,                    -- the PSP takes no payment for the charge after this
  ADD COLUMN pix_open            BOOLEAN NOT NULL DEFAULT false, -- the PSP may still take one, as far as is known
  ADD COLUMN cancellation_reason TEXT;                           -- the caller's, expired or compliance
CREATE INDEX payment_intents_pix_open ON payment_intents (pix_expires_at) WHERE pix_open;

-- Charges nobody paid were never taken back from the PSP: the job closes them now.
UPDATE payment_intents SET pix_open = true, pix_expires_at = created_at + interval '30 minutes'
  WHERE pix_txid IS NOT NULL AND pix_e2e IS NULL AND status IN ('requires_action', 'canceled');

-- A Pix that paid a charge already canceled, or paid it a second time. It never reaches the
-- merchant: the PSP is asked to return it, under an ID that comes from the Pix itself.
CREATE TABLE pix_returns (
  id                TEXT        PRIMARY KEY,           -- pxr_…
  tenant_id         UUID        NOT NULL,
  payment_intent_id TEXT        NOT NULL REFERENCES payment_intents (id),
  end_to_end_id     TEXT        NOT NULL UNIQUE,
  devolucao_id      TEXT        NOT NULL,
  amount            BIGINT      NOT NULL CHECK (amount > 0),
  cause             TEXT        NOT NULL CHECK (cause IN ('canceled', 'paid_twice')),
  status            TEXT        NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'returned', 'failed')),
  failure_reason    TEXT,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX pix_returns_pending ON pix_returns (updated_at) WHERE status = 'pending';
CREATE INDEX pix_returns_by_intent ON pix_returns (payment_intent_id);

-- Up to when the PSP's list of received Pix has been read (one row: the PSP account is shared).
CREATE TABLE pix_cursor (
  one     BOOLEAN     PRIMARY KEY DEFAULT true CHECK (one),
  read_to TIMESTAMPTZ NOT NULL
);
