package payments

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/monolito123/Gooners/payments/platform/internal/db"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/metrics"
	"github.com/monolito123/Gooners/payments/platform/internal/trace"
)

// LedgerHour is the hour (Brasília time) after which the whole ledger is checked each night.
const LedgerHour = 5

var mBooks = metrics.Default.Counter("goonerspay_ledger_violations_total", "Checks of the ledger that found an invariant violated (docs/04 §3.3), by invariant. Its balances are checked every minute, all of it every night.", "invariant").
	Known("L1", "L2", "L3", "L4", "L5", "L6", "L7", "L8", "L9")

// VerifyBooks checks invariants L1–L9 (docs/04 §3.3) for every tenant: the ledger's own, and that it
// says the same as the approvals, the sales and the payment schedules.
func VerifyBooks(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger) ([]ledger.Violation, error) {
	own, err := ledger.New(pool, log).Verify(ctx, ledger.DefaultVerifyOptions)
	if err != nil {
		return nil, err
	}
	others, err := ledger.Violations(ctx, pool,
		// What a sale's journal brings the merchants and the platform's fee is what the customer paid.
		ledger.Question{Invariant: "L7 every sale is booked", SQL: `SELECT tenant_id::text || ' ' || id || ' sold ' || COALESCE(s.n::text, 'nothing') || ', booked ' || COALESCE(b.n::text, 'nothing')
			FROM (SELECT tenant_id, id, amount_captured AS n FROM payment_intents WHERE captured_at IS NOT NULL) s
			FULL JOIN (SELECT tenant_id, j.reference AS id, SUM(CASE p.direction WHEN 'credit' THEN p.amount ELSE -p.amount END) AS n
				FROM journals j JOIN postings p USING (tenant_id, journal_id)
				WHERE j.type IN ('card_capture', 'pix_received', 'crypto_settle') AND (p.account_id LIKE 'liability.merchant\_payable.%' OR p.account_id LIKE 'liability.merchant\_wallet.%'
					OR p.account_id IN ('` + ledger.AccRevenueMDR + `', '` + ledger.AccRevenueConversionFees + `'))
				GROUP BY 1, 2) b USING (tenant_id, id)
			WHERE s.n IS DISTINCT FROM b.n`},
		// An approval became a sale or was undone, and no card sale is without one. What changed in the
		// last hour may still be on its way.
		ledger.Question{Invariant: "L8 every approval is a sale", SQL: `SELECT tenant_id::text || ' ' || concat_ws(' ', auth_id, s.id) || ' approved ' || COALESCE(a.amount::text, 'nothing') || ', sold ' || COALESCE(s.n::text, 'nothing')
			FROM (SELECT tenant_id, auth_id, amount, updated_at FROM authorizations WHERE kind = 'purchase' AND status = 'approved') a
			FULL JOIN (SELECT tenant_id, auth_id, id, CASE WHEN captured_at IS NOT NULL AND status <> 'canceled' THEN amount_captured END AS n, updated_at
				FROM payment_intents WHERE channel = 'card_present') s USING (tenant_id, auth_id)
			WHERE a.amount IS DISTINCT FROM s.n AND GREATEST(a.updated_at, s.updated_at) < now() - interval '1 hour'`},
		// What a merchant is owed for card sales is on its payment schedule, which the registrar and the
		// merchant's own statement go by. What something has claimed may be moving right now.
		ledger.Question{Invariant: "L9 what is owed is scheduled", SQL: `SELECT tenant_id::text || ' ' || merchant || ' owed ' || COALESCE(b.n, 0)::text || ', scheduled ' || COALESCE(r.n, 0)::text
			FROM (SELECT tenant_id, substr(account_id, 28) AS merchant, SUM(balance) AS n FROM balances WHERE account_id LIKE 'liability.merchant\_payable.%' GROUP BY 1, 2) b
			FULL JOIN (SELECT tenant_id, merchant_id AS merchant, SUM(amount) AS n, COALESCE(SUM(amount) FILTER (WHERE claim IS NOT NULL), 0) AS claimed
				FROM receivables WHERE status = 'pending' GROUP BY 1, 2) r USING (tenant_id, merchant)
			WHERE COALESCE(b.n, 0) NOT BETWEEN COALESCE(r.n - r.claimed, 0) AND COALESCE(r.n, 0)`})
	if err != nil {
		return nil, err
	}
	return append(own, others...), nil
}

// WatchBooks looks for violations of the ledger's invariants and has somebody woken when there is one
// (runbook §4.25): each time it is called what the balances show, and once a night everything. Call it
// every minute. One replica does it at a time, apart from the other jobs, which must not wait until
// every posting has been read.
func (s *Service) WatchBooks(ctx context.Context, holder string) {
	lease := func(ttl time.Duration) bool {
		ok, err := db.TryLease(ctx, s.pool, "ledger-checks", holder, ttl)
		if err != nil {
			s.log.Error("lease of the ledger's checks", "err", err)
		}
		return ok && err == nil
	}
	if !lease(2 * time.Minute) {
		return
	}
	ctx, sp := trace.Begin(ctx, "ledger checks", trace.Internal, "")
	defer sp.End()
	report := func(found []ledger.Violation) {
		by := map[string][]string{}
		for _, v := range found {
			by[v.Invariant] = append(by[v.Invariant], v.Detail)
		}
		for _, invariant := range slices.Sorted(maps.Keys(by)) {
			number, _, _ := strings.Cut(invariant, " ")
			mBooks.Inc(number)
			sp.Fail(number + " is violated")
			s.log.Error("ledger invariant violated", "invariant", invariant, "violations", len(by[invariant]), "first", by[invariant][:min(10, len(by[invariant]))], trace.Attr(ctx))
		}
	}
	whole := false
	s.daily(ctx, "ledger", s.cfg.Now(), LedgerHour, func() error {
		if !lease(time.Hour) { // reading everything may take a while
			return errors.New("another replica has taken over")
		}
		found, err := VerifyBooks(ctx, s.pool, s.log)
		if err != nil {
			return err
		}
		report(found)
		whole = true
		return nil
	})
	if whole {
		return
	}
	found, err := s.ledger.VerifyBalances(ctx, ledger.DefaultVerifyOptions)
	if err != nil {
		sp.Fail("failed")
		s.log.Error("check the ledger's balances", "err", err, trace.Attr(ctx))
	}
	report(found)
}
