-- Payouts by Pix: what the bank said about one that failed, and when each ended. reason becomes a
-- code, as for everything else asked of an institution (0037); until now it held the bank's words.
ALTER TABLE payouts
  ADD COLUMN detail   TEXT,
  ADD COLUMN ended_at TIMESTAMPTZ;
UPDATE payouts SET ended_at = updated_at WHERE status <> 'processing';
UPDATE payouts SET detail = reason, reason = 'refused' WHERE status = 'failed';
ALTER TABLE payouts ADD CONSTRAINT payouts_status_check CHECK (status IN ('processing', 'paid', 'failed'));
CREATE INDEX payouts_open ON payouts (updated_at) WHERE status = 'processing';
