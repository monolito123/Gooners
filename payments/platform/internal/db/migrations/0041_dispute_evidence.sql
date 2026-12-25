-- 0041: the evidence of a disputed sale (docs/01 §7.2): what the chip said, whether the receipt was
-- opened, the shop's own documents, and what operations filed with the sponsor.

-- cvm is how the cardholder was verified. chip is what the chip signed and the issuer checked: tag to
-- hex value, without the card's number, track or name (emv.Evidence).
ALTER TABLE authorizations
  ADD COLUMN cvm  TEXT,
  ADD COLUMN chip JSONB;

ALTER TABLE disputes
  ADD COLUMN reminders       SMALLINT NOT NULL DEFAULT 0,  -- how many times the shop was reminded of the deadline
  ADD COLUMN represented     BIGINT,                       -- how much was contested; null until answered
  ADD COLUMN recovered       BIGINT   NOT NULL DEFAULT 0,  -- how much came back when it was won
  ADD COLUMN filed_at        TIMESTAMPTZ,                  -- when operations filed the answer with the sponsor
  ADD COLUMN filed_by        TEXT,
  ADD COLUMN filed_reference TEXT;
UPDATE disputes SET reminders = 2 WHERE due_soon_notified;
UPDATE disputes SET represented = amount WHERE status IN ('represented', 'pre_arbitration', 'won') OR status = 'lost' AND submitted_at IS NOT NULL;
UPDATE disputes SET recovered = amount WHERE status = 'won';
-- What the sponsor already decided had been filed.
UPDATE disputes SET filed_at = submitted_at, filed_by = 'migration 0041' WHERE submitted_at IS NOT NULL AND status IN ('pre_arbitration', 'won', 'lost');
ALTER TABLE disputes DROP COLUMN due_soon_notified;
CREATE INDEX disputes_unfiled ON disputes (tenant_id, submitted_at) WHERE status = 'represented' AND filed_at IS NULL;

-- The shop's documents: a proof of delivery, an order, a signed slip. They hold customers' data, so
-- each is sealed with the vault's key, and its content goes some time after the case has ended.
CREATE TABLE dispute_files (
  id           TEXT        PRIMARY KEY,
  tenant_id    UUID        NOT NULL,
  dispute_id   TEXT        NOT NULL REFERENCES disputes (id),
  content_type TEXT        NOT NULL CHECK (content_type IN ('application/pdf', 'image/jpeg', 'image/png')),
  size         INT         NOT NULL CHECK (size > 0),
  sha256       CHAR(64)    NOT NULL,
  sealed       TEXT,                                       -- null once deleted
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX dispute_files_by_dispute ON dispute_files (dispute_id, created_at);

-- When somebody first opened a sale's receipt through its link, and the event they signed with the
-- link's key.
ALTER TABLE nostr_deliveries
  ADD COLUMN opened_at    TIMESTAMPTZ,
  ADD COLUMN opened_proof JSONB;

-- Merchants told about disputes also hear when the platform answers one for them.
UPDATE merchants SET notice_events = notice_events || '{dispute.represented}'::text[] WHERE 'dispute.opened' = ANY (notice_events);

-- A card's earlier sales at the same shop.
CREATE INDEX payment_intents_by_card ON payment_intents (merchant_id, pan_token, captured_at) WHERE pan_token IS NOT NULL AND captured_at IS NOT NULL;
