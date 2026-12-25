package payments

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/assets"
	"github.com/monolito123/Gooners/payments/platform/internal/brokerage"
	"github.com/monolito123/Gooners/payments/platform/internal/db"
	"github.com/monolito123/Gooners/payments/platform/internal/exchange"
	"github.com/monolito123/Gooners/payments/platform/internal/fx"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
)

// What an exchange, a currency provider or a broker is asked to do has an outcome only they know,
// and the answer can be lost (docs/09 §2.1). So each conversion, transfer, sale of a crypto payment
// and order at B3 goes the same way:
//
//  1. the merchant's money is set aside, together with a row that says what is being asked;
//  2. the venue is asked, once, within askWithin;
//  3. its answer is booked: done, or refused and the money given back;
//  4. without an answer the row stays processing, and a job asks what became of it every minute.
//
// Nothing is given back while it may have been done, and nothing is asked for twice.

const (
	// askWithin is how long after its row was written a question may still leave for the venue. It
	// ends well before LostAfter, from when on what a venue has never seen is taken as never asked.
	askWithin = time.Minute
	// sayWithin is what is left of a request's time to write down, and to say, what is known.
	sayWithin = 10 * time.Second
)

// Why a payout, a conversion, a transfer or an order failed, as the API says it.
const (
	FailedRefused     = "refused"      // the venue did not take it
	FailedNotReceived = "not_received" // it never reached the venue
	FailedNetworkFee  = "network_fee"  // the network charges too much for it now
	FailedReturned    = "returned"     // the bank abroad sent the money back
	FailedByOperator  = "canceled"     // the platform ended it, knowing that nothing was done
)

// asking bounds a call to a venue by when its row was written, and by the end of the request.
func (s *Service) asking(ctx context.Context, askedAt time.Time) (context.Context, context.CancelFunc) {
	left := askWithin - s.cfg.Now().Sub(askedAt)
	if end, ok := ctx.Deadline(); ok {
		left = min(left, time.Until(end)-sayWithin)
	}
	return context.WithTimeout(ctx, left)
}

// failure is what a venue's error says about what it was asked at askedAt: the reason it failed
// for, or "" while it may have been done.
func (s *Service) failure(err error, askedAt time.Time) string {
	switch {
	case errors.Is(err, exchange.ErrFee):
		return FailedNetworkFee
	case errors.Is(err, exchange.ErrRefused), errors.Is(err, fx.ErrRefused), errors.Is(err, brokerage.ErrRefused):
		return FailedRefused
	case errors.Is(err, exchange.ErrNotFound), errors.Is(err, fx.ErrNotFound), errors.Is(err, brokerage.ErrNotFound):
		if s.cfg.Now().Sub(askedAt) >= exchange.LostAfter {
			return FailedNotReceived
		}
	}
	return ""
}

// openRow is something that waits for its outcome.
type openRow struct{ tenant, id string }

// resume runs do for each row that claim returns (its tenant and ID), and reports how many ended.
// One that fails does not hold up the others.
func (s *Service) resume(ctx context.Context, claim string, do func(context.Context, openRow) (bool, error), args ...any) (int, error) {
	rows, err := s.pool.Query(ctx, claim, args...)
	if err != nil {
		return 0, err
	}
	todo, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (openRow, error) {
		var x openRow
		return x, r.Scan(&x.tenant, &x.id)
	})
	if err != nil {
		return 0, err
	}
	n := 0
	var failed error
	for _, x := range todo {
		if ctx.Err() != nil {
			break // a venue is slow or down: the next minute goes on
		}
		ended, err := do(ctx, x)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", x.id, err))
		} else if ended {
			n++
		}
	}
	return n, failed
}

// resultAcct is the platform's own result in an asset other than reais.
func resultAcct(code string) ledger.Account {
	return ledger.Account{ID: ledger.AssetResult(code), Code: "revenue.conversion_result", Currency: code, NormalSide: ledger.Credit, AllowNegative: true}
}

// assetResult books n units more (or less) than were promised.
func assetResult(code string, n int64) []ledger.Posting {
	switch {
	case n > 0:
		return []ledger.Posting{{Account: ledger.AssetResult(code), Direction: ledger.Credit, Amount: n}}
	case n < 0:
		return []ledger.Posting{{Account: ledger.AssetResult(code), Direction: ledger.Debit, Amount: -n}}
	}
	return nil
}

// adds is the line that adds n to what is held in an asset account, or takes it when n is negative.
func adds(account string, n int64) ledger.Posting {
	if n < 0 {
		return ledger.Posting{Account: account, Direction: ledger.Credit, Amount: -n}
	}
	return ledger.Posting{Account: account, Direction: ledger.Debit, Amount: n}
}

// nonZero drops the lines that move nothing: the parts of a very small trade can round to zero.
func nonZero(ps []ledger.Posting) []ledger.Posting {
	return slices.DeleteFunc(ps, func(p ledger.Posting) bool { return p.Amount == 0 })
}

func ordersInTransit() ledger.Account {
	return ledger.Account{ID: ledger.AccOrdersInTransit, Code: "liability.orders_in_transit", Currency: assets.Base, NormalSide: ledger.Credit}
}

// prorate is n × part ÷ whole, rounded down.
func prorate(n, part, whole int64) int64 {
	if part == whole {
		return n
	}
	v := new(big.Int).Mul(big.NewInt(n), big.NewInt(part))
	return v.Quo(v, big.NewInt(whole)).Int64()
}

// ---------------------------------------------------------------- what operators find out

// openOutcomes is what has had no outcome for so long that a person must ask the venue: half an
// hour, or a day for a transfer the venue has accepted.
const openOutcomes = `
	SELECT 'payout' AS kind, id, tenant_id::text AS tenant, merchant_id AS merchant, 'bank' AS venue, 'BRL' AS asset, amount AS units, '' AS side, created_at AS since, '' AS ref
		FROM payouts WHERE status = 'processing' AND created_at < now() - interval '30 minutes'
	UNION ALL SELECT 'conversion', id, tenant_id::text, merchant_id, venue, asset, COALESCE(ordered_units, asset_units), side, asked_at, COALESCE(venue_ref, '')
		FROM conversions WHERE status = 'processing' AND asked_at < now() - interval '30 minutes'
	UNION ALL SELECT CASE kind WHEN 'crypto' THEN 'crypto_withdrawal' ELSE 'international_payout' END, id, tenant_id::text, merchant_id, venue, asset, units, '', created_at, COALESCE(venue_ref, '')
		FROM asset_transfers WHERE status = 'processing' AND created_at < now() - CASE WHEN venue_ref IS NULL THEN interval '30 minutes' ELSE interval '24 hours' END
	UNION ALL SELECT 'crypto_sale', c.payment_intent_id, c.tenant_id::text, c.merchant_id, c.exchange, c.asset, COALESCE(c.sale_units, c.units), 'sell', d.resolved_at, ''
		FROM crypto_charges c JOIN crypto_deposits d ON d.matched_to = c.payment_intent_id AND d.resolution = 'applied' WHERE c.status = 'selling' AND d.resolved_at < now() - interval '30 minutes'
	UNION ALL SELECT 'investment_order', id, tenant_id::text, merchant_id, broker, ticker, quantity, side, asked_at, ''
		FROM investment_orders WHERE status = 'processing' AND asked_at < now() - interval '30 minutes'`

// OpenOutcome is something a venue was asked for and has not told the outcome of.
type OpenOutcome struct {
	Kind     string    `json:"kind"`
	ID       string    `json:"id"`
	Tenant   string    `json:"tenant_id"`
	Merchant string    `json:"merchant_id"`
	Venue    string    `json:"venue"`
	What     string    `json:"what"`
	Since    time.Time `json:"since"`
	LookFor  []string  `json:"look_for"` // what the venue knows it by
}

// OpenOutcomes lists what waits for an operator (runbook §4.19), oldest first.
func (s *Service) OpenOutcomes(ctx context.Context) ([]OpenOutcome, error) {
	rows, err := s.pool.Query(ctx, `SELECT kind, id, tenant, merchant, venue, asset, units, side, since, ref FROM (`+openOutcomes+`) x ORDER BY since, id`)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (OpenOutcome, error) {
		var o OpenOutcome
		var code, side, ref string
		var units int64
		err := r.Scan(&o.Kind, &o.ID, &o.Tenant, &o.Merchant, &o.Venue, &code, &units, &side, &o.Since, &ref)
		amount := strconv.FormatInt(units, 10) // shares
		if a, err := assets.Get(strings.TrimSpace(code)); err == nil {
			amount = a.Format(units)
		}
		o.What = strings.TrimSpace(side + " " + amount + " " + strings.TrimSpace(code))
		if ref != "" {
			o.LookFor = append(o.LookFor, ref)
		}
		return o, err
	})
	if err != nil {
		return nil, err
	}
	for i := range out {
		o := &out[i]
		switch o.Kind {
		case "crypto_sale":
			x, err := s.getSale(ctx, o.Tenant, o.ID)
			if err != nil {
				return nil, err
			}
			if x.askedAt != nil {
				o.LookFor = append(o.LookFor, exchange.ReferenceAt(o.Venue, x.order(o.ID).ClientID))
			}
		case "investment_order":
			x, err := s.investmentOrder(ctx, o.Tenant, o.ID)
			if err != nil {
				return nil, err
			}
			for _, l := range x.legs {
				if l.State == "" {
					o.LookFor = append(o.LookFor, fmt.Sprintf("%s: %d %s", l.ClientID, l.Quantity, l.Ticker))
				}
			}
		default:
			o.LookFor = append(o.LookFor, fx.ReferenceAt(o.Venue, exchange.ReferenceAt(o.Venue, o.ID)))
		}
	}
	return out, nil
}

// Verdict is what an operator found out at a venue about something it never answered for.
type Verdict struct {
	ID   string // of the payout, the conversion, the withdrawal, the payment abroad, the order, or the payment made in crypto
	Part int    // of an order at B3: 1 is its first. Not needed when only one has no outcome
	Done bool   // it was carried out; otherwise the venue did nothing about it and will not

	// What the venue did.
	Ref      string // its own number for it; of a payout, the Pix's end-to-end ID
	TxID     string // of a withdrawal
	Executed string // the asset it traded, or the shares
	Reais    int64  // what they cost or raised, in centavos, before fees
	Fee      string // what it charged, in FeeAsset
	FeeAsset string // reais when empty; a transfer's is always in its asset

	Note, Actor string
}

var errEnded = fmt.Errorf("%w: it has an outcome", ErrConflict)

// SettleOutcome books what an operator found out, as if the venue had said it (runbook §4.19), and
// returns what the platform now says about it. It goes to the audit trail first.
func (s *Service) SettleOutcome(ctx context.Context, v Verdict) (string, error) {
	if v.Note == "" || v.Actor == "" {
		return "", invalid("a note saying how it was found out, and who did, are required")
	}
	if v.Done && v.Ref == "" {
		return "", invalid("the venue's number for it is required")
	}
	prefix, _, _ := strings.Cut(v.ID, "_")
	x, ok := map[string]struct {
		table  string
		settle func(context.Context, string, Verdict) (time.Time, func() (string, error), error)
	}{"po": {"payouts", s.settlePayout}, "cv": {"conversions", s.settleConversion}, "cw": {"asset_transfers", s.settleOutgoing}, "ip": {"asset_transfers", s.settleOutgoing},
		"inv": {"investment_orders", s.settleOrder}, "pi": {"crypto_charges", s.settleSale}}[prefix]
	if !ok {
		return "", invalid("%q is not a payout, a conversion, a withdrawal, a payment abroad, an order at B3 or a payment", v.ID)
	}
	key := "id"
	if prefix == "pi" {
		key = "payment_intent_id"
	}
	var tenantID string
	err := s.pool.QueryRow(ctx, `SELECT tenant_id::text FROM `+x.table+` WHERE `+key+` = $1`, v.ID).Scan(&tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	askedAt, book, err := x.settle(ctx, tenantID, v)
	if err != nil {
		return "", err
	}
	if s.cfg.Now().Sub(askedAt) < exchange.LostAfter {
		return "", fmt.Errorf("%w: the venue was asked a moment ago, and the platform is finding out", ErrConflict)
	}
	as := "outcome.failed"
	if v.Done {
		as = "outcome.done"
	}
	if err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return audit(ctx, tx, tenantID, v.Actor, as, v.ID, map[string]any{"part": v.Part, "ref": v.Ref, "txid": v.TxID, "executed": v.Executed, "reais": v.Reais, "fee": v.Fee, "fee_asset": v.FeeAsset, "note": v.Note})
	}); err != nil {
		return "", err
	}
	return book()
}

// traded is what a verdict says was traded of a.
func (v Verdict) traded(a assets.Asset) (traded, error) {
	t := traded{Ref: v.Ref, BRLUnits: v.Reais, FeeAsset: nonEmpty(strings.ToUpper(v.FeeAsset), assets.Base)}
	var err error
	if t.AssetUnits, err = a.Parse(v.Executed); err != nil || t.AssetUnits <= 0 || t.BRLUnits <= 0 {
		return t, invalid("how much %s was traded, and for how many centavos, are required", a.Code)
	}
	if v.Fee == "" {
		return t, nil
	}
	in, err := assets.Get(t.FeeAsset)
	if err == nil {
		t.FeeUnits, err = in.Parse(v.Fee)
	}
	if err != nil || t.FeeUnits < 0 {
		return t, invalid("%q is not a fee in %s", v.Fee, t.FeeAsset)
	}
	if inBRL, inAsset := t.fees(a.Code); inBRL >= t.BRLUnits || inAsset >= t.AssetUnits {
		return t, invalid("the fee is as much as what was traded")
	}
	return t, nil
}

func (s *Service) settleConversion(ctx context.Context, tenantID string, v Verdict) (time.Time, func() (string, error), error) {
	c, err := s.GetConversion(ctx, tenantID, v.ID)
	if err != nil {
		return time.Time{}, nil, err
	}
	if c.Status != ConversionProcessing {
		return c.askedAt, nil, errEnded
	}
	if c.fill != nil {
		return c.askedAt, nil, fmt.Errorf("%w: the trade is known, and could not be booked yet: the logs say why", ErrConflict)
	}
	a, err := assets.Get(c.Asset)
	if err != nil {
		return c.askedAt, nil, err
	}
	var t traded
	if v.Done {
		if t, err = v.traded(a); err != nil {
			return c.askedAt, nil, err
		}
		if c.Kind == "crypto" && t.AssetUnits > c.ordered {
			return c.askedAt, nil, invalid("the order was for %s %s only", a.Format(c.ordered), a.Code)
		}
	}
	return c.askedAt, func() (string, error) {
		if !v.Done {
			err = s.failConversion(ctx, tenantID, c, FailedByOperator, v.Note)
		} else if t, err = s.keepTrade(ctx, c.ID, t); err == nil {
			err = s.bookConversion(ctx, tenantID, c, t)
		}
		if err != nil {
			return "", err
		}
		c, err := s.GetConversion(ctx, tenantID, c.ID)
		if err != nil {
			return "", err
		}
		return c.Status, nil
	}, nil
}

func (s *Service) settleOutgoing(ctx context.Context, tenantID string, v Verdict) (time.Time, func() (string, error), error) {
	t, err := s.getOutgoing(ctx, tenantID, v.ID)
	if err != nil {
		return time.Time{}, nil, err
	}
	if t.status != OutgoingProcessing {
		return t.askedAt, nil, errEnded
	}
	out := exchange.Transfer{ID: v.Ref, State: exchange.Sent, TxID: v.TxID}
	if v.Done && v.Fee != "" {
		a, err := assets.Get(t.asset)
		if err == nil {
			out.FeeUnits, err = a.Parse(v.Fee)
		}
		if err != nil || out.FeeUnits < 0 {
			return t.askedAt, nil, invalid("%q is not a fee in %s", v.Fee, t.asset)
		}
		out.HasFee = true
	}
	return t.askedAt, func() (string, error) {
		if !v.Done {
			err = s.giveOutgoingBack(ctx, t, OutgoingProcessing, FailedByOperator, v.Note)
		} else if err = s.keepOutgoing(ctx, t, out); db.IsUniqueViolation(err) {
			return "", fmt.Errorf("%w: %s is another transfer's number", ErrConflict, v.Ref)
		} else if err == nil {
			err = s.bookSent(ctx, t)
		}
		if err != nil {
			return "", err
		}
		t, err := s.getOutgoing(ctx, tenantID, t.id)
		if err != nil {
			return "", err
		}
		return t.status, nil
	}, nil
}

func (s *Service) settleOrder(ctx context.Context, tenantID string, v Verdict) (time.Time, func() (string, error), error) {
	o, err := s.investmentOrder(ctx, tenantID, v.ID)
	if err != nil {
		return time.Time{}, nil, err
	}
	if o.Status != OrderProcessing {
		return o.askedAt, nil, errEnded
	}
	var open []int
	for i, l := range o.legs {
		if l.State == "" && (v.Part == 0 || v.Part == i+1) {
			open = append(open, i)
		}
	}
	if len(open) != 1 {
		return o.askedAt, nil, invalid("say which of the order's %d parts it is: %d of them have no outcome", len(o.legs), len(open))
	}
	i := open[0]
	leg := o.legs[i]
	leg.State, leg.Reason, leg.Detail = OrderFailed, FailedByOperator, v.Note
	if v.Done {
		leg.State, leg.Ref, leg.Gross, leg.Reason = OrderExecuted, v.Ref, v.Reais, ""
		if leg.Executed, err = strconv.ParseInt(v.Executed, 10, 64); err != nil || leg.Executed <= 0 || leg.Executed > leg.Quantity || leg.Gross <= 0 {
			return o.askedAt, nil, invalid("how many of the %d %s were traded, and for how many centavos, are required", leg.Quantity, leg.Ticker)
		}
		if v.Fee != "" {
			if leg.Fees, err = assetBRL().Parse(v.Fee); err != nil || leg.Fees < 0 {
				return o.askedAt, nil, invalid("%q is not a fee in reais", v.Fee)
			}
		}
	}
	return o.askedAt, func() (string, error) {
		if ok, err := s.noteLeg(ctx, o, i, leg); err != nil || !ok {
			return "", errors.Join(err, errEnded)
		}
		o, err := s.concludeOrder(ctx, o)
		if err != nil {
			return "", err
		}
		return o.Status, nil
	}, nil
}

// settleSale only keeps what became of the sale: the periodic jobs book it, or sell the coins again,
// within two minutes.
func (s *Service) settleSale(ctx context.Context, tenantID string, v Verdict) (time.Time, func() (string, error), error) {
	x, err := s.getSale(ctx, tenantID, v.ID)
	if err != nil {
		return time.Time{}, nil, err
	}
	switch {
	case x.status != ChargeSelling || x.fill != nil:
		return time.Time{}, nil, errEnded
	case x.askedAt == nil:
		return time.Time{}, nil, fmt.Errorf("%w: the venue has refused the sale so far, and is asked again: the logs say why", ErrConflict)
	}
	a, err := assets.Get(x.asset)
	if err != nil {
		return time.Time{}, nil, err
	}
	var t traded
	if v.Done {
		if t, err = v.traded(a); err != nil {
			return time.Time{}, nil, err
		}
		if t.AssetUnits > x.ordered {
			return time.Time{}, nil, invalid("the order was for %s %s only", a.Format(x.ordered), a.Code)
		}
	}
	return *x.askedAt, func() (string, error) {
		if v.Done {
			return ChargeSelling, s.keepSale(ctx, v.ID, x, t)
		}
		return ChargeSelling, s.dropSale(ctx, v.ID, x)
	}, nil
}
