-- 0040: merchants can be told what happens to their money and their registration on Nostr, as
-- private messages (NIP-17) to an address they choose (docs/03 §5).

ALTER TABLE merchants
  ADD COLUMN notice_pubkey TEXT,                        -- null: no messages
  ADD COLUMN notice_relays TEXT[] NOT NULL DEFAULT '{}', -- empty: the platform's relays
  ADD COLUMN notice_events TEXT[] NOT NULL DEFAULT '{}';

ALTER TABLE nostr_deliveries DROP CONSTRAINT nostr_deliveries_role_check,
  ADD CONSTRAINT nostr_deliveries_role_check CHECK (role IN ('public', 'claim', 'merchant', 'device', 'customer', 'notice'));

-- What the sender of the messages shows of itself (kind 0): one row, or a few over the years.
CREATE INDEX nostr_events_profile ON nostr_events (created_at) WHERE kind = 0;
-- The messages (kind 14) are not part of the books, and are forgotten with their deliveries.
CREATE INDEX nostr_events_messages ON nostr_events (created_at) WHERE kind = 14;
