-- 0044: Pix paid to static codes, which are made without the bank (by a shop's phone that has no
-- connection, or once for its counter), Pix nobody can place, and what a phone sells while offline.

-- Every shop's part of the txid in its static codes: GP and 50 bits of its ID's hash.
ALTER TABLE merchants ADD COLUMN pix_code TEXT;

CREATE FUNCTION merchant_pix_code(id TEXT) RETURNS TEXT LANGUAGE sql AS $$
  SELECT 'GP' || string_agg(substr('0123456789ABCDEFGHJKMNPQRSTVWXYZ', get_byte(h, i) % 32 + 1, 1), '' ORDER BY i)
  FROM (SELECT sha256(convert_to('goonerspay/v1/pix-code:' || id, 'UTF8')) AS h) AS x, generate_series(0, 9) AS i
$$;

CREATE FUNCTION merchants_set_pix_code() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  NEW.pix_code := merchant_pix_code(NEW.id);
  RETURN NEW;
END
$$;

CREATE TRIGGER merchants_pix_code BEFORE INSERT ON merchants FOR EACH ROW EXECUTE FUNCTION merchants_set_pix_code();
UPDATE merchants SET pix_code = merchant_pix_code(id);
CREATE UNIQUE INDEX merchants_by_pix_code ON merchants (pix_code);

-- The txid of the static code a sale was paid with. Many Pix may carry the same one, so it is not
-- a charge's txid (pix_txid), which only one payment has.
ALTER TABLE payment_intents ADD COLUMN pix_code_txid TEXT;
CREATE INDEX payment_intents_by_code_txid ON payment_intents (pix_code_txid, created_at DESC, id DESC) WHERE pix_code_txid IS NOT NULL;
CREATE INDEX payment_intents_by_e2e ON payment_intents (pix_e2e) WHERE pix_e2e IS NOT NULL;

-- A Pix that is no shop's as far as its txid says. Its money waits in the platform's own books until
-- operations say whose it is.
CREATE TABLE unidentified_pix (
  end_to_end_id     TEXT        PRIMARY KEY,
  txid              TEXT        NOT NULL DEFAULT '',
  amount            BIGINT      NOT NULL CHECK (amount > 0),
  returned          BIGINT      NOT NULL DEFAULT 0 CHECK (returned BETWEEN 0 AND amount), -- taken back while it waited
  paid_at           TIMESTAMPTZ NOT NULL,
  outcome           TEXT        CHECK (outcome IN ('credited', 'returned', 'own')),
  payment_intent_id TEXT        REFERENCES payment_intents (id), -- credited: the sale it became
  decided_at        TIMESTAMPTZ,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Such a Pix goes back to its payer as one that came too late does, but it paid nobody. A return the
-- payer's bank refused may be asked for once more.
ALTER TABLE pix_returns ALTER COLUMN payment_intent_id DROP NOT NULL;
ALTER TABLE pix_returns DROP CONSTRAINT pix_returns_cause_check;
ALTER TABLE pix_returns ADD CONSTRAINT pix_returns_cause_check CHECK (cause IN ('canceled', 'paid_twice', 'unidentified'));
ALTER TABLE pix_returns DROP CONSTRAINT pix_returns_end_to_end_id_key;
CREATE UNIQUE INDEX pix_returns_by_pix ON pix_returns (end_to_end_id) WHERE status <> 'failed';
CREATE INDEX pix_returns_by_e2e ON pix_returns (end_to_end_id);

-- What the day's summary and a sale's evidence read from the phones' journals: how much, when by the
-- phone's clock, and what the entry is about: a static code's txid, or the cash sale it takes back.
ALTER TABLE terminal_journal
  ADD COLUMN amount      BIGINT,
  ADD COLUMN happened_at TIMESTAMPTZ,
  ADD COLUMN refers_to   TEXT;
CREATE INDEX terminal_journal_cash ON terminal_journal (merchant_id, happened_at) WHERE type = 'cash_sale';
CREATE INDEX terminal_journal_by_reference ON terminal_journal (refers_to) WHERE refers_to IS NOT NULL;
