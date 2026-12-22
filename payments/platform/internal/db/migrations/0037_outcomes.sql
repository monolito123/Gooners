-- Outcomes that somebody else knows: a trade at an exchange, coins sent to an address, a payment
-- abroad, an order at B3. Each is written down, with the merchant's money set aside, before it is
-- asked for: an answer that never comes is asked about, not guessed (docs/09 §2.1).

-- fill is what the venue did, kept before it is booked, so that a retry books the same.
ALTER TABLE conversions DROP CONSTRAINT conversions_status_check;
ALTER TABLE conversions ADD CONSTRAINT conversions_status_check CHECK (status IN ('quoted', 'processing', 'executed', 'expired', 'failed'));
ALTER TABLE conversions
  ADD COLUMN ordered_units  BIGINT,                        -- asked of an exchange: the asset, in its lots
  ADD COLUMN provider_quote TEXT,                          -- the currency provider's quote
  ADD COLUMN asked_at       TIMESTAMPTZ,
  ADD COLUMN fill           JSONB,
  ADD COLUMN partial        BOOLEAN     NOT NULL DEFAULT false,
  ADD COLUMN reason         TEXT,                          -- why it failed, as the merchant reads it
  ADD COLUMN detail         TEXT,                          -- in the venue's words, for operators
  ADD COLUMN updated_at     TIMESTAMPTZ NOT NULL DEFAULT now();
CREATE INDEX conversions_open ON conversions (updated_at) WHERE status = 'processing';

ALTER TABLE asset_transfers DROP CONSTRAINT asset_transfers_status_check;
ALTER TABLE asset_transfers ADD CONSTRAINT asset_transfers_status_check CHECK (status IN ('processing', 'sent', 'failed'));
ALTER TABLE asset_transfers
  ADD COLUMN txid       TEXT,                              -- crypto: the transaction, once it is on the network
  ADD COLUMN venue_fee  BIGINT,                            -- what the venue charged, in the asset
  ADD COLUMN reason     TEXT,
  ADD COLUMN detail     TEXT,
  ADD COLUMN updated_at TIMESTAMPTZ NOT NULL DEFAULT now();
CREATE INDEX asset_transfers_open ON asset_transfers (updated_at) WHERE status = 'processing';
-- One withdrawal at the venue is one here: Kraken takes no reference of ours, so that one without an
-- answer is found by its amount and address, and must not be mistaken for another.
CREATE UNIQUE INDEX asset_transfers_by_ref ON asset_transfers (venue, venue_ref) WHERE venue_ref IS NOT NULL;

-- A credit from abroad whose reference no merchant has: given to one later, or sent back.
ALTER TABLE fx_credits ADD COLUMN returned_at TIMESTAMPTZ;

-- A payment seen on the network before its quote ended is honoured when it confirms (confirming).
-- Its coins are then sold (selling), attempt by attempt, until one is known to have gone through.
ALTER TABLE crypto_charges DROP CONSTRAINT crypto_charges_status_check;
ALTER TABLE crypto_charges ADD CONSTRAINT crypto_charges_status_check
  CHECK (status IN ('pending', 'confirming', 'selling', 'paid', 'expired', 'late', 'held', 'blocked'));
ALTER TABLE crypto_charges
  ADD COLUMN sale_attempt  INT         NOT NULL DEFAULT 0,
  ADD COLUMN sale_units    BIGINT,                         -- asked of the venue in the last attempt
  ADD COLUMN sale_asked_at TIMESTAMPTZ,                    -- null: no attempt is open
  ADD COLUMN sale_fill     JSONB,
  ADD COLUMN updated_at    TIMESTAMPTZ NOT NULL DEFAULT now();
DROP INDEX crypto_charges_match;
CREATE UNIQUE INDEX crypto_charges_match ON crypto_charges (exchange, asset, network, address, memo, units) WHERE status IN ('pending', 'confirming');
CREATE INDEX crypto_charges_open ON crypto_charges (updated_at) WHERE status IN ('confirming', 'selling');
CREATE INDEX crypto_charges_recent ON crypto_charges (expires_at);
CREATE INDEX crypto_charges_details ON crypto_charges (address, units);

-- When each venue's deposits were last read: a quote ends only when a payment made in time would
-- have been seen.
CREATE TABLE crypto_polls (
  exchange TEXT        NOT NULL,
  asset    VARCHAR(8)  NOT NULL,
  read_at  TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (exchange, asset)
);

-- decided_at is when a deposit's screening ended: cleared, or held for compliance. One without it
-- was interrupted, and is taken up again. resolution is what the coins became: a payment (applied),
-- a merchant's holding (credited), or nothing here (returned to who sent them).
ALTER TABLE crypto_deposits
  ADD COLUMN arrived_at  TIMESTAMPTZ,                      -- as the venue saw it
  ADD COLUMN decided_at  TIMESTAMPTZ,
  ADD COLUMN resolution  TEXT        CHECK (resolution IN ('applied', 'credited', 'returned')),
  ADD COLUMN resolved_at TIMESTAMPTZ,
  ADD COLUMN credited_to TEXT        REFERENCES merchants (id),
  ADD COLUMN updated_at  TIMESTAMPTZ NOT NULL DEFAULT now();
UPDATE crypto_deposits SET decided_at = created_at WHERE screening <> 'pending';
UPDATE crypto_deposits SET screening = 'unscreened' WHERE screening = 'pending';   -- decided from the start again
UPDATE crypto_deposits d SET resolution = 'applied', resolved_at = c.paid_at FROM crypto_charges c WHERE c.payment_intent_id = d.matched_to AND c.deposit_id = d.deposit_id AND c.status = 'paid';
-- pending is now only a deposit that did not clear and is being held.
ALTER TABLE crypto_deposits ALTER COLUMN screening SET DEFAULT 'unscreened';
CREATE INDEX crypto_deposits_undecided ON crypto_deposits (updated_at) WHERE decided_at IS NULL;

-- taken is what left the merchant when the order was asked for: a purchase's reais, or the cost of
-- the shares a sale took out of the position. legs is what became of each part of the order.
ALTER TABLE investment_orders DROP CONSTRAINT investment_orders_status_check;
ALTER TABLE investment_orders ADD CONSTRAINT investment_orders_status_check CHECK (status IN ('processing', 'executed', 'settled', 'failed'));
ALTER TABLE investment_orders
  ALTER COLUMN price DROP NOT NULL,                        -- of one that is processing or failed
  ALTER COLUMN gross SET DEFAULT 0,
  ALTER COLUMN fees SET DEFAULT 0,
  ALTER COLUMN broker_refs SET DEFAULT '{}',
  ADD COLUMN taken      BIGINT      NOT NULL DEFAULT 0,
  ADD COLUMN legs       JSONB       NOT NULL DEFAULT '[]',
  ADD COLUMN asked_at   TIMESTAMPTZ,
  ADD COLUMN partial    BOOLEAN     NOT NULL DEFAULT false,
  ADD COLUMN reason     TEXT,
  ADD COLUMN detail     TEXT,
  ADD COLUMN updated_at TIMESTAMPTZ NOT NULL DEFAULT now();
CREATE INDEX investment_orders_open ON investment_orders (updated_at) WHERE status = 'processing';
