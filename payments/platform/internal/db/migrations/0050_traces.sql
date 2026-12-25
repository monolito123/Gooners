-- What a request leaves queued belongs to its trace (docs/04 §6): the row names the span that queued
-- it, as W3C Trace Context writes it. Without a collector there is none.
ALTER TABLE webhook_deliveries ADD COLUMN traceparent TEXT;
ALTER TABLE nostr_deliveries   ADD COLUMN traceparent TEXT;
