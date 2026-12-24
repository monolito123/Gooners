package payments

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/db"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/metrics"
	"github.com/monolito123/Gooners/payments/platform/internal/trace"
)

// PixReconHour is the hour (Brasília time) after which the previous day's Pix is reconciled.
const PixReconHour = 6

// upstreamPatience is how long a job that asks the card network, the PSP or a venue about many
// payments goes on: one that is slow or down must not hold up the other jobs. The next minute
// continues.
const upstreamPatience = 30 * time.Second

// RunPeriodic runs the periodic jobs once, if holder has the jobs lease: money that was left
// halfway, scheduled releases, the dispute sweep, shortfall recovery and, after
// 06:00 BRT, the previous day's Pix reconciliation for every tenant not yet reconciled. Call it
// every minute from each replica.
func (s *Service) RunPeriodic(ctx context.Context, holder string) {
	ok, err := db.TryLease(ctx, s.pool, "periodic-jobs", holder, 2*time.Minute)
	if err != nil || !ok {
		if err != nil {
			s.log.Error("jobs lease", "err", err)
		}
		return
	}
	ctx, sp := trace.Begin(ctx, "periodic jobs", trace.Internal, "")
	defer sp.End()
	// Each job renews the lease first; if another replica took it meanwhile, stop here.
	renew := func() bool {
		ok, err := db.TryLease(ctx, s.pool, "periodic-jobs", holder, 2*time.Minute)
		return err == nil && ok
	}
	now := s.cfg.Now()
	// Customers first: what a stopped process or a lost answer left halfway.
	for _, job := range []struct {
		name string
		run  func(context.Context) (int, error)
	}{
		{"finish interrupted payments", s.FinishInterruptedPayments},
		{"book Pix without a notification", func(ctx context.Context) (int, error) { return s.FindLostPix(ctx, now) }},
		{"end unpaid Pix charges", func(ctx context.Context) (int, error) { return s.CloseCharges(ctx, now) }},
		{"send Pix back", s.ResumePixReturns},
		{"resume refunds", s.ResumeRefunds},
		{"finish payouts", s.FinishPayouts},
		// Digital assets, accounts abroad and B3 (docs/09).
		{"settle crypto payments", s.PollCryptoDeposits},
		{"finish crypto deposits", s.ResumeDeposits},
		{"end unpaid crypto charges", func(ctx context.Context) (int, error) { return s.ExpireCryptoCharges(ctx, now) }},
		{"sell crypto payments", s.ResumeCryptoSales},
		{"finish conversions", s.ResumeConversions},
		{"finish withdrawals and payments abroad", s.ResumeOutgoing},
		{"take back returned payments abroad", s.FindReturnedPayouts},
		{"finish orders at B3", s.ResumeInvestments},
		{"receive credits from abroad", func(ctx context.Context) (int, error) { return s.PollFXCredits(ctx, now.Add(-creditLookBack)) }},
		// Deposits held because screening could not be completed are asked about again.
		{"re-screen held deposits", s.RescreenHeldDeposits},
	} {
		c, cancel := context.WithTimeout(ctx, upstreamPatience)
		c, sp := trace.Start(c, job.name, trace.Internal)
		n, err := job.run(c)
		cancel()
		if err != nil {
			sp.Fail("failed")
			s.log.Error(job.name, "err", err, trace.Attr(c))
		}
		sp.Set("goonerspay.count", n)
		sp.End()
		if n > 0 {
			s.log.Info(job.name, "count", n)
		}
		if !renew() {
			return
		}
	}
	if n, err := s.FinishClaims(ctx); err != nil {
		s.log.Error("finish interrupted releases", "err", err)
	} else if n > 0 {
		s.log.Info("interrupted releases resolved", "count", n)
	}
	if n, err := s.ReleaseDue(ctx, now); err != nil {
		s.log.Error("release due", "err", err)
	} else if n > 0 {
		s.log.Info("released receivables", "count", n)
	}
	if !renew() {
		return
	}
	// With what has just become available.
	c, cancel := context.WithTimeout(ctx, upstreamPatience)
	if n, err := s.RunPayoutSchedules(c, now); err != nil {
		s.log.Error("standing payouts", "err", err)
	} else if n > 0 {
		s.log.Info("standing payouts sent", "count", n)
	}
	cancel()
	if !renew() {
		return
	}
	if n, err := s.SweepDisputes(ctx, now); err != nil {
		s.log.Error("sweep disputes", "err", err)
	} else if n > 0 {
		s.log.Info("disputes answered or accepted without the merchant", "count", n)
	}
	if n, err := s.SyncReceivableUnits(ctx, now); err != nil {
		s.log.Error("register receivable units", "err", err)
	} else if n > 0 {
		s.log.Info("receivable units registered", "count", n)
	}
	// A day closes with the sales whose receipts are signed.
	if n, err := s.IssueMissingReceipts(ctx); err != nil {
		s.log.Error("issue missing receipts", "err", err)
	} else if n > 0 {
		s.log.Info("missing receipts signed", "count", n)
	}
	if n, err := s.CloseDueDays(ctx, now); err != nil {
		s.log.Error("close days", "err", err)
	} else if n > 0 {
		s.log.Info("days closed into statements", "count", n)
	}
	if !renew() {
		return
	}
	if err := s.PurgeAuthState(ctx); err != nil {
		s.log.Error("purge auth state", "err", err)
	}
	// The audit trail leaves the database every hour: its rows to WORM storage, its head to everybody.
	if n, err := s.ExportAudit(ctx, now); err != nil {
		s.log.Error("audit trail to WORM storage", "err", err)
	} else if n > 0 {
		s.log.Info("audit trail copied to WORM storage", "rows", n)
	}
	if ev, err := s.PublishAuditHead(ctx, now); err != nil {
		s.log.Error("audit head", "err", err)
	} else if ev != nil {
		s.log.Info("audit head signed", "event", ev.ID)
	}
	// The daily roots' time stamps from independent authorities.
	if n, err := s.AnchorRoots(ctx); err != nil {
		s.log.Error("root time stamps", "err", err)
	} else if n > 0 {
		s.log.Info("roots time-stamped", "count", n)
	}
	if !renew() {
		return
	}
	if n, err := s.AnchorRootsInBitcoin(ctx); err != nil {
		s.log.Error("roots in Bitcoin", "err", err)
	} else if n > 0 {
		s.log.Info("roots confirmed by Bitcoin", "count", n)
	}
	// New merchants' KYB checks (docs/04 §2.5).
	if n, err := s.CheckKYB(ctx); err != nil {
		s.log.Error("kyb checks", "err", err)
	} else if n > 0 {
		s.log.Info("merchants' KYB checked", "count", n)
	}
	if n, err := s.SettleInvestments(ctx, now); err != nil {
		s.log.Error("settle investments", "err", err)
	} else if n > 0 {
		s.log.Info("investment trades settled", "count", n)
	}
	// The venues' balances against the ledger's custody, once a night (docs/09 §8).
	if due, err := s.custodyReconDue(ctx, now); err != nil {
		s.log.Error("custody reconciliation", "err", err)
	} else if due && renew() {
		if run, err := s.ReconcileCustody(ctx, now); err != nil {
			s.log.Error("custody reconciliation", "err", err)
		} else {
			s.log.Info("custody reconciliation", "date", run.Date, "status", run.Status, "exceptions", len(run.Exceptions))
		}
	}
	// Last month's DeCripto, written early in the month for operations to review and file.
	if month, due, err := s.deCriptoDue(ctx, now); err != nil {
		s.log.Error("decripto", "err", err)
	} else if due && renew() {
		if rep, err := s.BuildDeCripto(ctx, month); err != nil {
			s.log.Error("decripto", "period", month.Format("2006-01"), "err", err)
		} else {
			s.log.Info("decripto written", "period", rep.Period, "due_by", rep.DueBy, "records", rep.Records, "warnings", len(rep.Warnings))
		}
	}
	if b := now.In(brt); b.Hour() == 3 && b.Minute() == 17 { // once a night, off peak
		if n, err := s.PurgeRiskAssessments(ctx, now); err != nil {
			s.log.Error("purge risk assessments", "err", err)
		} else if n > 0 {
			s.log.Info("risk assessments past retention deleted", "count", n)
		}
		if n, err := s.PurgeNostrDeliveries(ctx, now); err != nil {
			s.log.Error("purge nostr deliveries", "err", err)
		} else if n > 0 {
			s.log.Info("old nostr deliveries deleted", "count", n)
		}
		if n, err := s.PurgeTestSales(ctx, now); err != nil {
			s.log.Error("purge test sales", "err", err)
		} else if n > 0 {
			s.log.Info("old test sales deleted", "count", n)
		}
		if n, err := s.PurgeDisputeFiles(ctx, now); err != nil {
			s.log.Error("purge dispute files", "err", err)
		} else if n > 0 {
			s.log.Info("documents of ended disputes deleted", "count", n)
		}
		if n, err := s.PurgeCards(ctx, now); err != nil {
			s.log.Error("purge card numbers", "err", err)
		} else if n > 0 {
			s.log.Info("card numbers past retention deleted", "count", n)
		}
		if c, err := s.VerifyAuditChain(ctx); err != nil {
			s.log.Error("verify the audit trail", "err", err)
		} else if c.OK() {
			s.log.Info("audit trail verified", "rows", c.Rows, "anchors", c.Anchors, "accepted", c.Accepted, "relays", c.Relays)
		}
		if n, err := s.RedactTravelRule(ctx, now); err != nil {
			s.log.Error("redact travel-rule data", "err", err)
		} else if n > 0 {
			s.log.Info("travel-rule data past retention redacted", "count", n)
		}
	}
	if n, err := s.RecoverShortfalls(ctx); err != nil {
		s.log.Error("recover shortfalls", "err", err)
	} else if n > 0 {
		s.log.Info("recovered merchant shortfalls", "count", n)
	}
	// What the wallets could not cover comes from the rolling reserves; lots past their date
	// go back to the wallets (docs/07 §1.4).
	if n, err := s.SettleReserves(ctx, now); err != nil {
		s.log.Error("settle reserves", "err", err)
	} else if n > 0 {
		s.log.Info("reserve movements posted", "count", n)
	}
	// Merchants close to a scheme's monitoring programme, or suddenly different, are advanced
	// less (docs/01 §7.3).
	s.daily(ctx, "merchant-monitoring", now, MonitoringHour, func() error {
		n, err := s.MonitorMerchants(ctx, now)
		if err == nil && n > 0 {
			s.log.Info("merchants' risk tiers lowered", "count", n)
		}
		return err
	})
	if n, err := s.RecheckRegistrations(ctx, now); err != nil {
		s.log.Error("re-check registrations", "err", err)
	} else if n > 0 {
		s.log.Info("merchants' registrations re-checked", "count", n)
	}
	if !renew() {
		return
	}
	s.daily(ctx, "pix-returns", now, PixReconHour, func() error {
		n, err := s.FindLostReturns(ctx, now)
		if err == nil && n > 0 {
			s.log.Warn("Pix returns without a notification booked", "count", n)
		}
		return err
	})
	if !renew() {
		return
	}
	if s.pix != nil && now.In(brt).Hour() >= PixReconHour {
		due, err := s.pixReconsDue(ctx, now)
		if err != nil {
			s.log.Error("pix reconciliation", "err", err)
			return
		}
		for _, d := range due {
			if !renew() {
				return
			}
			run, err := s.ReconcilePix(ctx, d.tenant, d.day)
			if err != nil {
				s.log.Error("pix reconciliation", "tenant", d.tenant, "err", err)
				continue
			}
			s.log.Info("pix reconciliation", "tenant", d.tenant, "date", run.Date, "status", run.Status, "summary", run.Summary, "exceptions", len(run.Exceptions))
		}
	}
}

// A pixRecon is a tenant's day whose Pix are still to be reconciled.
type pixRecon struct {
	tenant string
	day    time.Time
}

// pixReconsDue lists yesterday for every tenant that had a merchant by then, and the days before
// it the platform was down for, oldest first.
func (s *Service) pixReconsDue(ctx context.Context, now time.Time) ([]pixRecon, error) {
	names, ends := make([]string, pixReconDays), make([]time.Time, pixReconDays)
	for i := range pixReconDays {
		ends[i] = businessDay(now).AddDate(0, 0, i+1-pixReconDays)
		names[i] = ends[i].AddDate(0, 0, -1).Format("2006-01-02")
	}
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT m.tenant_id::text, d.ends FROM unnest($1::text[], $2::timestamptz[]) AS d (day, ends) JOIN merchants m ON m.created_at < d.ends
		WHERE NOT EXISTS (SELECT 1 FROM recon_runs r WHERE r.tenant_id = m.tenant_id AND r.kind = 'pix_daily' AND r.source = d.day) ORDER BY 2, 1`, names, ends)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (pixRecon, error) {
		var x pixRecon
		err := r.Scan(&x.tenant, &x.day)
		x.day = x.day.In(brt).AddDate(0, 0, -1)
		return x, err
	})
}

// daily runs a job once a day, from hour (Brasília time) on. A job that fails runs again the next
// minute; one the platform was down for runs when it is back.
func (s *Service) daily(ctx context.Context, job string, now time.Time, hour int, run func() error) {
	if now.In(brt).Hour() < hour {
		return
	}
	day := now.In(brt).Format("2006-01-02")
	var done bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM daily_jobs WHERE job = $1 AND day = $2::date)`, job, day).Scan(&done); err != nil || done {
		if err != nil {
			s.log.Error("daily job", "job", job, "err", err)
		}
		return
	}
	if err := run(); err != nil {
		s.log.Error("daily job", "job", job, "err", err)
		return
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO daily_jobs (job, day) VALUES ($1, $2::date) ON CONFLICT DO NOTHING`, job, day); err != nil {
		s.log.Error("daily job", "job", job, "err", err)
	}
}

// Counters updated by the business flows.
var (
	mAuthorizations = metrics.Default.Counter("goonerspay_card_authorizations_total", "Card-present authorizations by outcome.", "outcome").Known("approved", "declined", "pin_required", "timeout", "not_sent", "given_up", "connection_lost")
	mPixReceived    = metrics.Default.Counter("goonerspay_pix_received_total", "Pix payments credited to merchants.")
	mPixFound       = metrics.Default.Counter("goonerspay_pix_found_total", "Pix whose notification never came, found in the PSP's list.")
	mPixReturned    = metrics.Default.Counter("goonerspay_pix_late_total", "Pix sent back to their payers, by cause: their payment had ended (canceled, paid_twice), or operations could place them nowhere (unidentified).", "cause").Known("canceled", "paid_twice", "unidentified")
	mDisputes       = metrics.Default.Counter("goonerspay_disputes_opened_total", "Chargebacks received.", "scheme")
	mMED            = metrics.Default.Counter("goonerspay_pix_med_returns_total", "Pix returned under the MED.", "natureza").Known("MED_FRAUDE", "MED_OPERACIONAL")
	mGivenUp        = metrics.Default.Counter("goonerspay_payments_given_up_total", "Approved cards that did not become a sale and were reversed, by reason.", "reason").Known("connection_lost", "processing_error")
	mTooLarge       = metrics.Default.Counter("goonerspay_nostr_too_large_total", "Copies of statements too large for relays; the merchant reads those from the API.")
	mReceipt        = metrics.Default.Histogram("goonerspay_receipt_publish_seconds", "Time from a receipt's signature to enough of the platform's relays having a copy.", []float64{0.25, 0.5, 1, 2, 3, 5, 10, 30, 60, 300, 1800})
	mPayout         = metrics.Default.Histogram("goonerspay_payout_seconds", "Time from asking for a payout to the bank having paid it.", []float64{1, 2, 5, 10, 20, 30, 60, 300, 1800, 7200})
	mAdvanceLimited = metrics.Default.Counter("goonerspay_advances_limited_total", "Instant releases and payout advances a merchant's exposure limit stopped.", "flow")
)

// RegisterMetrics adds the database-backed gauges operations alert on (runbook §3).
func (s *Service) RegisterMetrics(r *metrics.Registry) {
	count := func(name, help, sql string) {
		r.Gauge(name, help, func(ctx context.Context) ([]metrics.Sample, error) {
			var n int64
			if err := s.pool.QueryRow(ctx, sql).Scan(&n); err != nil {
				return nil, err
			}
			return []metrics.Sample{{Value: float64(n)}}, nil
		})
	}
	grouped := func(name, help, label, sql string) {
		r.Gauge(name, help, func(ctx context.Context) ([]metrics.Sample, error) {
			rows, err := s.pool.Query(ctx, sql)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			var out []metrics.Sample
			for rows.Next() {
				var k string
				var n float64
				if err := rows.Scan(&k, &n); err != nil {
					return nil, err
				}
				out = append(out, metrics.Sample{Labels: map[string]string{label: k}, Value: n})
			}
			return out, rows.Err()
		})
	}
	if len(s.cfg.TestSales) > 0 {
		r.Gauge("goonerspay_test_sale_age_seconds", "Seconds since the last test sale that worked, or since the start, by site.", s.testSaleAges)
	}
	count("goonerspay_reversal_queue_depth", "Reversals waiting for store-and-forward delivery.", `SELECT count(*) FROM reversal_queue WHERE NOT done`)
	count("goonerspay_webhook_backlog", "Webhook deliveries not yet delivered.", `SELECT count(*) FROM webhook_deliveries WHERE delivered_at IS NULL AND abandoned_at IS NULL`)
	count("goonerspay_webhook_abandoned", "Webhook deliveries abandoned after 72 hours.", `SELECT count(*) FROM webhook_deliveries WHERE abandoned_at IS NOT NULL`)
	count("goonerspay_risk_reviews_open", "Fraud shield reviews waiting for an analyst.", `SELECT count(*) FROM risk_assessments WHERE review_status = 'open'`)
	count("goonerspay_terminals_frozen", "Terminals the fraud shield froze, pending review.", `SELECT count(*) FROM terminals WHERE status = 'frozen'`)
	grouped("goonerspay_refunds_unanswered", "Refunds the network or the PSP has not answered for over 30 minutes, by method. The merchant's money is set aside meanwhile.", "method",
		`SELECT method, count(*) FROM refunds WHERE status = 'pending' AND created_at < now() - interval '30 minutes' GROUP BY method`)
	count("goonerspay_pix_returns_unanswered", "Pix on their way back to their payers whose return the PSP has not ended for over 30 minutes.",
		`SELECT count(*) FROM pix_returns WHERE status = 'pending' AND created_at < now() - interval '30 minutes'`)
	count("goonerspay_pix_charges_overdue", "Pix charges that expired over 10 minutes ago and that the PSP has not ended.",
		`SELECT count(*) FROM payment_intents WHERE pix_open AND pix_expires_at < now() - interval '10 minutes'`)
	count("goonerspay_pix_list_age_seconds", "Seconds since the PSP's list of received Pix was last read.",
		`SELECT COALESCE(EXTRACT(EPOCH FROM now() - max(read_to)), 0)::bigint FROM pix_cursor`)
	grouped("goonerspay_payments_interrupted", "Payments left halfway for over 5 minutes, by channel. The periodic jobs end them, so this stays at zero.", "channel",
		`SELECT channel, count(*) FROM payment_intents p WHERE status = 'processing' AND updated_at < now() - interval '5 minutes'
			AND NOT EXISTS (SELECT 1 FROM crypto_charges c WHERE c.payment_intent_id = p.id) GROUP BY channel`)
	count("goonerspay_receipts_missing", "Sales of over 5 minutes ago without a signed receipt, and changes to sales without their signed note.",
		`SELECT (SELECT count(*) FROM payment_intents WHERE receipt_input IS NOT NULL AND captured_at < now() - interval '5 minutes')
			+ (SELECT count(*) FROM adjustments a JOIN payment_intents p ON p.id = a.payment_intent_id
				WHERE a.event_id IS NULL AND a.occurred_at < now() - interval '5 minutes' AND p.receipt_event_id IS NOT NULL)`)
	grouped("goonerspay_nostr_late", "Copies of signed events that have not reached enough relays for over a minute, by whose relays: the platform's, or ones somebody named (a merchant for its messages, TRANSPARENCY_MIRRORS).", "relays",
		`SELECT CASE WHEN relays = '{}' THEN 'platform' ELSE 'named' END, count(*) FROM nostr_deliveries
			WHERE delivered_at IS NULL AND abandoned_at IS NULL AND queued_at < now() - interval '1 minute' GROUP BY 1`)
	grouped("goonerspay_nostr_abandoned", "Copies of signed events that were given up in the last 7 days, by whose relays. platform nostr-republish sends them again.", "relays",
		`SELECT CASE WHEN relays = '{}' THEN 'platform' ELSE 'named' END, count(*) FROM nostr_deliveries WHERE abandoned_at > now() - interval '7 days' GROUP BY 1`)
	count("goonerspay_audit_unpublished_seconds", "Age of the oldest row of the audit trail that no signed head covers. The head is signed every hour.",
		`SELECT COALESCE(EXTRACT(EPOCH FROM now() - min(at)), 0)::bigint FROM ops_audit WHERE salt IS NOT NULL AND seq > (SELECT COALESCE(max(seq), 0) FROM audit_heads)`)
	grouped("goonerspay_disputes_open", "Open disputes by status.", "status",
		`SELECT status, count(*) FROM disputes WHERE status IN ('evidence_required', 'represented', 'pre_arbitration') GROUP BY status`)
	count("goonerspay_disputes_unanswered", "Disputes the merchant has not answered with four fifths of the time gone.", `SELECT count(*) FROM disputes WHERE `+unansweredDisputes)
	count("goonerspay_disputes_unfiled", "Answers to disputes that operations have not filed with the sponsor for over 24 hours.",
		`SELECT count(*) FROM disputes WHERE status = 'represented' AND filed_at IS NULL AND submitted_at < now() - interval '24 hours'`)
	grouped("goonerspay_recon_exceptions_open", "Unresolved reconciliation exceptions by kind.", "kind",
		`SELECT kind, count(*) FROM recon_exceptions WHERE resolved_at IS NULL GROUP BY kind`)
	grouped("goonerspay_merchants", "Merchants by status.", "status", `SELECT status, count(*) FROM merchants GROUP BY status`)
	grouped("goonerspay_daily_job_age_seconds", "Seconds since each job that runs once a day last ended without an error.", "job",
		`SELECT job, EXTRACT(EPOCH FROM now() - max(ran_at))::float8 FROM daily_jobs GROUP BY job`)
	count("goonerspay_decripto_unfiled", "DeCripto files written and not yet marked filed.", `SELECT count(*) FROM decripto_reports WHERE filed_at IS NULL`)
	grouped("goonerspay_address_screening_hits_24h", "Addresses sanctions screening matched in the last 24 hours, by purpose (withdrawal, deposit_sender).", "purpose",
		`SELECT purpose, count(*) FROM address_screenings WHERE result = 'hit' AND created_at > now() - interval '24 hours' GROUP BY purpose`)
	grouped("goonerspay_api_keys_expiring_14d", "API keys that stop working within 14 days, per tenant.", "tenant",
		`SELECT tenant_id::text, count(*) FROM api_clients WHERE revoked_at IS NULL AND expires_at > now() AND expires_at < now() + interval '14 days' GROUP BY tenant_id`)
	grouped("goonerspay_compliance_cases_open", "Compliance cases waiting for a decision, by reason.", "reason",
		`SELECT reason, count(*) FROM compliance_cases WHERE status = 'open' GROUP BY reason`)
	count("goonerspay_compliance_held_deposits", "Crypto deposits held for compliance (open cases holding funds).",
		`SELECT count(*) FROM compliance_cases WHERE status = 'open' AND holds_funds`)
	count("goonerspay_deposits_unscreened", "Crypto deposits whose screening has not finished for over 15 minutes.",
		`SELECT count(*) FROM crypto_deposits WHERE decided_at IS NULL AND created_at < now() - interval '15 minutes'`)
	grouped("goonerspay_outcomes_unknown", "Payouts, conversions, withdrawals, payments abroad, sales of crypto payments and orders at B3 whose outcome the institution has not told for over 30 minutes (24 hours for a transfer it has accepted), by kind.", "kind",
		`SELECT kind, count(*) FROM (`+openOutcomes+`) x GROUP BY kind`)
	grouped("goonerspay_travel_rule_refusals_24h", "Withdrawals refused on travel-rule grounds in the last 24 hours, by status (rejected, unreachable).", "status",
		`SELECT status, count(*) FROM travel_rule_messages WHERE direction = 'outbound' AND status IN ('rejected', 'unreachable') AND created_at > now() - interval '24 hours' GROUP BY status`)
	// L5 headroom: safeguarding reserve minus client money. Alert well before it reaches zero.
	grouped("goonerspay_safeguarding_headroom_centavos", "Safeguarding reserve minus client liabilities, per tenant.", "tenant",
		`SELECT tenant_id::text, COALESCE(SUM(CASE WHEN account_id = '`+ledger.AccSafeguardingReserve+`' THEN balance ELSE -balance END), 0)
		FROM balances WHERE account_id IN ('`+ledger.AccSafeguardingReserve+`', '`+ledger.AccPixInTransit+`', '`+ledger.AccOrdersInTransit+`')
			OR account_id LIKE 'liability.merchant\_wallet.%' OR account_id LIKE 'liability.merchant\_reserve.%'
		GROUP BY tenant_id`)
	grouped("goonerspay_merchant_shortfall_centavos", "Amounts merchants owe (chargebacks and MED returns beyond their balance), per tenant.", "tenant",
		`SELECT tenant_id::text, SUM(balance) FROM balances WHERE account_id LIKE 'asset.merchant\_recoverable.%' GROUP BY tenant_id`)
	// The reserve accounts against their lots: zero, but for a movement being posted right now.
	grouped("goonerspay_reserve_mismatch_centavos", "Merchants' reserve balances that differ from their reserve lots, summed per tenant.", "tenant",
		`SELECT COALESCE(b.tenant_id, l.tenant_id)::text, SUM(abs(COALESCE(b.n, 0) - COALESCE(l.n, 0))) FROM
			(SELECT tenant_id, substr(account_id, 28) AS merchant, SUM(balance) AS n FROM balances WHERE account_id LIKE 'liability.merchant\_reserve.%' GROUP BY 1, 2) b
			FULL JOIN (SELECT tenant_id, merchant_id AS merchant, SUM(remaining) AS n FROM reserve_lots WHERE remaining > 0 GROUP BY 1, 2) l
			ON l.tenant_id = b.tenant_id AND l.merchant = b.merchant GROUP BY 1`)
	count("goonerspay_root_rebinds_waiting", "Root key replacements that wait for a second operator's decision.", `SELECT count(*) FROM root_rebinds WHERE status = 'requested'`)
	grouped("goonerspay_app_versions_stopped", "Blocks in force on app and card SDK versions, by effect.", "effect",
		`SELECT effect, count(*) FROM version_blocks WHERE lifted_at IS NULL GROUP BY effect`)
	count("goonerspay_risk_downgrades_open", "Reasons lowering a merchant's risk tier that no operator has cleared.", `SELECT count(*) FROM risk_downgrades WHERE cleared_at IS NULL`)
	grouped("goonerspay_merchants_over_dispute_threshold", "Merchants the card schemes' monitoring programmes would identify, by programme, at the last daily run.", "programme",
		`SELECT programme, count(*) FROM merchant_monitoring WHERE level = 'over' AND day = (SELECT MAX(day) FROM merchant_monitoring) GROUP BY programme`)
	grouped("goonerspay_dispute_ratio_bps", "Disputes over sales in 30 days for the whole platform, by programme (and card_testing: attempts that look like it), at the last daily run.", "programme",
		`SELECT programme, ratio_bps FROM platform_monitoring WHERE day = (SELECT MAX(day) FROM platform_monitoring)`)
	grouped("goonerspay_recon_suspense_centavos", "Settlement cash waiting for allocation, per tenant.", "tenant",
		`SELECT tenant_id::text, SUM(balance) FROM balances WHERE account_id = '`+ledger.AccReconSuspense+`' GROUP BY tenant_id`)
}
