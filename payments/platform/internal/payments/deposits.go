package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/assets"
	"github.com/monolito123/Gooners/payments/platform/internal/db"
	"github.com/monolito123/Gooners/payments/platform/internal/exchange"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/webhooks"
)

// What becomes of a crypto charge (docs/09 §3.2).
const (
	ChargePending    = "pending"    // quoted: the customer has not paid
	ChargeConfirming = "confirming" // paid in time, and the network or the screening is not done
	ChargeSelling    = "selling"    // the coins are the merchant's payment, and are being sold
	ChargePaid       = "paid"
	ChargeExpired    = "expired" // not paid in time, or its payment was canceled
	ChargeLate       = "late"    // paid after that: operations decides
	ChargeHeld       = "held"    // compliance decides
	ChargeBlocked    = "blocked"
)

const (
	depositDays     = 7 * 24 * time.Hour // how long after a quote its venue's deposits are still read
	depositLookBack = 24 * time.Hour     // how far back each reading goes at least
	confirmWithin   = 72 * time.Hour     // a payment the network has not confirmed by then is given up
	unreadFor       = 24 * time.Hour     // a quote ends without a reading of its venue only after this
)

// PollCryptoDeposits reads the deposits of every venue and asset with a crypto charge that is open,
// or ended in the last week, and takes each deposit it has not seen to its end: sold for the
// payment it was made for, held for compliance, or left to operations. A payment the network has
// not confirmed yet keeps its quote. It returns how many payments it settled.
func (s *Service) PollCryptoDeposits(ctx context.Context) (int, error) {
	if s.exchanges == nil {
		return 0, nil
	}
	now := s.cfg.Now()
	rows, err := s.pool.Query(ctx, `SELECT exchange, asset, min(created_at) FILTER (WHERE status IN ('pending', 'confirming')) FROM crypto_charges
		WHERE status IN ('pending', 'confirming') OR expires_at > $1 GROUP BY 1, 2`, now.Add(-depositDays))
	if err != nil {
		return 0, err
	}
	type group struct {
		venue, asset string
		open         *time.Time
	}
	gs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (group, error) {
		var g group
		return g, r.Scan(&g.venue, &g.asset, &g.open)
	})
	if err != nil {
		return 0, err
	}
	settled := 0
	for _, g := range gs {
		venue, ok := s.exchanges.Venue(g.venue)
		if !ok {
			continue
		}
		since := now.Add(-depositLookBack)
		if g.open != nil && g.open.Add(-time.Hour).Before(since) {
			since = g.open.Add(-time.Hour)
		}
		n, err := s.readDeposits(ctx, venue, g.asset, since)
		if err != nil {
			s.log.Warn("crypto deposits", "venue", g.venue, "asset", g.asset, "err", err)
		}
		settled += n
	}
	return settled, nil
}

// readDeposits reads a venue's deposits of an asset, and remembers when it did: a quote ends only
// once a payment made in time would have been seen. It returns how many payments they settled.
func (s *Service) readDeposits(ctx context.Context, venue exchange.Exchange, code string, since time.Time) (int, error) {
	at := s.cfg.Now()
	deps, err := venue.Deposits(ctx, code, since)
	if err != nil {
		return 0, err
	}
	seen, err := s.depositsSeen(ctx, venue.Name(), deps)
	if err != nil {
		return 0, err
	}
	settled := 0
	var failed error
	for _, d := range deps {
		if seen[d.ID] {
			continue
		}
		var ok bool
		var err error
		if d.Confirmed {
			ok, err = s.settleDeposit(ctx, venue, d)
		} else {
			err = s.expectDeposit(ctx, venue.Name(), d)
		}
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("deposit %s: %w", d.ID, err))
		} else if ok {
			settled++
		}
	}
	if failed != nil {
		return settled, failed
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO crypto_polls (exchange, asset, read_at) VALUES ($1, $2, $3)
		ON CONFLICT (exchange, asset) DO UPDATE SET read_at = GREATEST(crypto_polls.read_at, EXCLUDED.read_at)`, venue.Name(), code, at)
	return settled, err
}

// depositsSeen tells which of a venue's deposits were recorded before.
func (s *Service) depositsSeen(ctx context.Context, venue string, deps []exchange.Deposit) (map[string]bool, error) {
	all := make([]string, len(deps))
	for i, d := range deps {
		all[i] = d.ID
	}
	rows, err := s.pool.Query(ctx, `SELECT deposit_id FROM crypto_deposits WHERE exchange = $1 AND deposit_id = ANY($2)`, venue, all)
	if err != nil {
		return nil, err
	}
	known, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(known))
	for _, id := range known {
		seen[id] = true
	}
	return seen, nil
}

// ---------------------------------------------------------------- which payment a deposit is for

// charge is the crypto charge a deposit pays, as far as deciding about the deposit needs it.
type charge struct {
	intent, tenant, merchant, status string
	expires                          time.Time
}

// matchCharge finds the charge a deposit pays: the one it was seen for before it was confirmed, an
// open one with its exact amount, or the last one with that amount to end (operations is told
// which). It is nil when there is none. A payment that is confirming may arrive as another
// transaction than the one first seen: a wallet can replace it with one that pays a higher fee.
func matchCharge(ctx context.Context, q querier, venue string, d exchange.Deposit, now time.Time) (*charge, error) {
	if d.At.IsZero() {
		d.At = now
	}
	c := &charge{}
	// Five minutes for the venue's clock: a deposit older than the charge was not for it.
	err := q.QueryRow(ctx, `SELECT payment_intent_id, tenant_id::text, merchant_id, status, expires_at FROM crypto_charges
		WHERE exchange = $1 AND asset = $2 AND network = $3 AND address = $4 AND memo = $5 AND units = $6
			AND (deposit_id = $7 OR (deposit_id IS NOT NULL AND txid = NULLIF($8, ''))
				OR (created_at < $9::timestamptz + interval '5 minutes' AND ((deposit_id IS NULL AND status IN ('pending', 'expired'))
					OR (status = 'confirming' AND NOT EXISTS (SELECT 1 FROM crypto_deposits d WHERE d.matched_to = payment_intent_id)))))
		ORDER BY (deposit_id IS NOT NULL) DESC, (status = 'pending') DESC, expires_at DESC LIMIT 1`,
		venue, d.Asset, d.Network, d.Address, d.Memo, d.Units, d.ID, d.TxID, d.At).Scan(&c.intent, &c.tenant, &c.merchant, &c.status, &c.expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

// linkCharge gives a deposit made in time its charge: the quote holds until the network has
// confirmed the deposit and screening has looked at it, and nobody can cancel the payment any
// more. A charge that ended meanwhile, or whose quote had run out, stays as it is.
func (s *Service) linkCharge(ctx context.Context, tx pgx.Tx, c *charge, d exchange.Deposit) (bool, error) {
	now := s.cfg.Now()
	if c == nil || c.status != ChargePending || (now.After(c.expires) && (d.At.IsZero() || d.At.After(c.expires))) {
		return false, nil
	}
	// The payment first, as everywhere: a cancellation locks them in this order too.
	tag, err := tx.Exec(ctx, `UPDATE payment_intents SET status = $3, updated_at = now() WHERE tenant_id = $1 AND id = $2 AND status = $4`, c.tenant, c.intent, StatusProcessing, StatusRequiresAction)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		c.status = ChargeExpired
		return false, nil
	}
	if tag, err = tx.Exec(ctx, `UPDATE crypto_charges SET status = 'confirming', deposit_id = $2, txid = NULLIF($3, ''), updated_at = now() WHERE payment_intent_id = $1 AND status = 'pending'`,
		c.intent, d.ID, d.TxID); err == nil && tag.RowsAffected() == 0 {
		err = fmt.Errorf("the charge of %s is no longer pending, and its payment waits for one", c.intent)
	}
	c.status = ChargeConfirming
	return err == nil, err
}

// expectDeposit notes a payment the network has not confirmed yet.
func (s *Service) expectDeposit(ctx context.Context, venue string, d exchange.Deposit) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		c, err := matchCharge(ctx, tx, venue, d, s.cfg.Now())
		if err != nil {
			return err
		}
		linked, err := s.linkCharge(ctx, tx, c, d)
		if err != nil || !linked {
			return err
		}
		return webhooks.Enqueue(ctx, tx, c.tenant, "payment_intent.processing", map[string]any{"id": c.intent, "reason": "confirming"})
	})
}

// settleDeposit records a confirmed deposit, once, and decides what happens to it. It reports
// whether a payment was settled.
func (s *Service) settleDeposit(ctx context.Context, venue exchange.Exchange, d exchange.Deposit) (bool, error) {
	var value *int64
	if a, err := assets.Get(d.Asset); err == nil {
		value = s.worth(ctx, a, d.Units)
	}
	fresh := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		c, err := matchCharge(ctx, tx, venue.Name(), d, s.cfg.Now())
		if err != nil {
			return err
		}
		tenant := PlatformTenant // a deposit nobody can match belongs to the platform's operations
		var match *string
		if c != nil {
			tenant, match = c.tenant, &c.intent
		}
		var arrived *time.Time
		if !d.At.IsZero() {
			arrived = &d.At
		}
		tag, err := tx.Exec(ctx, `INSERT INTO crypto_deposits (exchange, deposit_id, asset, units, matched_to, tenant_id, network, address, memo, txid, value_brl, arrived_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NULLIF($10, ''), $11, $12) ON CONFLICT DO NOTHING`,
			venue.Name(), d.ID, d.Asset, d.Units, match, tenant, d.Network, d.Address, d.Memo, d.TxID, value, arrived)
		if err != nil || tag.RowsAffected() == 0 {
			return err // seen before
		}
		fresh = true
		if c != nil && c.status == ChargeConfirming { // the transaction that arrived, if it is not the one first seen
			_, err := tx.Exec(ctx, `UPDATE crypto_charges SET deposit_id = $2, txid = COALESCE(NULLIF($3, ''), txid), updated_at = now() WHERE payment_intent_id = $1 AND status = 'confirming'`, c.intent, d.ID, d.TxID)
			return err
		}
		_, err = s.linkCharge(ctx, tx, c, d)
		return err
	})
	if err != nil || !fresh {
		return false, err
	}
	return s.decideDeposit(ctx, venue, d.ID)
}

// worth is what units of an asset would raise now, or nil when no venue quotes it.
func (s *Service) worth(ctx context.Context, a assets.Asset, units int64) *int64 {
	if price, ok := s.sellPrice(ctx, a); ok {
		if v, err := assets.Convert(units, a, assetBRL(), price); err == nil {
			return &v
		}
	}
	return nil
}

// ---------------------------------------------------------------- what happens to a deposit

// recorded is a deposit as it was recorded, with the charge it matched.
type recorded struct {
	exchange.Deposit
	charge
	screening  string
	resolution string
	decided    bool
	value      *int64
}

func (s *Service) recordedDeposit(ctx context.Context, venue, id string) (*recorded, error) {
	r := &recorded{Deposit: exchange.Deposit{ID: id, Confirmed: true}}
	var expires *time.Time
	err := s.pool.QueryRow(ctx, `SELECT d.asset, d.units, COALESCE(d.network, ''), COALESCE(d.address, ''), d.memo, COALESCE(d.txid, ''), d.value_brl, d.screening, COALESCE(d.resolution, ''), d.decided_at IS NOT NULL,
			COALESCE(d.tenant_id::text, $3), COALESCE(c.payment_intent_id, ''), COALESCE(c.merchant_id, ''), COALESCE(c.status, ''), c.expires_at
		FROM crypto_deposits d LEFT JOIN crypto_charges c ON c.payment_intent_id = d.matched_to WHERE d.exchange = $1 AND d.deposit_id = $2`, venue, id, PlatformTenant).
		Scan(&r.Asset, &r.Units, &r.Network, &r.Address, &r.Memo, &r.TxID, &r.value, &r.screening, &r.resolution, &r.decided, &r.tenant, &r.intent, &r.merchant, &r.status, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if expires != nil {
		r.expires = *expires
	}
	return r, err
}

// decideDeposit screens who sent a deposit (docs/09 §6.5) and decides about it. One that screening
// does not clear is held for compliance, matched or not, and nothing more happens until a decision.
// A cleared one that paid a charge in time is sold; one that came too late, or matches nothing,
// waits for operations. It reports whether a payment was settled.
func (s *Service) decideDeposit(ctx context.Context, venue exchange.Exchange, id string) (bool, error) {
	r, err := s.recordedDeposit(ctx, venue.Name(), id)
	if err != nil || r.decided {
		return false, err
	}
	if r.screening == "pending" { // it was being held
		return false, s.bookHold(ctx, venue.Name(), r)
	}
	v, err := s.screenDeposit(ctx, r.tenant, r.merchant, venue.Name(), r.Deposit)
	if err != nil {
		return false, err
	}
	if _, err := s.pool.Exec(ctx, `UPDATE crypto_deposits SET senders = $3 WHERE exchange = $1 AND deposit_id = $2`, venue.Name(), id, v.senders); err != nil {
		return false, err
	}
	// The travel rule: link the data another provider sent with this deposit, if any, and
	// screen the originator it names (or the payer declared): a name on a list holds the
	// deposit as a listed address does.
	originators, err := s.depositTravelRule(ctx, venue.Name(), r.Deposit, r.tenant, r.merchant, r.intent, r.value)
	if err != nil {
		return false, fmt.Errorf("travel rule: %w", err)
	}
	if v.reason == "" && len(originators) > 0 {
		switch ns, err := s.screenNames(ctx, r.tenant, originators); {
		case err != nil:
			v.reason, v.errs = ReasonScreeningFailed, append(v.errs, nameUnscreened+err.Error())
		case ns.found():
			v.reason, v.matches, v.possible = ReasonNameMatch, ns.matches(), ns.Possible
		}
	}
	if v.reason != "" {
		return false, s.holdDeposit(ctx, venue.Name(), r, v)
	}
	if r.status != ChargeConfirming {
		return false, s.leaveDeposit(ctx, venue.Name(), r)
	}
	if err := s.acceptDeposit(ctx, venue.Name(), r, ChargeConfirming, "clear"); err != nil {
		return false, err
	}
	return s.sellCharge(ctx, r.tenant, r.intent)
}

var errDecided = fmt.Errorf("%w: the deposit was decided meanwhile", ErrConflict)

// markDeposit records what screening decided about a deposit, once.
func markDeposit(ctx context.Context, tx pgx.Tx, venue, id, screening string) error {
	tag, err := tx.Exec(ctx, `UPDATE crypto_deposits SET screening = $3, decided_at = now(), updated_at = now() WHERE exchange = $1 AND deposit_id = $2 AND decided_at IS NULL`, venue, id, screening)
	if err == nil && tag.RowsAffected() == 0 {
		err = errDecided
	}
	return err
}

// acceptDeposit books a deposit that paid its charge: its coins are now the payment, to be sold.
// from is what the charge waited for, screening what the deposit's ended with.
func (s *Service) acceptDeposit(ctx context.Context, venue string, r *recorded, from, screening string) error {
	if err := s.saleAccounts(ctx, r.tenant, venue, r.Asset); err != nil {
		return err
	}
	return s.postThen(ctx, r.tenant, "crypto_deposit:"+r.intent, "crypto_deposit", r.intent, []ledger.Posting{
		{Account: ledger.Custody(venue, r.Asset), Direction: ledger.Debit, Amount: r.Units}, {Account: ledger.AssetClearing(r.Asset), Direction: ledger.Credit, Amount: r.Units}},
		func(ctx context.Context, tx pgx.Tx) error {
			if screening == "clear" {
				if err := markDeposit(ctx, tx, venue, r.ID, screening); err != nil {
					return err
				}
			}
			tag, err := tx.Exec(ctx, `UPDATE crypto_charges SET status = 'selling', updated_at = now() WHERE payment_intent_id = $1 AND status = $2`, r.intent, from)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return errDecided
			}
			_, err = tx.Exec(ctx, `UPDATE crypto_deposits SET resolution = 'applied', resolved_at = $3, updated_at = now() WHERE exchange = $1 AND deposit_id = $2`, venue, r.ID, s.cfg.Now())
			return err
		})
}

// leaveDeposit leaves a deposit nobody waited for to operations, and tells them: one that matches
// no charge, or whose charge had ended. The price is no longer honoured; they return the coins, or
// give them to the merchant with the customer's agreement (DecideDeposit).
func (s *Service) leaveDeposit(ctx context.Context, venue string, r *recorded) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := markDeposit(ctx, tx, venue, r.ID, "clear"); err != nil {
			return err
		}
		return s.raiseDeposit(ctx, tx, venue, r)
	})
}

// raiseDeposit marks the charge a deposit came too late for, and raises the deposit.
func (s *Service) raiseDeposit(ctx context.Context, tx pgx.Tx, venue string, r *recorded) error {
	if err := markLate(ctx, tx, r); err != nil {
		return err
	}
	day := s.cfg.Now().In(brt)
	return db.As(ctx, tx, func() error { // the exception is the platform's, also when a partner's officer released the deposit
		return saveRun(ctx, tx, PlatformTenant, &ReconRun{ID: ids.New("rr"), Kind: "custody", Source: "deposit:" + venue + "/" + r.ID, Date: day.Format("2006-01-02"),
			Summary: map[string]any{"deposit": venue + "/" + r.ID}, Exceptions: []ReconItem{unapplied(venue, r.ID, r.Asset, r.intent, r.Units, false)}}, day)
	})
}

// markLate notes on a charge the deposit that came after its end. A quote that has run out and whose
// payment is not canceled yet becomes late with it (endUnpaid).
func markLate(ctx context.Context, tx pgx.Tx, r *recorded) error {
	if r.intent == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE crypto_charges SET status = CASE status WHEN 'expired' THEN 'late' ELSE status END, deposit_id = $2, txid = NULLIF($3, ''), updated_at = now()
		WHERE payment_intent_id = $1 AND status IN ('pending', 'expired', 'late')`, r.intent, r.ID, r.TxID)
	return err
}

// unapplied is the exception for a deposit that waits for operations.
func unapplied(venue, id, code, charge string, units int64, unscreened bool) ReconItem {
	a, _ := assets.Get(code)
	detail := "matches no charge: return it to the sender, or give it to the merchant it was meant for (runbook §4.19)"
	switch {
	case unscreened:
		detail = "its senders' screening never finished: nothing may be done with it until it has (runbook §4.12)"
	case charge != "":
		detail = "paid after charge " + charge + " had ended: return it, or give it to the merchant with the customer's agreement (runbook §4.19)"
	}
	return ReconItem{Kind: "unapplied_crypto_deposit", Reference: venue + "/" + id, Actual: i64(units), Detail: fmt.Sprintf("%s %s: %s", a.Format(units), code, detail)}
}

// ResumeDeposits goes on with deposits that were recorded and never decided: the process that
// recorded them stopped, or a list or a chain could not be read. It returns how many it decided.
func (s *Service) ResumeDeposits(ctx context.Context) (int, error) {
	if s.exchanges == nil {
		return 0, nil
	}
	return s.resume(ctx, `UPDATE crypto_deposits d SET updated_at = now() FROM (SELECT exchange, deposit_id FROM crypto_deposits WHERE decided_at IS NULL AND updated_at < now() - interval '1 minute'
		ORDER BY updated_at LIMIT 200 FOR UPDATE SKIP LOCKED) x WHERE d.exchange = x.exchange AND d.deposit_id = x.deposit_id RETURNING d.exchange, d.deposit_id`,
		func(ctx context.Context, x openRow) (bool, error) {
			venue, ok := s.exchanges.Venue(x.tenant)
			if !ok {
				return false, fmt.Errorf("venue %s is not configured", x.tenant)
			}
			_, err := s.decideDeposit(ctx, venue, x.id)
			return err == nil, err
		})
}

// ---------------------------------------------------------------- the sale

// sale is a payment whose coins are being sold, and the last attempt.
type sale struct {
	venue, asset, network, txid, merchant, status string
	units                                         int64
	attempt                                       int
	ordered                                       int64
	askedAt                                       *time.Time // nil: no attempt is open
	fill                                          *traded
}

func (s *Service) getSale(ctx context.Context, tenantID, id string) (*sale, error) {
	x := &sale{}
	var fill []byte
	if err := s.pool.QueryRow(ctx, `SELECT exchange, asset, network, COALESCE(txid, ''), merchant_id, status, units, sale_attempt, COALESCE(sale_units, 0), sale_asked_at, sale_fill
		FROM crypto_charges WHERE tenant_id = $1 AND payment_intent_id = $2`, tenantID, id).
		Scan(&x.venue, &x.asset, &x.network, &x.txid, &x.merchant, &x.status, &x.units, &x.attempt, &x.ordered, &x.askedAt, &fill); err != nil {
		return nil, err
	}
	if fill != nil {
		x.fill = &traded{}
		return x, json.Unmarshal(fill, x.fill)
	}
	return x, nil
}

// order is the last attempt, as the venue knows it.
func (x *sale) order(id string) exchange.Order {
	if x.attempt > 1 {
		id = fmt.Sprintf("%s-%d", id, x.attempt)
	}
	o := exchange.Order{ClientID: id, Side: exchange.Sell, Base: x.asset, Quote: assets.Base, BaseUnits: x.ordered}
	if x.askedAt != nil {
		o.PlacedAt = *x.askedAt
	}
	return o
}

// sellCharge sells the coins that paid a charge and credits the merchant the payment's amount less
// the fee, whatever the market did meanwhile: the platform's result takes the difference. An
// attempt that was refused, or never arrived, is made again; one without an answer is asked about
// first. It reports whether the payment is settled.
func (s *Service) sellCharge(ctx context.Context, tenantID, id string) (bool, error) {
	x, err := s.getSale(ctx, tenantID, id)
	if err != nil || x.status != ChargeSelling {
		return false, err
	}
	venue, err := s.venue(x.venue)
	if err != nil {
		return false, err
	}
	if x.fill == nil && x.askedAt != nil {
		f, err := venue.FindOrder(ctx, x.order(id))
		if done, err := s.concludeSale(ctx, id, x, f, err); !done {
			return false, err
		}
	}
	if x.fill == nil { // no attempt is open: make the next one
		if err := s.nextSale(ctx, venue, id, x); err != nil {
			return false, err
		}
	}
	if x.fill == nil {
		actx, cancel := s.asking(ctx, *x.askedAt)
		defer cancel()
		f, err := venue.Market(actx, x.order(id))
		if done, err := s.concludeSale(ctx, id, x, f, err); !done || x.fill == nil {
			if err == nil && done {
				err = fmt.Errorf("%s did not take the sale of %s; it is asked again", x.venue, id)
			}
			return false, err
		}
	}
	return true, s.bookSale(ctx, tenantID, id, x)
}

// nextSale opens an attempt to sell what the venue takes of the coins. Too few of them for the
// venue stay with the platform, as what rounding leaves over does.
func (s *Service) nextSale(ctx context.Context, venue exchange.Exchange, id string, x *sale) error {
	lot, err := venue.Lot(ctx, x.asset, assets.Base)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	b, err := venue.Book(ctx, x.asset, assets.Base)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	a, _ := assets.Get(x.asset)
	units, err := orderSize(lot, exchange.Sell, a, x.units, b.Bid)
	if errors.Is(err, ErrInvalid) {
		return s.keepSale(ctx, id, x, traded{FeeAsset: assets.Base})
	}
	if err != nil {
		return err
	}
	now := s.cfg.Now()
	tag, err := s.pool.Exec(ctx, `UPDATE crypto_charges SET sale_attempt = sale_attempt + 1, sale_units = $3, sale_asked_at = $4, updated_at = now()
		WHERE payment_intent_id = $1 AND status = 'selling' AND sale_attempt = $2 AND sale_asked_at IS NULL AND sale_fill IS NULL`, id, x.attempt, units, now)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: the sale of %s goes on elsewhere", ErrConflict, id)
	}
	x.attempt, x.ordered, x.askedAt = x.attempt+1, units, &now
	return nil
}

// concludeSale notes what the venue said about the open attempt. It reports false while the coins
// may have been sold.
func (s *Service) concludeSale(ctx context.Context, id string, x *sale, f exchange.Fill, err error) (bool, error) {
	if err == nil {
		err := s.keepSale(ctx, id, x, tradedBy(f))
		return err == nil, err
	}
	if s.failure(err, *x.askedAt) == "" {
		return false, fmt.Errorf("the outcome of a sale is not known yet: %w", err)
	}
	s.log.Warn("a crypto payment was not sold", "payment_intent", id, "venue", x.venue, "attempt", x.attempt, "err", err)
	if err := s.dropSale(ctx, id, x); err != nil {
		return false, err
	}
	return true, nil
}

// dropSale closes an attempt that sold nothing: the next one may follow.
func (s *Service) dropSale(ctx context.Context, id string, x *sale) error {
	_, err := s.pool.Exec(ctx, `UPDATE crypto_charges SET sale_asked_at = NULL, updated_at = now() WHERE payment_intent_id = $1 AND sale_attempt = $2 AND sale_fill IS NULL`, id, x.attempt)
	if err == nil {
		x.askedAt = nil
	}
	return err
}

// keepSale keeps what was sold before it is booked. The first account of it stands.
func (s *Service) keepSale(ctx context.Context, id string, x *sale, t traded) error {
	b, _ := json.Marshal(t)
	var kept []byte
	if err := s.pool.QueryRow(ctx, `UPDATE crypto_charges SET sale_fill = COALESCE(sale_fill, $2), updated_at = now() WHERE payment_intent_id = $1 RETURNING sale_fill`, id, b).Scan(&kept); err != nil {
		return err
	}
	x.fill = &traded{}
	return json.Unmarshal(kept, x.fill)
}

func (s *Service) saleAccounts(ctx context.Context, tenantID, venue, code string) error {
	if err := s.conversionAccts(ctx, tenantID); err != nil {
		return err
	}
	return s.ensure(ctx, tenantID, custodyAcct(venue, code), custodyAcct(venue, assets.Base), clearingAcct(code), resultAcct(code), venueFeesAcct(code))
}

// bookSale books the sale and ends the payment.
func (s *Service) bookSale(ctx context.Context, tenantID, id string, x *sale) error {
	pi, err := s.GetIntent(ctx, tenantID, id)
	if err != nil {
		return err
	}
	if err := s.saleAccounts(ctx, tenantID, x.venue, x.asset); err != nil {
		return err
	}
	feeBRL, feeAsset := x.fill.fees(x.asset)
	ps := append([]ledger.Posting{{Account: ledger.AssetClearing(x.asset), Direction: ledger.Debit, Amount: x.units},
		{Account: ledger.Custody(x.venue, x.asset), Direction: ledger.Credit, Amount: x.fill.AssetUnits + feeAsset},
		{Account: ledger.VenueFees(x.asset), Direction: ledger.Debit, Amount: feeAsset}}, assetResult(x.asset, x.units-x.fill.AssetUnits)...)
	if err := s.post(ctx, tenantID, "crypto_sale:"+id, "crypto_sale", id, nonZero(ps)); err != nil {
		return err
	}
	fee := pi.Amount * s.cryptoFeeBps() / 10000
	net, raised := pi.Amount-fee, x.fill.BRLUnits-feeBRL
	ps = append([]ledger.Posting{{Account: ledger.MerchantWallet(x.merchant), Direction: ledger.Credit, Amount: net}, adds(ledger.Custody(x.venue, assets.Base), raised),
		{Account: ledger.AccRevenueConversionFees, Direction: ledger.Credit, Amount: fee}}, result(raised-pi.Amount)...)
	ps = nonZero(append(ps, ledger.SafeguardTopup(net)...))
	now := s.cfg.Now()
	receipt := receiptInput{Method: map[string]any{"type": "crypto", "asset": x.asset, "network": x.network, "txid": x.txid}, At: now}
	posted, err := s.postAlso(ctx, tenantID, "crypto_settle:"+id, "crypto_settle", id, ps, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE payment_intents SET status = $3, amount_captured = amount, fee = $4, settlement_mode = 'instant', captured_at = $5, receipt_input = $6, updated_at = now()
			WHERE tenant_id = $1 AND id = $2`, tenantID, id, StatusCaptured, fee, now, s.receiptJSON(receipt)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE crypto_charges SET status = 'paid', proceeds = $2, paid_at = $3, updated_at = now() WHERE payment_intent_id = $1`, id, raised, now); err != nil {
			return err
		}
		return s.tell(ctx, tx, tenantID, x.merchant, eventCaptured, capturedEvent(pi, pi.Amount), "venda de "+reais(pi.Amount)+" paga em "+x.asset+".")
	})
	if err != nil || !posted {
		return err
	}
	if m, err := s.GetMerchant(ctx, tenantID, x.merchant); err == nil {
		s.issueReceipt(ctx, tenantID, pi, m, receipt)
	}
	return nil
}

// ResumeCryptoSales goes on with payments whose coins are not known to be sold. A venue that keeps
// refusing is asked less often, up to every half hour. It returns how many it settled.
func (s *Service) ResumeCryptoSales(ctx context.Context) (int, error) {
	return s.resume(ctx, `UPDATE crypto_charges SET updated_at = now() WHERE payment_intent_id IN (SELECT payment_intent_id FROM crypto_charges
		WHERE status = 'selling' AND updated_at < now() - LEAST(GREATEST(sale_attempt, 1), 30) * interval '1 minute' ORDER BY updated_at LIMIT 200 FOR UPDATE SKIP LOCKED) RETURNING tenant_id::text, payment_intent_id`,
		func(ctx context.Context, x openRow) (bool, error) { return s.sellCharge(ctx, x.tenant, x.id) })
}

// ---------------------------------------------------------------- the end of a quote

// ExpireCryptoCharges ends the quotes nobody paid in time: their payments are canceled. A quote
// waits until its venue's deposits were read after its end, and one whose payment the network has
// not confirmed ends after three days.
func (s *Service) ExpireCryptoCharges(ctx context.Context, now time.Time) (int, error) {
	rows, err := s.pool.Query(ctx, `SELECT c.payment_intent_id, c.tenant_id::text FROM crypto_charges c LEFT JOIN crypto_polls p USING (exchange, asset)
		WHERE (c.status = 'pending' AND c.expires_at < $1 AND (p.read_at > c.expires_at OR c.expires_at < $2))
			OR (c.status = 'confirming' AND c.expires_at < $3 AND NOT EXISTS (SELECT 1 FROM crypto_deposits d WHERE d.exchange = c.exchange AND d.deposit_id = c.deposit_id))
		ORDER BY c.expires_at LIMIT 1000`, now, now.Add(-unreadFor), now.Add(-confirmWithin))
	if err != nil {
		return 0, err
	}
	type due struct{ pi, tenant string }
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (due, error) {
		var x due
		return x, r.Scan(&x.pi, &x.tenant)
	})
	if err != nil {
		return 0, err
	}
	n := 0
	var failed error
	for _, x := range all {
		// Processing: the network never confirmed the payment, or the process that quoted it
		// stopped before showing it.
		err := s.endUnpaid(ctx, x.tenant, x.pi, "expired", false, StatusRequiresAction, StatusProcessing)
		if errors.Is(err, ErrConflict) { // the payment ended some other way, and its quote did not
			_, err = s.pool.Exec(ctx, `UPDATE crypto_charges SET status = 'expired', updated_at = now() WHERE payment_intent_id = $1 AND status IN ('pending', 'confirming')`, x.pi)
		}
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("crypto charge of %s: %w", x.pi, err))
			continue
		}
		n++
	}
	return n, failed
}

// ---------------------------------------------------------------- deposits left to operations

// What operations did with a deposit nobody waited for.
const (
	DepositReturned = "returned" // sent back to who sent it, at the venue
	DepositCredited = "credited" // given to a merchant, who keeps the coins or converts them
)

// DecideDeposit records what operations did with a deposit that paid nothing. Returned: they sent
// it back at the venue, all of it. Credited: the coins become the holding of a merchant, the one
// whose charge it came too late for unless another is named. The exceptions about it end with it.
func (s *Service) DecideDeposit(ctx context.Context, venue, id, as, merchantID, note, actor string) error {
	if as != DepositReturned && as != DepositCredited {
		return invalid("a deposit is returned or credited")
	}
	if note == "" {
		return invalid("a note saying why is required")
	}
	r, err := s.recordedDeposit(ctx, venue, id)
	if err != nil {
		return err
	}
	switch {
	case !r.decided:
		return fmt.Errorf("%w: its senders are not screened yet", ErrConflict)
	case !slices.Contains([]string{"unscreened", "clear", "released"}, r.screening):
		return fmt.Errorf("%w: compliance holds it", ErrConflict)
	case r.resolution == "applied":
		return fmt.Errorf("%w: it is payment %s", ErrConflict, r.intent)
	case r.resolution != "":
		return fmt.Errorf("%w: it was %s before", ErrConflict, r.resolution)
	}
	end := func(ctx context.Context, tx pgx.Tx) error {
		var to *string
		if as == DepositCredited {
			to = &merchantID
		}
		tag, err := tx.Exec(ctx, `UPDATE crypto_deposits SET resolution = $3, resolved_at = $4, credited_to = $5, updated_at = now() WHERE exchange = $1 AND deposit_id = $2 AND resolution IS NULL`,
			venue, id, as, s.cfg.Now(), to)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errDecided
		}
		return endUnapplied(ctx, tx, "unapplied_crypto_deposit", venue+"/"+id, "crypto_deposit."+as, as+": "+note, actor,
			map[string]any{"asset": r.Asset, "units": r.Units, "merchant": merchantID, "note": note})
	}
	if as == DepositReturned {
		merchantID = ""
		return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return end(ctx, tx) })
	}
	if merchantID == "" {
		merchantID = r.merchant
	}
	tenant, err := s.recipient(ctx, merchantID)
	if err != nil {
		return err
	}
	if err := s.ensure(ctx, tenant, custodyAcct(venue, r.Asset), holdingAcct(merchantID, r.Asset)); err != nil {
		return err
	}
	a, _ := assets.Get(r.Asset)
	posted, err := s.postAlso(ctx, tenant, "deposit_credit:"+venue+"/"+id, "crypto_deposit_credit", "deposit:"+venue+"/"+id, []ledger.Posting{
		{Account: ledger.Custody(venue, r.Asset), Direction: ledger.Debit, Amount: r.Units}, {Account: ledger.MerchantHolding(merchantID, r.Asset), Direction: ledger.Credit, Amount: r.Units}},
		func(ctx context.Context, tx pgx.Tx) error {
			if err := end(ctx, tx); err != nil {
				return err
			}
			return webhooks.Enqueue(ctx, tx, tenant, "crypto.deposit.credited", map[string]any{"merchant_id": merchantID, "asset": r.Asset, "amount": a.Format(r.Units), "txid": r.TxID})
		})
	if err == nil && !posted {
		err = errDecided
	}
	return err
}

// recipient is the tenant of the merchant operations gives a deposit or a credit to, who must be
// active.
func (s *Service) recipient(ctx context.Context, merchantID string) (string, error) {
	var tenantID string
	err := s.pool.QueryRow(ctx, `SELECT tenant_id::text FROM merchants WHERE id = $1`, merchantID).Scan(&tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", invalid("name the merchant it was meant for")
	}
	if err != nil {
		return "", err
	}
	m, err := s.GetMerchant(ctx, tenantID, merchantID)
	if err != nil {
		return "", err
	}
	return tenantID, requireActive(m)
}

// endUnapplied closes the exceptions about money that waited for operations, and writes what they
// did to the audit trail.
func endUnapplied(ctx context.Context, tx pgx.Tx, kind, reference, action, resolution, actor string, detail map[string]any) error {
	if _, err := tx.Exec(ctx, `UPDATE recon_exceptions SET resolved_at = now(), resolved_by = $3, resolution = $4 WHERE kind = $1 AND reference = $2 AND resolved_at IS NULL`,
		kind, reference, actor, resolution); err != nil {
		return err
	}
	return audit(ctx, tx, PlatformTenant, actor, action, reference, detail)
}

// ---------------------------------------------------------------- sandbox

// SimulateCryptoPayment pays a pending crypto charge from the sandbox's exchange, as the
// customer's wallet would, then polls. From is the wallet it comes from (the sandbox's clean
// customer wallet when empty; a sandbox sanctioned address shows a held deposit). Sandbox
// only.
func (s *Service) SimulateCryptoPayment(ctx context.Context, tenantID, id, from string) (*Intent, error) {
	mem, ok := s.sandboxExchange()
	if !ok {
		return nil, fmt.Errorf("%w: the sandbox exchange is not running", ErrDisabled)
	}
	var c CryptoCharge
	if err := s.pool.QueryRow(ctx, `SELECT asset, network, address, memo, units FROM crypto_charges WHERE tenant_id = $1 AND payment_intent_id = $2 AND status = 'pending'`,
		tenantID, id).Scan(&c.Asset, &c.Network, &c.Address, &c.Memo, &c.Units); err != nil {
		return nil, fmt.Errorf("%w: no pending crypto charge", ErrNotFound)
	}
	if from == "" {
		from = exchange.SandboxSenders[c.Network]
	}
	mem.SimulateDepositFrom(from, c.Asset, c.Network, c.Address, c.Memo, c.Units)
	if _, err := s.PollCryptoDeposits(db.Everywhere(ctx)); err != nil { // as the job does, for everybody
		return nil, err
	}
	return s.GetIntent(ctx, tenantID, id)
}
