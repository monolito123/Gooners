-- 0045: who took a phone out of its shop, and why (docs/03 §4.2): the root key, with a list
-- that no longer names it; another phone of the shop; the partner; or operations. While a phone
-- stopped from another one is still on the list, the shop's money waits for the root key's answer:
-- a list without the phone, or the phone brought back (payments/devices.go).
ALTER TABLE devices
  ADD COLUMN revoked_by        TEXT CHECK (revoked_by IN ('root_key', 'device', 'partner', 'operator')),
  ADD COLUMN revoked_by_device TEXT REFERENCES devices (id),
  ADD COLUMN revoked_reason    TEXT;
