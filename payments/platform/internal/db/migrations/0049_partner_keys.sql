-- 0049: a key of its own in the KMS for each partner (docs/04 §4.2). Everything the platform keeps
-- sealed for a partner is under it. Once the partner has left and none of that has to be kept any
-- more, two operators destroy the key, and no copy opens again, a backup's neither.
CREATE TABLE partner_keys (
  tenant_id         UUID        PRIMARY KEY,
  kek_id            TEXT        NOT NULL UNIQUE,            -- what the KMS calls it; sealed records name it
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  requested_by      TEXT,                                   -- the operator who asked for its destruction
  requested_at      TIMESTAMPTZ,
  reason            TEXT,
  destroyed_by      TEXT,                                   -- the other one, who agreed
  destroyed_at      TIMESTAMPTZ,                            -- from here on it opens nothing
  recoverable_until TIMESTAMPTZ,                            -- the KMS can still bring it back until then
  CHECK (num_nulls(requested_by, requested_at, reason) IN (0, 3)),
  CHECK (num_nulls(destroyed_by, destroyed_at, recoverable_until) IN (0, 3)),
  CHECK (destroyed_at IS NULL OR requested_at IS NOT NULL AND destroyed_by <> requested_by)
);
ALTER TABLE partner_keys ENABLE ROW LEVEL SECURITY;
CREATE POLICY partner ON partner_keys TO goonerspay_partner USING (tenant_id = current_setting('app.tenant')::uuid);
GRANT SELECT ON partner_keys TO goonerspay_partner;

-- A card's number is kept as long as a refund or a dispute may need it, counted from its last sale.
ALTER TABLE card_vault ADD COLUMN last_used_at TIMESTAMPTZ NOT NULL DEFAULT now();
GRANT UPDATE (last_used_at) ON card_vault TO goonerspay_partner;
