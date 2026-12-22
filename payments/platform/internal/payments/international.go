package payments

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/assets"
	"github.com/monolito123/Gooners/payments/platform/internal/db"
	"github.com/monolito123/Gooners/payments/platform/internal/exchange"
	"github.com/monolito123/Gooners/payments/platform/internal/fx"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
)

// International defaults (Config overrides them). IOF follows Decreto 6.306/2007 as amended
// by Decreto 12.499/2025: 3,5% on reais leaving for an account abroad, 0,38% on currency
// coming in; confirm the rates for each operation's nature with tax counsel (docs/09 §3).
const (
	defaultFXFeeBps    = 50
	defaultFXSpreadBps = 30
	defaultIOFOutBps   = 350
	defaultIOFInBps    = 38
)

// fxPayoutFees are what a payment abroad costs the merchant, in the currency's units.
var fxPayoutFees = map[string]int64{"USD": 5_00, "EUR": 4_00, "GBP": 4_00}

// ErrFXDisabled is an international call without a configured provider.
var ErrFXDisabled = fmt.Errorf("%w: no FX provider is configured", ErrDisabled)

func bps(v, def int) int64 {
	if v > 0 {
		return int64(v)
	}
	return int64(def)
}

func fxCurrency(code string) (assets.Asset, error) {
	a, err := assets.Get(code)
	if err != nil || !slices.Contains(fx.Currencies, a.Code) {
		return assets.Asset{}, invalid("currency must be one of USD, EUR, GBP")
	}
	return a, nil
}

func (s *Service) quoteFX(ctx context.Context, tenantID, merchantID, side string, a assets.Asset, brlUnits, assetUnits int64) (*Conversion, error) {
	if s.fx == nil {
		return nil, ErrFXDisabled
	}
	if _, err := fxCurrency(a.Code); err != nil {
		return nil, err
	}
	mid, err := s.fx.Rate(ctx, a.Code, assets.Base)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	spread := int(bps(s.cfg.FXSpreadBps, defaultFXSpreadBps))
	if side == exchange.Sell {
		spread = -spread
	}
	price, _ := assets.ApplyBps(mid, spread)
	brl, _ := assets.Get(assets.Base)
	if assetUnits > 0 {
		if brlUnits, err = assets.Convert(assetUnits, a, brl, price); err != nil {
			return nil, err
		}
	} else if assetUnits, err = assets.Convert(brlUnits, brl, a, new(big.Rat).Inv(rat(price)).FloatString(24)); err != nil {
		return nil, err
	}
	if assetUnits <= 0 || brlUnits <= 0 {
		return nil, invalid("the amount is too small to convert")
	}
	fee := brlUnits * bps(s.cfg.FXFeeBps, defaultFXFeeBps) / 10000
	iof := brlUnits * bps(s.cfg.IOFOutBps, defaultIOFOutBps) / 10000
	if side == exchange.Sell {
		iof = brlUnits * bps(s.cfg.IOFInBps, defaultIOFInBps) / 10000
	}
	return s.storeQuote(ctx, tenantID, merchantID, "fx", s.fx.Name(), side, a.Code, assetUnits, brlUnits, fee, iof, price)
}

// InternationalAccount is a merchant's account in a foreign currency: its balance, and the
// details others use to pay into it from abroad.
type InternationalAccount struct {
	Currency string     `json:"currency"`
	Units    int64      `json:"units"`
	Amount   string     `json:"amount"`
	Receive  fx.Details `json:"receive"`
}

// InternationalAccounts lists a merchant's foreign-currency accounts.
func (s *Service) InternationalAccounts(ctx context.Context, tenantID, merchantID string) ([]InternationalAccount, error) {
	if s.fx == nil {
		return nil, ErrFXDisabled
	}
	if _, err := s.GetMerchant(ctx, tenantID, merchantID); err != nil {
		return nil, err
	}
	out := []InternationalAccount{}
	for _, code := range fx.Currencies {
		a, _ := assets.Get(code)
		d, err := s.fx.AccountDetails(ctx, code, fx.Reference(merchantID))
		if err != nil {
			continue // the provider does not serve this currency
		}
		var n int64
		if bal, err := s.ledger.Balance(ctx, tenantID, ledger.MerchantHolding(merchantID, code)); err == nil {
			n = bal
		}
		out = append(out, InternationalAccount{Currency: code, Units: n, Amount: a.Format(n), Receive: d})
	}
	return out, nil
}

// creditLookBack is how far back the currency provider's statement is read: a platform that was down
// for days still finds what arrived.
const creditLookBack = 14 * 24 * time.Hour

// unappliedCredit is the exception for a credit from abroad that waits for operations.
func unappliedCredit(provider string, c fx.Credit) ReconItem {
	a, _ := assets.Get(c.Currency)
	return ReconItem{Kind: "unapplied_fx_credit", Reference: provider + "/" + c.ID, Actual: i64(c.Units), Detail: fmt.Sprintf(
		"%s %s from %s with the reference %q, which no merchant has: find out whose it is, or return it (runbook §4.19)", a.Format(c.Units), c.Currency, nonEmpty(c.Payer, "a payer without a name"), c.Reference)}
}

// PollFXCredits credits money that arrived from abroad to the merchant its reference names.
// A credit without a known reference is recorded, and raised for operations (DecideCredit).
func (s *Service) PollFXCredits(ctx context.Context, since time.Time) (int, error) {
	if s.fx == nil {
		return 0, nil
	}
	n := 0
	var failed error
	for _, code := range fx.Currencies {
		cs, err := s.fx.Credits(ctx, code, since)
		if err != nil {
			if !errors.Is(err, fx.ErrUnsupported) {
				s.log.Warn("credits from abroad", "provider", s.fx.Name(), "currency", code, "err", err)
			}
			continue
		}
		all := make([]string, len(cs))
		for i, c := range cs {
			all[i] = c.ID
		}
		rows, err := s.pool.Query(ctx, `SELECT credit_id FROM fx_credits WHERE provider = $1 AND credit_id = ANY($2)`, s.fx.Name(), all)
		if err != nil {
			return n, err
		}
		seen, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return n, err
		}
		for _, c := range cs {
			if slices.Contains(seen, c.ID) {
				continue
			}
			ok, err := s.receiveCredit(ctx, c)
			if err != nil {
				failed = errors.Join(failed, fmt.Errorf("credit %s: %w", c.ID, err))
			} else if ok {
				n++
			}
		}
	}
	return n, failed
}

// receiveCredit records a credit from abroad, once, together with its booking. It reports whether a
// merchant was credited.
func (s *Service) receiveCredit(ctx context.Context, c fx.Credit) (bool, error) {
	provider := s.fx.Name()
	record := func(ctx context.Context, db querier, merchant *string) (bool, error) {
		tag, err := db.Exec(ctx, `INSERT INTO fx_credits (provider, credit_id, currency, units, reference, payer, merchant_id) VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT DO NOTHING`,
			provider, c.ID, c.Currency, c.Units, c.Reference, c.Payer, merchant)
		return err == nil && tag.RowsAffected() == 1, err
	}
	// First of all a payment of ours that came back: whatever its reference says.
	if t, err := s.returnedPayout(ctx, c); err != nil {
		return false, err
	} else if t != nil {
		_, err = record(ctx, s.pool, &t.merchant)
		return false, err
	}
	var tenantID, merchantID string
	err := s.pool.QueryRow(ctx, `SELECT tenant_id::text, id FROM merchants WHERE fx_reference = $1`, c.Reference).Scan(&tenantID, &merchantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			fresh, err := record(ctx, tx, nil)
			if err != nil || !fresh {
				return err
			}
			day, ref := s.cfg.Now().In(brt), provider+"/"+c.ID
			return saveRun(ctx, tx, PlatformTenant, &ReconRun{ID: ids.New("rr"), Kind: "custody", Source: "credit:" + ref, Date: day.Format("2006-01-02"),
				Summary: map[string]any{"credit": ref}, Exceptions: []ReconItem{unappliedCredit(provider, c)}}, day)
		})
	}
	if err != nil {
		return false, err
	}
	return s.bookCredit(ctx, tenantID, merchantID, c, provider, func(ctx context.Context, tx pgx.Tx) error {
		fresh, err := record(ctx, tx, &merchantID)
		if err == nil && !fresh {
			err = fmt.Errorf("%w: the credit was recorded meanwhile", ErrConflict)
		}
		return err
	})
}

// returnedPayout is the payment abroad a credit brings back, given back to its merchant; nil when it
// is not one.
func (s *Service) returnedPayout(ctx context.Context, c fx.Credit) (*outgoing, error) {
	if c.Number == "" {
		return nil, nil
	}
	var tenantID, id string
	err := s.pool.QueryRow(ctx, `SELECT tenant_id::text, id FROM asset_transfers WHERE venue = $1 AND venue_ref = $2 AND kind = 'fx' AND asset = $3`, s.fx.Name(), c.Number, c.Currency).Scan(&tenantID, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t, err := s.getOutgoing(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if t.status != OutgoingFailed { // given back already: a job was first
		out, err := s.askOutgoing(ctx, t, true)
		if err != nil {
			return nil, err
		}
		if out.State != fx.Failed {
			if s.cfg.Now().Sub(c.At) > 24*time.Hour {
				return nil, nil // for operations, which find out what it is
			}
			return nil, fmt.Errorf("payment %s seems to have come back, and %s says it is %s", t.id, t.venue, out.State)
		}
		if err := s.takeBack(ctx, t, out.Reason); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// bookCredit gives a credit from abroad to a merchant, together with what also writes.
func (s *Service) bookCredit(ctx context.Context, tenantID, merchantID string, c fx.Credit, provider string, also func(context.Context, pgx.Tx) error) (bool, error) {
	if err := s.ensure(ctx, tenantID, custodyAcct(provider, c.Currency), holdingAcct(merchantID, c.Currency)); err != nil {
		return false, err
	}
	a, err := assets.Get(c.Currency)
	if err != nil {
		return false, err
	}
	return s.postAlso(ctx, tenantID, "fx_credit:"+provider+":"+c.ID, "fx_credit", c.ID, []ledger.Posting{
		{Account: ledger.Custody(provider, c.Currency), Direction: ledger.Debit, Amount: c.Units},
		{Account: ledger.MerchantHolding(merchantID, c.Currency), Direction: ledger.Credit, Amount: c.Units}}, func(ctx context.Context, tx pgx.Tx) error {
		if err := also(ctx, tx); err != nil {
			return err
		}
		return s.tell(ctx, tx, tenantID, merchantID, "international.credit.received", map[string]any{"merchant_id": merchantID, "currency": c.Currency, "amount": a.Format(c.Units), "payer": c.Payer},
			"chegou dinheiro do exterior: "+quantity(c.Currency, c.Units)+".")
	})
}

// DecideCredit records what operations did with a credit from abroad that named no merchant. Credited:
// it becomes the holding of the merchant it was meant for. Returned: they sent it back at the provider.
func (s *Service) DecideCredit(ctx context.Context, provider, id, as, merchantID, note, actor string) error {
	if as != DepositReturned && as != DepositCredited {
		return invalid("a credit is returned or credited")
	}
	if note == "" {
		return invalid("a note saying why is required")
	}
	c := fx.Credit{ID: id}
	var to *string
	var returned *time.Time
	err := s.pool.QueryRow(ctx, `SELECT currency, units, reference, payer, merchant_id, returned_at FROM fx_credits WHERE provider = $1 AND credit_id = $2`, provider, id).
		Scan(&c.Currency, &c.Units, &c.Reference, &c.Payer, &to, &returned)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return err
	case to != nil:
		return fmt.Errorf("%w: merchant %s has it", ErrConflict, *to)
	case returned != nil:
		return fmt.Errorf("%w: it was returned before", ErrConflict)
	}
	c.Currency = strings.TrimSpace(c.Currency)
	end := func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE fx_credits SET merchant_id = NULLIF($3, ''), returned_at = CASE WHEN $3 = '' THEN $4::timestamptz END WHERE provider = $1 AND credit_id = $2 AND merchant_id IS NULL AND returned_at IS NULL`,
			provider, id, merchantID, s.cfg.Now())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: it was decided meanwhile", ErrConflict)
		}
		return endUnapplied(ctx, tx, "unapplied_fx_credit", provider+"/"+id, "international_credit."+as, as+": "+note, actor,
			map[string]any{"currency": c.Currency, "units": c.Units, "merchant": merchantID, "note": note})
	}
	if as == DepositReturned {
		merchantID = ""
		return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return end(ctx, tx) })
	}
	tenantID, err := s.recipient(ctx, merchantID)
	if err != nil {
		return err
	}
	_, err = s.bookCredit(ctx, tenantID, merchantID, c, provider, end)
	return err
}

// SimulateFXCredit pays a merchant's foreign account from abroad in the sandbox.
func (s *Service) SimulateFXCredit(ctx context.Context, tenantID, merchantID, currency, amount, payer string) ([]InternationalAccount, error) {
	mem, ok := s.fx.(*fx.Memory)
	if !ok || s.cfg.Env == "production" {
		return nil, fmt.Errorf("%w: the sandbox FX provider is not running", ErrDisabled)
	}
	a, err := fxCurrency(currency)
	if err != nil {
		return nil, err
	}
	units, err := a.Parse(amount)
	if err != nil || units <= 0 {
		return nil, invalid("amount: a positive %s amount", a.Code)
	}
	if _, err := s.GetMerchant(ctx, tenantID, merchantID); err != nil {
		return nil, err
	}
	since := time.Now().Add(-time.Second)
	mem.SimulateCredit(a.Code, fx.Reference(merchantID), payer, units)
	if _, err := s.PollFXCredits(db.Everywhere(ctx), since); err != nil { // as the job does, for everybody
		return nil, err
	}
	return s.InternationalAccounts(ctx, tenantID, merchantID)
}
