-- Each webhook endpoint is served on its own (docs/02 §10.2): what is due is looked up by endpoint.
CREATE INDEX webhook_deliveries_by_endpoint ON webhook_deliveries (endpoint_id, next_at, id) WHERE delivered_at IS NULL AND abandoned_at IS NULL;
DROP INDEX webhook_deliveries_due;

-- An endpoint whose events are signed with a private key (v2a, docs/02 §10.1) has the public key that
-- checks them. The private one is in secret, sealed like the secrets of the others.
ALTER TABLE webhook_endpoints ADD COLUMN public_key TEXT;
