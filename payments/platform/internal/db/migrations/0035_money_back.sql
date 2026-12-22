-- 0035: money that goes back, and payments a stopped process left halfway.

-- A refund is written down together with its money, before the network or the PSP is asked
-- (docs/02 §4.6): pending until one of them answers, then succeeded or failed.
ALTER TABLE refunds
  ADD COLUMN reason         TEXT,
  ADD COLUMN metadata       JSONB,
  ADD COLUMN failure_reason TEXT;
CREATE INDEX refunds_pending ON refunds (updated_at) WHERE status = 'pending';

-- Every time money of a sale went back to its customer, or came back from them, exactly once:
-- the day's statement counts these (docs/03 §6.1), and each will carry its own signed note.
CREATE TABLE adjustments (
  id                TEXT        PRIMARY KEY,            -- adj_…
  tenant_id         UUID        NOT NULL,
  merchant_id       TEXT        NOT NULL REFERENCES merchants (id),
  payment_intent_id TEXT        NOT NULL REFERENCES payment_intents (id),
  type              TEXT        NOT NULL CHECK (type IN ('refund', 'reversal', 'med_return', 'chargeback', 'chargeback_reversed')),
  subject           TEXT        NOT NULL,               -- refund:re_…, reversal:pi_…, med:<e2e>:<id>, chargeback:dp_…, chargeback_reversed:dp_…
  amount            BIGINT      NOT NULL CHECK (amount > 0),
  reason            TEXT,
  occurred_at       TIMESTAMPTZ NOT NULL,
  statement_date    DATE,                               -- the statement that counted it
  UNIQUE (tenant_id, subject)
);
CREATE INDEX adjustments_unstated ON adjustments (occurred_at) WHERE statement_date IS NULL;
CREATE INDEX adjustments_by_intent ON adjustments (payment_intent_id);

ALTER TABLE payment_intents
  ADD COLUMN receipt_input  JSONB,                      -- what the receipt will say, kept until it is signed
  ADD COLUMN statement_date DATE;                       -- the statement that lists the sale
CREATE INDEX payment_intents_unsigned ON payment_intents (captured_at) WHERE receipt_input IS NOT NULL;
CREATE INDEX payment_intents_processing ON payment_intents (updated_at) WHERE status = 'processing';

-- What the statements closed so far already counted: the sales, refunds and chargebacks of their
-- days. Cancelled sales, MED returns and chargebacks won were never counted, so they are left
-- for the next statement.
UPDATE payment_intents p SET statement_date = s.settle_date FROM settlements s
  WHERE s.merchant_id = p.merchant_id AND p.receipt_event_id = ANY (s.receipts);

INSERT INTO adjustments (id, tenant_id, merchant_id, payment_intent_id, type, subject, amount, occurred_at, statement_date)
  SELECT 'adj_' || substr(r.id, 4), r.tenant_id, p.merchant_id, p.id, 'refund', 'refund:' || r.id, r.amount, r.updated_at, t.log_date
  FROM refunds r JOIN payment_intents p ON p.id = r.payment_intent_id
  LEFT JOIN transparency_roots t ON t.log_date = (r.updated_at AT TIME ZONE 'America/Sao_Paulo')::date
  WHERE r.status = 'succeeded';
INSERT INTO adjustments (id, tenant_id, merchant_id, payment_intent_id, type, subject, amount, reason, occurred_at, statement_date)
  SELECT 'adj_' || substr(d.id, 4), d.tenant_id, d.merchant_id, d.payment_intent_id, 'chargeback', 'chargeback:' || d.id, d.amount, d.reason_code, d.created_at, t.log_date
  FROM disputes d LEFT JOIN transparency_roots t ON t.log_date = (d.created_at AT TIME ZONE 'America/Sao_Paulo')::date;
INSERT INTO adjustments (id, tenant_id, merchant_id, payment_intent_id, type, subject, amount, reason, occurred_at)
  SELECT 'adj_' || substr(d.id, 4) || 'W', d.tenant_id, d.merchant_id, d.payment_intent_id, 'chargeback_reversed', 'chargeback_reversed:' || d.id, d.amount, d.reason_code, e.at
  FROM disputes d JOIN dispute_events e ON e.dispute_id = d.id AND e.event = 'won';
INSERT INTO adjustments (id, tenant_id, merchant_id, payment_intent_id, type, subject, amount, occurred_at)
  SELECT 'adj_' || substr(p.id, 4), p.tenant_id, p.merchant_id, p.id, 'reversal', 'reversal:' || p.id, p.amount_captured, p.updated_at
  FROM payment_intents p WHERE p.status = 'canceled' AND p.captured_at IS NOT NULL AND p.amount_captured > 0;
INSERT INTO adjustments (id, tenant_id, merchant_id, payment_intent_id, type, subject, amount, occurred_at)
  SELECT 'adj_' || substr(j.journal_id, 4), j.tenant_id, p.merchant_id, p.id, 'med_return', j.idempotency_key,
    (SELECT sum(amount) FROM postings x WHERE x.tenant_id = j.tenant_id AND x.journal_id = j.journal_id AND x.direction = 'debit'), j.posted_at
  FROM journals j JOIN payment_intents p ON p.id = j.reference WHERE j.type = 'pix_med_return';

-- What a stopped process left open is looked for every minute.
CREATE INDEX authorizations_open ON authorizations (updated_at) WHERE status IN ('received', 'sent');
-- Idempotency keys are kept for 24 hours (docs/02 §1.4).
CREATE INDEX idempotency_keys_age ON idempotency_keys (created_at);
