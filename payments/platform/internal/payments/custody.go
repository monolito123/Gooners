package payments

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/assets"
	"github.com/monolito123/Gooners/payments/platform/internal/exchange"
	"github.com/monolito123/Gooners/payments/platform/internal/fx"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/vault"
)

// PlatformTenant owns the reconciliation runs that cover every tenant at once: a venue
// account holds the custody of all of them (docs/09 §8).
const PlatformTenant = vault.Platform

// CustodyReconHour is the hour (Brasília time) after which each night's custody
// reconciliation runs.
const CustodyReconHour = 2

// holder is a venue or a currency provider that holds the platform's custody.
type holder interface {
	Name() string
	Balances(ctx context.Context) (map[string]int64, error)
}

// ReconcileCustody compares what each exchange and the currency provider say the platform holds
// with the ledger: per venue and asset, the custody accounts of every tenant plus the deposits and
// credits the venue has that the ledger has not applied yet (unmatched, late). Any difference is
// an exception for operations: a fee the venue charged differently, a transfer nobody booked,
// or something worse. It also refreshes deposits and credits first, so a payment that just
// arrived is not reported as a difference.
func (s *Service) ReconcileCustody(ctx context.Context, day time.Time) (*ReconRun, error) {
	if s.exchanges == nil && s.fx == nil {
		return nil, ErrCryptoDisabled
	}
	var holders []holder
	if s.exchanges != nil {
		if _, err := s.PollCryptoDeposits(ctx); err != nil {
			s.log.Warn("custody reconciliation: deposits", "err", err)
		}
		// Deposits arrive when no charge waits for them too (a customer paying twice, a transfer
		// to an old address): the venue's last week of deposits, every asset, is recorded first.
		for _, v := range s.exchanges.Venues {
			s.scanDeposits(ctx, v, s.cfg.Now().Add(-7*24*time.Hour))
			holders = append(holders, v)
		}
	}
	if s.fx != nil {
		if _, err := s.PollFXCredits(ctx, s.cfg.Now().Add(-creditLookBack)); err != nil {
			s.log.Warn("custody reconciliation: credits", "err", err)
		}
		holders = append(holders, s.fx)
	}
	run := &ReconRun{ID: ids.New("rr"), Kind: "custody", Source: day.In(brt).Format("2006-01-02"), Date: day.In(brt).Format("2006-01-02")}
	summary := map[string]any{}
	for _, v := range holders {
		venue := v.Name()
		got, err := v.Balances(ctx)
		if err != nil {
			run.Exceptions = append(run.Exceptions, ReconItem{Kind: "custody_unreadable", Reference: venue, Detail: err.Error()})
			continue
		}
		books, err := s.custodyBooks(ctx, venue)
		if err != nil {
			return nil, err
		}
		unapplied, pending, err := s.unappliedDeposits(ctx, venue)
		if err != nil {
			return nil, err
		}
		// Each deposit nobody applied is operations' to return or apply, once.
		run.Exceptions = append(run.Exceptions, pending...)
		open, err := s.openAt(ctx, venue)
		if err != nil {
			return nil, err
		}
		under := ""
		if open > 0 {
			under = fmt.Sprintf("; %d trades and transfers there have no outcome yet, which can explain it (runbook §4.19)", open)
		}
		codes := map[string]bool{}
		for c := range got {
			codes[c] = true
		}
		for c := range books {
			codes[c] = true
		}
		for c := range unapplied {
			codes[c] = true
		}
		sorted := make([]string, 0, len(codes))
		for c := range codes {
			sorted = append(sorted, c)
		}
		sort.Strings(sorted)
		lines := map[string]any{}
		for _, c := range sorted {
			expected := books[c] + unapplied[c]
			a, _ := assets.Get(c)
			lines[c] = map[string]any{"venue": a.Format(got[c]), "ledger": a.Format(books[c]), "unapplied_deposits": a.Format(unapplied[c])}
			if got[c] != expected {
				run.Exceptions = append(run.Exceptions, ReconItem{Kind: "custody_mismatch", Reference: venue + "/" + c, Expected: i64(expected), Actual: i64(got[c]),
					Detail: fmt.Sprintf("%s holds %s %s; the ledger has %s and %s in deposits not yet applied (difference %s)%s",
						venue, a.Format(got[c]), c, a.Format(books[c]), a.Format(unapplied[c]), a.Format(got[c]-expected), under)})
			}
		}
		summary[venue] = lines
	}
	run.Summary = summary
	return run, s.saveRun(ctx, PlatformTenant, run, day.In(brt))
}

// custodyBooks is the ledger's balance of asset.custody.<venue>.<asset>, summed over every
// tenant, per asset.
func (s *Service) custodyBooks(ctx context.Context, venue string) (map[string]int64, error) {
	prefix := strings.ReplaceAll(ledger.Custody(venue, ""), "_", `\_`) + "%"
	rows, err := s.pool.Query(ctx, `SELECT a.currency, COALESCE(SUM(b.balance), 0) FROM ledger_accounts a
		LEFT JOIN balances b ON b.tenant_id = a.tenant_id AND b.account_id = a.account_id
		WHERE a.account_id LIKE $1 GROUP BY a.currency`, prefix)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	defer rows.Close()
	for rows.Next() {
		var code string
		var n int64
		if err := rows.Scan(&code, &n); err != nil {
			return nil, err
		}
		out[strings.TrimSpace(code)] += n
	}
	return out, rows.Err()
}

// unappliedDeposits is what the venue has credited for deposits that became nothing here yet
// (unmatched transfers, charges paid too late, a screening under way), per asset, and an exception
// for each.
func (s *Service) unappliedDeposits(ctx context.Context, venue string) (map[string]int64, []ReconItem, error) {
	sums := map[string]int64{}
	items, err := s.unappliedCredits(ctx, venue, sums)
	if err != nil {
		return nil, nil, err
	}
	// A deposit compliance holds or blocked is in the books already (the compliance hold).
	rows, err := s.pool.Query(ctx, `SELECT deposit_id, asset, units, COALESCE(matched_to, ''), decided_at IS NULL FROM crypto_deposits
		WHERE exchange = $1 AND resolution IS NULL AND screening NOT IN ('held', 'blocked') ORDER BY deposit_id`, venue)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, code, charge string
		var unscreened bool
		var n int64
		if err := rows.Scan(&id, &code, &n, &charge, &unscreened); err != nil {
			return nil, nil, err
		}
		code = strings.TrimSpace(code)
		sums[code] += n
		items = append(items, unapplied(venue, id, code, charge, n, unscreened))
	}
	return sums, items, rows.Err()
}

// unappliedCredits adds to sums what the currency provider has credited that names no merchant and
// was not sent back, and returns an exception for each.
func (s *Service) unappliedCredits(ctx context.Context, provider string, sums map[string]int64) ([]ReconItem, error) {
	rows, err := s.pool.Query(ctx, `SELECT credit_id, currency, units, reference, payer FROM fx_credits WHERE provider = $1 AND merchant_id IS NULL AND returned_at IS NULL ORDER BY credit_id`, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []ReconItem
	for rows.Next() {
		var c fx.Credit
		if err := rows.Scan(&c.ID, &c.Currency, &c.Units, &c.Reference, &c.Payer); err != nil {
			return nil, err
		}
		sums[c.Currency] += c.Units
		items = append(items, unappliedCredit(provider, c))
	}
	return items, rows.Err()
}

// openAt is how many trades and transfers at a venue have no outcome yet: the venue may show what
// the ledger does not.
func (s *Service) openAt(ctx context.Context, venue string) (int64, error) {
	var n int64
	err := s.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM conversions WHERE venue = $1 AND status = 'processing') + (SELECT count(*) FROM asset_transfers WHERE venue = $1 AND status = 'processing')
		+ (SELECT count(*) FROM crypto_charges WHERE exchange = $1 AND status = 'selling')`, venue).Scan(&n)
	return n, err
}

// scanDeposits records the venue's deposits since, for every crypto asset: matched ones settle as
// usual, the rest are kept for operations. Venues that do not list deposits through their API are
// skipped.
func (s *Service) scanDeposits(ctx context.Context, v exchange.Exchange, since time.Time) {
	for _, a := range assets.All() {
		if a.Kind != "crypto" {
			continue
		}
		if _, err := s.readDeposits(ctx, v, a.Code, since); err != nil && !errors.Is(err, exchange.ErrUnsupported) {
			s.log.Warn("custody reconciliation: deposits", "venue", v.Name(), "asset", a.Code, "err", err)
		}
	}
}

// fundVenue mirrors a sandbox treasury top-up of a custody account at the venue that holds
// it, so the venue's balance and the ledger stay equal (production funds venues by hand).
func (s *Service) fundVenue(account string, units int64) {
	venue, code, ok := strings.Cut(strings.TrimPrefix(account, "asset.custody."), ".")
	if !ok || !strings.HasPrefix(account, "asset.custody.") {
		return
	}
	var v holder
	if s.exchanges != nil {
		if x, ok := s.exchanges.Venue(venue); ok {
			v = x
		}
	}
	if v == nil && s.fx != nil && s.fx.Name() == venue {
		v = s.fx
	}
	if f, ok := v.(interface{ Fund(string, int64) }); ok {
		f.Fund(strings.ToUpper(code), units)
	}
}

// custodyReconDue reports whether today's custody reconciliation has not run yet.
func (s *Service) custodyReconDue(ctx context.Context, now time.Time) (bool, error) {
	if (s.exchanges == nil && s.fx == nil) || now.In(brt).Hour() < CustodyReconHour {
		return false, nil
	}
	var done bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM recon_runs WHERE tenant_id = $1 AND kind = 'custody' AND source = $2)`,
		PlatformTenant, now.In(brt).Format("2006-01-02")).Scan(&done)
	return !done, err
}
