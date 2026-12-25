-- One-time challenges for App Attest (docs/05 §3.6): what an iPhone attests covers a value only
-- the platform could have just made, so evidence captured before is worth nothing. An
-- enrollment code brings its own; a phone the owner added gets one with the login it is
-- refused, spent by the next login that brings evidence.
ALTER TABLE enrollment_codes ADD COLUMN attestation_challenge TEXT;
ALTER TABLE devices ADD COLUMN attestation_challenge TEXT, ADD COLUMN attestation_challenge_at TIMESTAMPTZ;
