-- 0048: payment links (docs/02 §4.8): an address a shop sends to a customer, or prints, who pays there
-- with Pix. And the public name of the shop, with which its addresses begin.

-- A name belongs to one shop for good: an address printed once never comes to pay somebody else.
CREATE TABLE merchant_names (
  name         TEXT        PRIMARY KEY CHECK (name ~ '^[a-z0-9]+(-[a-z0-9]+)*$' AND length(name) BETWEEN 3 AND 30),
  tenant_id    UUID        NOT NULL,
  merchant_id  TEXT        NOT NULL REFERENCES merchants (id),
  since        TIMESTAMPTZ NOT NULL DEFAULT now(),
  replaced_at  TIMESTAMPTZ, -- by another one: its addresses go on working
  withdrawn_at TIMESTAMPTZ, -- by operations, because it passed for somebody else's: its addresses stop
  CHECK (withdrawn_at IS NULL OR replaced_at IS NOT NULL)
);
CREATE UNIQUE INDEX merchant_names_current ON merchant_names (merchant_id) WHERE replaced_at IS NULL;

-- What the root key signed about the shop for everybody to read (kind 17711, docs/03 §4.5).
ALTER TABLE merchants ADD COLUMN profile_event JSONB;

CREATE TABLE payment_links (
  id          TEXT        PRIMARY KEY,
  tenant_id   UUID        NOT NULL,
  merchant_id TEXT        NOT NULL REFERENCES merchants (id),
  slug        TEXT        NOT NULL CHECK (slug ~ '^[a-z0-9]+(-[a-z0-9]+)*$' AND length(slug) <= 40), -- its end of the address
  title       TEXT        NOT NULL,
  amount      BIGINT      NOT NULL CHECK (amount > 0),
  single_use  BOOLEAN     NOT NULL, -- what one customer owes, paid once
  expires_at  TIMESTAMPTZ,
  event       JSONB,                -- the same, signed by a phone of the shop (kind 37710 or 7710)
  created_by  TEXT        NOT NULL, -- device:…, api:…
  created_at  TIMESTAMPTZ NOT NULL,
  closed_at   TIMESTAMPTZ,
  UNIQUE (merchant_id, slug)
);
CREATE INDEX payment_links_by_merchant ON payment_links (merchant_id, created_at DESC, id DESC);
CREATE INDEX payment_links_by_partner ON payment_links (tenant_id, created_at DESC, id DESC);

-- A payment made through a link. One that is paid once has at most one that is open or paid.
ALTER TABLE payment_intents
  ADD COLUMN payment_link_id TEXT REFERENCES payment_links (id),
  ADD COLUMN link_paid_once  BOOLEAN NOT NULL DEFAULT false;
CREATE INDEX payment_intents_by_link ON payment_intents (payment_link_id, status) WHERE payment_link_id IS NOT NULL;
CREATE UNIQUE INDEX payment_intents_link_paid_once ON payment_intents (payment_link_id) WHERE link_paid_once AND status NOT IN ('canceled', 'failed');

-- A shop that gets messages about its payouts is told when a link of it is paid, too.
UPDATE merchants SET notice_events = notice_events || '{payment_link.paid}'::text[] WHERE 'payout.paid' = ANY (notice_events);

ALTER TABLE merchant_names ENABLE ROW LEVEL SECURITY;
CREATE POLICY partner ON merchant_names TO goonerspay_partner USING (tenant_id = current_setting('app.tenant')::uuid);
ALTER TABLE payment_links ENABLE ROW LEVEL SECURITY;
CREATE POLICY partner ON payment_links TO goonerspay_partner USING (tenant_id = current_setting('app.tenant')::uuid);
GRANT SELECT, INSERT, UPDATE ON merchant_names, payment_links TO goonerspay_partner;
