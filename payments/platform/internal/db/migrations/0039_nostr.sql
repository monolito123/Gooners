-- 0039: what the platform signs for Nostr is kept here, and sent from here until it arrives. Relays
-- are a cache: one can be down when an event is signed, or lose it later (docs/03 §8.3).

CREATE TABLE nostr_events (
  id                TEXT        PRIMARY KEY,
  kind              INT         NOT NULL,
  tenant_id         UUID,                               -- null for the public daily roots
  merchant_id       TEXT        REFERENCES merchants (id),
  payment_intent_id TEXT        REFERENCES payment_intents (id),
  event             JSONB       NOT NULL,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX nostr_events_by_intent ON nostr_events (payment_intent_id, created_at) WHERE payment_intent_id IS NOT NULL;
INSERT INTO nostr_events (id, kind, event, created_at) SELECT event_id, 7715, event, created_at FROM transparency_roots;
INSERT INTO nostr_events (id, kind, tenant_id, merchant_id, event, created_at)
  SELECT statement_event_id, 7713, tenant_id, merchant_id, statement_event, created_at FROM settlements;

-- One row for every key an event goes to. The row stays once it has arrived: it answers a customer
-- who says there was no receipt.
CREATE TABLE nostr_deliveries (
  id           BIGINT      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  event_id     TEXT        NOT NULL REFERENCES nostr_events (id),
  tenant_id    UUID,
  role         TEXT        NOT NULL CHECK (role IN ('public', 'claim', 'merchant', 'device', 'customer')),
  recipient    TEXT        NOT NULL,                    -- the key it is wrapped to; '' for a public event
  relays       TEXT[]      NOT NULL,                    -- empty: the platform's relays
  expires_at   TIMESTAMPTZ,                             -- relays may drop it then (NIP-40)
  wrap         JSONB,                                   -- kept until it arrives: a relay that has it already says so
  wrap_id      TEXT,                                    -- the relays' claim log names it
  attempts     INT         NOT NULL DEFAULT 0,
  queued_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  next_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  delivered_at TIMESTAMPTZ,
  abandoned_at TIMESTAMPTZ,
  last_error   TEXT,
  UNIQUE (event_id, recipient, relays)
);
CREATE INDEX nostr_deliveries_due ON nostr_deliveries (next_at) WHERE delivered_at IS NULL AND abandoned_at IS NULL;

-- The signed note of each adjustment (kind 7712), once its sale has a receipt.
ALTER TABLE adjustments ADD COLUMN event_id TEXT REFERENCES nostr_events (id);
CREATE INDEX adjustments_unsigned ON adjustments (occurred_at) WHERE event_id IS NULL;
