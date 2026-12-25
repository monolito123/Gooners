-- The key a running phone gets the messages of its shop's other phones with (docs/03 §4.6), as its
-- last login brought it: {"pubkey", "expires_at", "sig"}, the signature being its device key's.
ALTER TABLE devices ADD COLUMN message_key JSONB;
