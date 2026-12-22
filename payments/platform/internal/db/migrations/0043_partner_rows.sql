-- 0043: row-level security, the second line of defence between partners (docs/00 §6.2). A partner's
-- request runs under the role goonerspay_partner, for the partner in app.tenant (internal/db/tenant.go).
-- It sees and changes only that partner's rows, whatever a statement forgot to say. Jobs, operators
-- and inbound calls run as the platform, the tables' owner, which sees them all.
DO $$
BEGIN
  IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'goonerspay_partner') THEN
    CREATE ROLE goonerspay_partner NOLOGIN;
  END IF;
EXCEPTION
  WHEN duplicate_object OR unique_violation THEN NULL;     -- another database of this server made it just now
  WHEN insufficient_privilege THEN
    RAISE EXCEPTION 'this database user may not create roles: as an administrator, run CREATE ROLE goonerspay_partner NOLOGIN; GRANT goonerspay_partner TO %;', quote_ident(current_user);
END $$;
DO $$
BEGIN
  IF NOT pg_has_role(current_user, 'goonerspay_partner', 'SET') THEN
    GRANT goonerspay_partner TO CURRENT_USER WITH INHERIT FALSE, SET TRUE;
  END IF;
EXCEPTION WHEN insufficient_privilege THEN
  RAISE EXCEPTION 'this database user may not act for partners: as an administrator, run GRANT goonerspay_partner TO %;', quote_ident(current_user);
END $$;

-- Every table whose rows name their partner.
DO $$
DECLARE
  t TEXT;
BEGIN
  EXECUTE format('GRANT USAGE ON SCHEMA %I TO goonerspay_partner', current_schema());
  FOR t IN SELECT c.relname FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = 'tenant_id' AND NOT a.attisdropped
    WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind = 'r' LOOP
    EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
    EXECUTE format('CREATE POLICY partner ON %I TO goonerspay_partner USING (tenant_id = current_setting(''app.tenant'')::uuid)', t);
  END LOOP;
END $$;

-- Tables whose rows belong to a row of another table: whoever sees that one sees them.
ALTER TABLE webhook_deliveries ENABLE ROW LEVEL SECURITY;
CREATE POLICY partner ON webhook_deliveries TO goonerspay_partner USING (EXISTS (SELECT 1 FROM webhook_endpoints e WHERE e.id = endpoint_id));
ALTER TABLE dispute_events ENABLE ROW LEVEL SECURITY;
CREATE POLICY partner ON dispute_events TO goonerspay_partner USING (EXISTS (SELECT 1 FROM disputes d WHERE d.id = dispute_id));
ALTER TABLE journal_forks ENABLE ROW LEVEL SECURITY;
CREATE POLICY partner ON journal_forks TO goonerspay_partner USING (EXISTS (SELECT 1 FROM devices d WHERE d.id = device_id));
ALTER TABLE reversal_queue ENABLE ROW LEVEL SECURITY;
CREATE POLICY partner ON reversal_queue TO goonerspay_partner USING (EXISTS (SELECT 1 FROM authorizations a WHERE a.auth_id = reversal_queue.auth_id));

-- What a partner's request may do at all. The books, the notes on a sale and the audit trail are
-- only ever added to, and tables not named here are none of its business: API keys, operators'
-- sessions, settlement files, reports, the jobs' own notes.
GRANT INSERT ON
  ops_audit, outbox, dispute_events, reversal_queue
  TO goonerspay_partner;
GRANT SELECT ON
  dispute_alerts, settlements,
  transparency_roots, version_blocks                        -- these two are the same for everybody
  TO goonerspay_partner;
GRANT SELECT, INSERT ON
  journals, postings, ledger_accounts, transfers,
  adjustments, terminal_journal, journal_forks, nostr_events, nostr_deliveries,
  address_screenings, name_clearances, travel_rule_messages, card_vault, receivable_effects
  TO goonerspay_partner;
GRANT SELECT, UPDATE ON
  crypto_deposits, disputes, root_rebinds, sessions
  TO goonerspay_partner;
GRANT SELECT, INSERT, UPDATE ON
  balances, merchants, terminals, devices, enrollment_codes,
  payment_intents, authorizations, refunds, pix_returns, crypto_charges,
  receivables, reserve_lots, payout_quotes, payouts,
  conversions, asset_transfers, investor_profiles, investment_orders, positions,
  compliance_cases, risk_assessments, risk_downgrades,
  webhook_endpoints, webhook_deliveries
  TO goonerspay_partner;
GRANT SELECT, INSERT, DELETE ON dispute_files TO goonerspay_partner;
GRANT SELECT, INSERT, UPDATE, DELETE ON idempotency_keys TO goonerspay_partner;
GRANT USAGE ON SEQUENCE
  ops_audit_id_seq, receivables_id_seq, reversal_queue_id_seq, webhook_deliveries_id_seq, journal_forks_id_seq, address_screenings_id_seq
  TO goonerspay_partner;

-- The audit trail is one chain for everybody, so its trigger reads the last row as the platform.
DO $$
BEGIN
  EXECUTE format('ALTER FUNCTION ops_audit_chain() SECURITY DEFINER SET search_path = %I, pg_temp', current_schema());
END $$;
