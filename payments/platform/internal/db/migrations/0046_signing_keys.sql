-- 0046: the public keys partners sign with whatever sends money out of their merchants (docs/02
-- §1.7). A partner's own requests read them; only operators add and revoke them.
CREATE TABLE signing_keys (
  tenant_id      UUID        NOT NULL,
  id             TEXT        NOT NULL,                     -- sig_ and 32 hex digits of public_key's SHA-256
  name           TEXT        NOT NULL,
  public_key     BYTEA       NOT NULL,                     -- SubjectPublicKeyInfo: Ed25519 or ECDSA P-256
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  revoked_at     TIMESTAMPTZ,
  revoked_reason TEXT,
  PRIMARY KEY (tenant_id, id)
);
ALTER TABLE signing_keys ENABLE ROW LEVEL SECURITY;
CREATE POLICY partner ON signing_keys TO goonerspay_partner USING (tenant_id = current_setting('app.tenant')::uuid);
GRANT SELECT ON signing_keys TO goonerspay_partner;
