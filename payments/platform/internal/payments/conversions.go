package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/assets"
	"github.com/monolito123/Gooners/payments/platform/internal/exchange"
	"github.com/monolito123/Gooners/payments/platform/internal/fx"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/webhooks"
)

// What becomes of a conversion.
const (
	ConversionQuoted     = "quoted"
	ConversionProcessing = "processing" // the venue was asked, and its answer has not come
	ConversionExecuted   = "executed"
	ConversionExpired    = "expired"
	ConversionFailed     = "failed" // nothing was traded, and the merchant has the money back
)

// Conversion is a quote to move a merchant's money between reais and another asset, and,
// once executed, its record.
type Conversion struct {
	ID         string `json:"id"`
	Object     string `json:"object"`
	Kind       string `json:"kind"`
	MerchantID string `json:"merchant_id"`
	Side       string `json:"side"` // buy: reais into the asset; sell: the asset into reais
	Asset      string `json:"asset"`
	AssetUnits int64  `json:"asset_units"`
	Amount     string `json:"amount"` // the asset, as a decimal
	BRLUnits   int64  `json:"brl_units"`
	Fee        int64  `json:"fee"`
	Tax        int64  `json:"tax"`
	Total      int64  `json:"total"` // buy: what leaves the wallet; sell: what arrives in it
	Price      string `json:"price"`
	Venue      string `json:"venue"`
	Status     string `json:"status"`
	ExpiresAt  string `json:"expires_at"`
	// Partial says that the venue traded only part of it. The amounts are of that part, and the
	// rest is back with the merchant.
	Partial       bool   `json:"partial"`
	FailureReason string `json:"failure_reason,omitempty"`

	ordered       int64 // asked of an exchange, in its lots
	providerQuote string
	askedAt       time.Time
	fill          *traded
}

// traded is what a venue did for a conversion.
type traded struct {
	Ref        string `json:"ref"`
	AssetUnits int64  `json:"asset_units"`
	BRLUnits   int64  `json:"brl_units"` // paid or raised, before the venue's fee
	FeeUnits   int64  `json:"fee_units"`
	FeeAsset   string `json:"fee_asset"`
}

// fees splits the venue's fee by what it was taken in.
func (t traded) fees(code string) (inBRL, inAsset int64) {
	switch t.FeeAsset {
	case assets.Base:
		return t.FeeUnits, 0
	case code:
		return 0, t.FeeUnits
	}
	return 0, 0
}

const conversionCols = `id, kind, merchant_id, side, asset, asset_units, brl_units, fee, tax, price, venue, status, expires_at, partial, COALESCE(reason, ''),
	COALESCE(ordered_units, 0), COALESCE(provider_quote, ''), asked_at, fill`

func scanConversion(row pgx.Row) (*Conversion, error) {
	c := &Conversion{Object: "conversion"}
	var exp time.Time
	var asked *time.Time
	var fill []byte
	if err := row.Scan(&c.ID, &c.Kind, &c.MerchantID, &c.Side, &c.Asset, &c.AssetUnits, &c.BRLUnits, &c.Fee, &c.Tax, &c.Price, &c.Venue, &c.Status, &exp, &c.Partial, &c.FailureReason,
		&c.ordered, &c.providerQuote, &asked, &fill); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	c.Asset = strings.TrimSpace(c.Asset)
	a, _ := assets.Get(c.Asset)
	c.Amount = a.Format(c.AssetUnits)
	c.ExpiresAt = exp.UTC().Format(time.RFC3339)
	if c.Side == exchange.Buy {
		c.Total = c.BRLUnits + c.Fee + c.Tax
	} else {
		c.Total = c.BRLUnits - c.Fee - c.Tax
	}
	if asked != nil {
		c.askedAt = *asked
	}
	if fill != nil {
		c.fill = &traded{}
		if err := json.Unmarshal(fill, c.fill); err != nil {
			return nil, fmt.Errorf("conversion %s: what the venue did: %w", c.ID, err)
		}
	}
	return c, nil
}

// ConversionRequest asks for a quote: an amount in reais (BRLUnits) or in the asset (Amount).
type ConversionRequest struct {
	MerchantID string
	Side       string
	Asset      string
	BRLUnits   int64
	Amount     string
}

// QuoteConversion prices a conversion for 30 seconds: crypto at the best venue, foreign
// currency at the FX provider, with the spread, the fee and, for currency, the IOF.
func (s *Service) QuoteConversion(ctx context.Context, tenantID string, r ConversionRequest) (*Conversion, error) {
	if r.Side != exchange.Buy && r.Side != exchange.Sell {
		return nil, invalid("side must be buy or sell")
	}
	m, err := s.GetMerchant(ctx, tenantID, r.MerchantID)
	if err != nil {
		return nil, err
	}
	if err := requireActive(m); err != nil {
		return nil, err
	}
	a, err := assets.Get(r.Asset)
	if err != nil || a.Code == assets.Base {
		return nil, invalid("asset must be a crypto-asset or a foreign currency")
	}
	var assetUnits int64
	if r.Amount != "" {
		if assetUnits, err = a.Parse(r.Amount); err != nil || assetUnits <= 0 {
			return nil, invalid("amount: a positive %s amount", a.Code)
		}
	} else if r.BRLUnits <= 0 {
		return nil, invalid("set brl_amount or amount")
	}
	if a.Kind == "crypto" {
		return s.quoteCrypto(ctx, tenantID, m.ID, r.Side, a, r.BRLUnits, assetUnits)
	}
	return s.quoteFX(ctx, tenantID, m.ID, r.Side, a, r.BRLUnits, assetUnits)
}

func (s *Service) quoteCrypto(ctx context.Context, tenantID, merchantID, side string, a assets.Asset, brlUnits, assetUnits int64) (*Conversion, error) {
	if s.exchanges == nil {
		return nil, ErrCryptoDisabled
	}
	venue, book, err := s.venueFor(ctx, tenantID, side, a, brlUnits, assetUnits)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	spread, market := s.cryptoSpreadBps(), book.Ask
	if side == exchange.Sell {
		market, spread = book.Bid, -spread
	}
	price, _ := assets.ApplyBps(market, spread)
	switch {
	case assetUnits > 0:
		if brlUnits, err = assets.Convert(assetUnits, a, assetBRL(), price); err != nil {
			return nil, err
		}
	default:
		if assetUnits, err = inAsset(brlUnits, a, price); err != nil {
			return nil, err
		}
	}
	if assetUnits <= 0 || brlUnits <= 0 {
		return nil, invalid("the amount is too small to convert")
	}
	// Before executing it is checked again: here, only a known minimum refuses it.
	if lot, err := venue.Lot(ctx, a.Code, assets.Base); err == nil {
		if _, err := orderSize(lot, side, a, assetUnits, market); err != nil {
			return nil, err
		}
	}
	fee := brlUnits * s.cryptoFeeBps() / 10000
	return s.storeQuote(ctx, tenantID, merchantID, "crypto", venue.Name(), side, a.Code, assetUnits, brlUnits, fee, 0, price)
}

// inAsset is how much of a the reais buy at price, rounded down.
func inAsset(brlUnits int64, a assets.Asset, price string) (int64, error) {
	p := rat(price)
	if p == nil || p.Sign() <= 0 {
		return 0, fmt.Errorf("bad price %q", price)
	}
	return assets.Convert(brlUnits, assetBRL(), a, p.Inv(p).FloatString(24))
}

func rat(s string) *big.Rat { r, _ := new(big.Rat).SetString(s); return r }

// venueFor is the venue with the best price among those that have what the conversion takes: a
// merchant's coins may be at one venue only, and a purchase needs the platform's reais there.
// When none has it, the best of all: it is said when the quote is executed.
func (s *Service) venueFor(ctx context.Context, tenantID, side string, a assets.Asset, brlUnits, assetUnits int64) (exchange.Exchange, exchange.Book, error) {
	code, need := assets.Base, brlUnits
	price, priced := s.sellPrice(ctx, a)
	switch {
	case side == exchange.Sell:
		code, need = a.Code, assetUnits
		if need == 0 && priced {
			need, _ = inAsset(brlUnits, a, price)
		}
	case need == 0 && priced:
		need, _ = assets.Convert(assetUnits, a, assetBRL(), price)
	}
	able := &exchange.Router{}
	for _, v := range s.exchanges.Venues {
		if have, err := s.ledger.Balance(ctx, tenantID, ledger.Custody(v.Name(), code)); err == nil && have >= need {
			able.Venues = append(able.Venues, v)
		}
	}
	if len(able.Venues) > 0 {
		if v, b, err := able.Best(ctx, side, a.Code, assets.Base); err == nil {
			return v, b, nil
		}
	}
	return s.exchanges.Best(ctx, side, a.Code, assets.Base)
}

// takerFeeBps is what a purchase orders beyond its amount: Binance takes its fee, 10 basis points,
// out of the coins it sells.
const takerFeeBps = 15

// orderSize is what to order at a venue for units of a: with room for the venue's fee and up to its
// next lot for a purchase, down to its lot for a sale. What that leaves over is the platform's. An
// amount smaller than the venue trades is refused.
func orderSize(lot exchange.Lot, side string, a assets.Asset, units int64, price string) (int64, error) {
	n := lot.Down(units)
	if side == exchange.Buy {
		n = lot.Up(units + prorate(units, takerFeeBps, 10000))
	}
	worth, err := assets.Convert(n, a, assetBRL(), price)
	if err != nil {
		return 0, err
	}
	if n <= 0 || n < lot.Min || worth < lot.MinQuote {
		least := []string{a.Format(max(lot.Min, lot.Step, 1)) + " " + a.Code}
		if lot.MinQuote > 0 {
			least = append(least, brlText(lot.MinQuote))
		}
		return 0, invalid("the amount is too small to convert: the exchange trades at least %s", strings.Join(least, " and "))
	}
	return n, nil
}

func (s *Service) storeQuote(ctx context.Context, tenantID, merchantID, kind, venue, side, code string, assetUnits, brlUnits, fee, tax int64, price string) (*Conversion, error) {
	id := ids.New("cv")
	if _, err := s.pool.Exec(ctx, `INSERT INTO conversions (id, tenant_id, merchant_id, kind, venue, side, asset, asset_units, brl_units, fee, tax, price, status, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, 'quoted', $13)`, id, tenantID, merchantID, kind, venue, side, code, assetUnits, brlUnits, fee, tax, price,
		s.cfg.Now().Add(conversionTTL)); err != nil {
		return nil, err
	}
	return s.GetConversion(ctx, tenantID, id)
}

// GetConversion reads a conversion.
func (s *Service) GetConversion(ctx context.Context, tenantID, id string) (*Conversion, error) {
	return scanConversion(s.pool.QueryRow(ctx, `SELECT `+conversionCols+` FROM conversions WHERE tenant_id = $1 AND id = $2`, tenantID, id))
}

// ExecuteConversion carries out a quote, once. What it costs the merchant is taken first; the venue
// trades; then the merchant is credited. When the venue refuses, the merchant has it all back and
// the conversion failed. When its answer never comes the conversion is processing, and
// ResumeConversions finds out.
func (s *Service) ExecuteConversion(ctx context.Context, tenantID, id string) (*Conversion, error) {
	c, err := s.GetConversion(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	switch c.Status {
	case ConversionQuoted:
	case ConversionExpired:
		return nil, fmt.Errorf("%w: the quote expired; ask for a new one", ErrExpired)
	default:
		return c, nil // executed before, or being executed
	}
	if exp, _ := time.Parse(time.RFC3339, c.ExpiresAt); s.cfg.Now().After(exp) {
		return nil, s.expireQuote(ctx, id, "the quote expired")
	}
	m, err := s.GetMerchant(ctx, tenantID, c.MerchantID)
	if err != nil {
		return nil, err
	}
	if err := requireActive(m); err != nil {
		return nil, err
	}
	var has int64
	if c.Side == exchange.Sell {
		if has, err = s.holds(ctx, tenantID, ledger.MerchantHolding(c.MerchantID, c.Asset)); err == nil && has < c.AssetUnits {
			err = fmt.Errorf("%w: the %s balance is less than %s", ErrFunds, c.Asset, c.Amount)
		}
	} else if has, _, err = s.spendable(ctx, tenantID, c.MerchantID); err == nil && has < c.Total {
		err = fmt.Errorf("%w: the wallet holds less than %s", ErrFunds, brlText(c.Total))
	}
	if err != nil {
		return nil, err
	}
	if c.Kind == "crypto" {
		err = s.prepareCrypto(ctx, tenantID, c)
	} else {
		err = s.prepareFX(ctx, tenantID, c)
	}
	if err != nil {
		return nil, err // nothing has moved
	}
	if taken, err := s.takeForConversion(ctx, tenantID, c); err != nil {
		return nil, err
	} else if !taken {
		return s.GetConversion(ctx, tenantID, id)
	}
	actx, cancel := s.asking(ctx, c.askedAt)
	defer cancel()
	t, err := s.trade(actx, c, false)
	return s.concludeConversion(ctx, tenantID, c, t, err)
}

func (s *Service) expireQuote(ctx context.Context, id, why string) error {
	if _, err := s.pool.Exec(ctx, `UPDATE conversions SET status = 'expired', updated_at = now() WHERE id = $1 AND status = 'quoted'`, id); err != nil {
		return err
	}
	return fmt.Errorf("%w: %s; ask for a new one", ErrExpired, why)
}

// prepareCrypto checks everything that can stop a conversion at an exchange before the merchant's
// money moves, and sizes the order.
func (s *Service) prepareCrypto(ctx context.Context, tenantID string, c *Conversion) error {
	venue, err := s.venue(c.Venue)
	if err != nil {
		return err
	}
	// The market may have moved since the quote: refuse beyond the slippage limit rather
	// than trade at a price the merchant did not see.
	b, err := venue.Book(ctx, c.Asset, assets.Base)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	now := b.Ask
	if c.Side == exchange.Sell {
		now = b.Bid
	}
	if moved(c.Side, c.Price, now) > maxSlippageBps {
		return s.expireQuote(ctx, c.ID, "the price moved since the quote")
	}
	lot, err := venue.Lot(ctx, c.Asset, assets.Base)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	a, _ := assets.Get(c.Asset)
	if c.ordered, err = orderSize(lot, c.Side, a, c.AssetUnits, now); err != nil {
		return err
	}
	if err := s.conversionAccounts(ctx, tenantID, c); err != nil {
		return err
	}
	if c.Side == exchange.Buy {
		// What the order may cost: the market can move while it is on its way, and the venue
		// takes its fee.
		cost, err := assets.Convert(c.ordered, a, assetBRL(), now)
		if err != nil {
			return err
		}
		return s.ensureFunded(ctx, tenantID, ledger.Custody(c.Venue, assets.Base), cost+cost*2*maxSlippageBps/10000)
	}
	return s.covered(ctx, tenantID, c.Venue, a, c.ordered)
}

// prepareFX does the same for a conversion at the currency provider, whose quote is kept: without
// an answer, only the same quote can be asked about again.
func (s *Service) prepareFX(ctx context.Context, tenantID string, c *Conversion) error {
	if s.fx == nil || s.fx.Name() != c.Venue {
		return ErrFXDisabled
	}
	if err := s.conversionAccounts(ctx, tenantID, c); err != nil {
		return err
	}
	a, _ := assets.Get(c.Asset)
	var err error
	if c.Side == exchange.Buy {
		err = s.ensureFunded(ctx, tenantID, ledger.Custody(c.Venue, assets.Base), c.BRLUnits)
	} else {
		err = s.covered(ctx, tenantID, c.Venue, a, c.AssetUnits)
	}
	if err != nil {
		return err
	}
	if c.providerQuote, err = s.fx.Quote(ctx, c.atProvider(false)); err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return nil
}

// holds is the balance of an account in an asset, which is opened with the first of it: before that
// it holds nothing. Any other error is one, and never "insufficient funds".
func (s *Service) holds(ctx context.Context, tenantID, account string) (int64, error) {
	n, err := s.ledger.Balance(ctx, tenantID, account)
	if errors.Is(err, ledger.ErrUnknownAccount) {
		return 0, nil
	}
	return n, err
}

// covered checks that a venue's custody has the units about to leave it.
func (s *Service) covered(ctx context.Context, tenantID, venue string, a assets.Asset, units int64) error {
	have, err := s.holds(ctx, tenantID, ledger.Custody(venue, a.Code))
	if err != nil {
		return err
	}
	if have < units {
		return fmt.Errorf("%w: %s does not hold %s %s; treasury must rebalance", ErrUnavailable, venue, a.Format(units), a.Code)
	}
	return nil
}

func (s *Service) venue(name string) (exchange.Exchange, error) {
	if s.exchanges == nil {
		return nil, ErrCryptoDisabled
	}
	v, ok := s.exchanges.Venue(name)
	if !ok {
		return nil, fmt.Errorf("%w: venue %s is not configured", ErrUnavailable, name)
	}
	return v, nil
}

func (s *Service) conversionAccounts(ctx context.Context, tenantID string, c *Conversion) error {
	if err := s.conversionAccts(ctx, tenantID); err != nil {
		return err
	}
	return s.ensure(ctx, tenantID, ordersInTransit(), custodyAcct(c.Venue, c.Asset), custodyAcct(c.Venue, assets.Base), holdingAcct(c.MerchantID, c.Asset),
		clearingAcct(c.Asset), resultAcct(c.Asset), venueFeesAcct(c.Asset))
}

// taken is what a conversion takes from the merchant: a purchase its reais, a sale the asset.
func (c *Conversion) taken() []ledger.Posting {
	if c.Side == exchange.Buy {
		return []ledger.Posting{{Account: ledger.MerchantWallet(c.MerchantID), Direction: ledger.Debit, Amount: c.Total},
			{Account: ledger.AccOrdersInTransit, Direction: ledger.Credit, Amount: c.Total}}
	}
	return []ledger.Posting{{Account: ledger.MerchantHolding(c.MerchantID, c.Asset), Direction: ledger.Debit, Amount: c.AssetUnits},
		{Account: ledger.AssetClearing(c.Asset), Direction: ledger.Credit, Amount: c.AssetUnits}}
}

// takeForConversion takes it, together with the note that the venue is being asked. It reports false
// when a request at the same moment did.
func (s *Service) takeForConversion(ctx context.Context, tenantID string, c *Conversion) (bool, error) {
	c.askedAt, c.Status = s.cfg.Now(), ConversionProcessing
	return s.postAlso(ctx, tenantID, "conv_take:"+c.ID, "conversion", c.ID, c.taken(), func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE conversions SET status = 'processing', ordered_units = NULLIF($2::bigint, 0), provider_quote = NULLIF($3, ''), asked_at = $4, updated_at = now()
			WHERE id = $1 AND status = 'quoted'`, c.ID, c.ordered, c.providerQuote, c.askedAt)
		if err == nil && tag.RowsAffected() == 0 {
			err = fmt.Errorf("%w: the quote ended meanwhile; ask for a new one", ErrExpired)
		}
		return err
	})
}

func (c *Conversion) atProvider(again bool) fx.Conversion {
	x := fx.Conversion{ClientID: c.ID, From: assets.Base, To: c.Asset, FromUnits: c.BRLUnits, QuoteID: c.providerQuote, QuotedAt: c.askedAt, Again: again}
	if c.Side == exchange.Sell {
		x.From, x.To, x.FromUnits = c.Asset, assets.Base, c.AssetUnits
	}
	return x
}

// trade asks the venue for a conversion; again asks what became of it.
func (s *Service) trade(ctx context.Context, c *Conversion, again bool) (traded, error) {
	if c.Kind == "fx" {
		if s.fx == nil || s.fx.Name() != c.Venue {
			return traded{}, fmt.Errorf("the currency provider %s is not configured", c.Venue)
		}
		got, err := s.fx.Convert(ctx, c.atProvider(again))
		if c.Side == exchange.Buy {
			return traded{Ref: got.ID, AssetUnits: got.ToUnits, BRLUnits: c.BRLUnits}, err
		}
		return traded{Ref: got.ID, AssetUnits: c.AssetUnits, BRLUnits: got.ToUnits}, err
	}
	venue, err := s.venue(c.Venue)
	if err != nil {
		return traded{}, err
	}
	ask := venue.Market
	if again {
		ask = venue.FindOrder
	}
	f, err := ask(ctx, exchange.Order{ClientID: c.ID, Side: c.Side, Base: c.Asset, Quote: assets.Base, BaseUnits: c.ordered, PlacedAt: c.askedAt})
	return tradedBy(f), err
}

func tradedBy(f exchange.Fill) traded {
	return traded{Ref: f.OrderID, AssetUnits: f.BaseUnits, BRLUnits: f.QuoteUnits, FeeUnits: f.FeeUnits, FeeAsset: f.FeeAsset}
}

// concludeConversion books what the venue said: what it traded, or that it traded nothing. While it
// may have traded, the conversion stays processing.
func (s *Service) concludeConversion(ctx context.Context, tenantID string, c *Conversion, t traded, err error) (*Conversion, error) {
	if err == nil {
		kept, err := s.keepTrade(ctx, c.ID, t)
		if err == nil {
			err = s.bookConversion(ctx, tenantID, c, kept)
		}
		if err != nil { // the venue traded: ResumeConversions books it
			s.log.Error("a conversion was traded and is not booked yet", "conversion", c.ID, "ref", t.Ref, "err", err)
		}
		return s.GetConversion(ctx, tenantID, c.ID)
	}
	reason := s.failure(err, c.askedAt)
	if reason == "" {
		s.log.Warn("the outcome of a conversion is not known yet", "conversion", c.ID, "venue", c.Venue, "err", err)
		return s.GetConversion(ctx, tenantID, c.ID)
	}
	s.log.Warn("a conversion failed", "conversion", c.ID, "venue", c.Venue, "reason", reason, "err", err)
	if err := s.failConversion(ctx, tenantID, c, reason, err.Error()); err != nil {
		return nil, err
	}
	return s.GetConversion(ctx, tenantID, c.ID)
}

// keepTrade keeps what the venue did before it is booked. The first account of it stands: a later
// one may tell the fee differently, and a journal cannot change.
func (s *Service) keepTrade(ctx context.Context, id string, t traded) (traded, error) {
	b, _ := json.Marshal(t)
	var kept []byte
	if err := s.pool.QueryRow(ctx, `UPDATE conversions SET fill = COALESCE(fill, $2), venue_ref = COALESCE(venue_ref, NULLIF($3, '')), updated_at = now()
		WHERE id = $1 AND status IN ('processing', 'executed') RETURNING fill`, id, b, t.Ref).Scan(&kept); err != nil {
		return t, fmt.Errorf("the conversion was given back, and %s traded it: %w", t.Ref, err)
	}
	return t, json.Unmarshal(kept, &t)
}

// failConversion gives back what a conversion took.
func (s *Service) failConversion(ctx context.Context, tenantID string, c *Conversion, reason, detail string) error {
	_, err := s.postAlso(ctx, tenantID, "conv_back:"+c.ID, "conversion_reversed", c.ID, ledger.Reverse(c.taken()), func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE conversions SET status = 'failed', reason = $2, detail = $3, updated_at = now() WHERE id = $1 AND status = 'processing' AND fill IS NULL`, c.ID, reason, detail)
		if err == nil && tag.RowsAffected() == 0 {
			err = fmt.Errorf("%w: the conversion ended meanwhile", ErrConflict)
		}
		if err != nil {
			return err
		}
		return webhooks.Enqueue(ctx, tx, tenantID, "conversion.failed", map[string]any{"id": c.ID, "merchant_id": c.MerchantID, "reason": reason})
	})
	return err
}

// bookConversion books what the venue traded for a conversion. The merchant gets what was quoted,
// for what was quoted; the platform keeps, or pays, the difference to what the venue gave. When
// the venue traded only part of the order, so does the conversion, and the rest goes back.
func (s *Service) bookConversion(ctx context.Context, tenantID string, c *Conversion, t traded) error {
	feeBRL, feeAsset := t.fees(c.Asset)
	custody, brlCustody := ledger.Custody(c.Venue, c.Asset), ledger.Custody(c.Venue, assets.Base)
	done := *c
	part := func(units int64) {
		done.Partial, done.AssetUnits, done.BRLUnits = true, units, prorate(c.BRLUnits, units, c.AssetUnits)
		done.Fee, done.Tax = prorate(c.Fee, units, c.AssetUnits), prorate(c.Tax, units, c.AssetUnits)
	}
	var inAsset, inBRL, back []ledger.Posting
	if c.Side == exchange.Buy {
		got := t.AssetUnits - feeAsset
		if c.Kind == "crypto" && got < c.AssetUnits {
			part(got)
		}
		done.Total = done.BRLUnits + done.Fee + done.Tax
		inAsset = append([]ledger.Posting{{Account: custody, Direction: ledger.Debit, Amount: got},
			{Account: ledger.MerchantHolding(c.MerchantID, c.Asset), Direction: ledger.Credit, Amount: done.AssetUnits}}, assetResult(c.Asset, got-done.AssetUnits)...)
		cost := t.BRLUnits + feeBRL
		if err := s.ensureFunded(ctx, tenantID, brlCustody, cost); err != nil {
			return err
		}
		inBRL = append([]ledger.Posting{{Account: ledger.AccOrdersInTransit, Direction: ledger.Debit, Amount: done.Total}, {Account: brlCustody, Direction: ledger.Credit, Amount: cost}},
			result(done.BRLUnits-cost)...)
		inBRL = append(inBRL, ledger.SafeguardRelease(done.Total)...)
		if rest := c.Total - done.Total; rest > 0 {
			back = []ledger.Posting{{Account: ledger.AccOrdersInTransit, Direction: ledger.Debit, Amount: rest}, {Account: ledger.MerchantWallet(c.MerchantID), Direction: ledger.Credit, Amount: rest}}
		}
	} else {
		if c.Kind == "crypto" && t.AssetUnits < c.ordered {
			part(t.AssetUnits)
		}
		done.Total = done.BRLUnits - done.Fee - done.Tax
		// A fee taken in the asset sold comes out of custody too: L6 shows what treasury must
		// make up for.
		inAsset = append([]ledger.Posting{{Account: ledger.AssetClearing(c.Asset), Direction: ledger.Debit, Amount: done.AssetUnits},
			{Account: custody, Direction: ledger.Credit, Amount: t.AssetUnits + feeAsset}}, assetResult(c.Asset, done.AssetUnits-t.AssetUnits)...)
		if feeAsset > 0 {
			inAsset = append(inAsset, ledger.Posting{Account: ledger.VenueFees(c.Asset), Direction: ledger.Debit, Amount: feeAsset})
		}
		raised := t.BRLUnits - feeBRL
		inBRL = append([]ledger.Posting{adds(brlCustody, raised), {Account: ledger.MerchantWallet(c.MerchantID), Direction: ledger.Credit, Amount: done.Total}},
			result(raised-done.BRLUnits)...)
		inBRL = append(inBRL, ledger.SafeguardTopup(done.Total)...)
		if rest := c.AssetUnits - done.AssetUnits; rest > 0 {
			back = []ledger.Posting{{Account: ledger.AssetClearing(c.Asset), Direction: ledger.Debit, Amount: rest},
				{Account: ledger.MerchantHolding(c.MerchantID, c.Asset), Direction: ledger.Credit, Amount: rest}}
		}
	}
	if done.Fee > 0 {
		inBRL = append(inBRL, ledger.Posting{Account: ledger.AccRevenueConversionFees, Direction: ledger.Credit, Amount: done.Fee})
	}
	if done.Tax > 0 {
		inBRL = append(inBRL, ledger.Posting{Account: ledger.AccIOFPayable, Direction: ledger.Credit, Amount: done.Tax})
	}
	if inAsset, inBRL = nonZero(inAsset), nonZero(inBRL); len(inAsset) > 0 {
		if err := s.post(ctx, tenantID, "conv_asset:"+c.ID, "conversion", c.ID, inAsset); err != nil {
			return err
		}
	}
	if back != nil {
		if err := s.post(ctx, tenantID, "conv_rest:"+c.ID, "conversion_reversed", c.ID, back); err != nil {
			return err
		}
	}
	// The last journal ends the conversion: until it is posted, all of this is done again, and
	// what was posted already stays as it is.
	a, _ := assets.Get(c.Asset)
	return s.postThen(ctx, tenantID, "conv_brl:"+c.ID, "conversion", c.ID, inBRL, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE conversions SET status = 'executed', asset_units = $2, brl_units = $3, fee = $4, tax = $5, partial = $6, executed_at = asked_at, updated_at = now()
			WHERE id = $1 AND status = 'processing'`, c.ID, done.AssetUnits, done.BRLUnits, done.Fee, done.Tax, done.Partial)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return webhooks.Enqueue(ctx, tx, tenantID, "conversion.executed", map[string]any{"id": c.ID, "merchant_id": c.MerchantID, "side": c.Side, "asset": c.Asset,
			"amount": a.Format(done.AssetUnits), "total": done.Total, "partial": done.Partial})
	})
}

// ResumeConversions finds out what became of conversions without an outcome, and books it.
func (s *Service) ResumeConversions(ctx context.Context) (int, error) {
	return s.resume(ctx, `UPDATE conversions SET updated_at = now() WHERE id IN (SELECT id FROM conversions WHERE status = 'processing' AND updated_at < now() - interval '1 minute'
		ORDER BY updated_at LIMIT 200 FOR UPDATE SKIP LOCKED) RETURNING tenant_id::text, id`, func(ctx context.Context, x openRow) (bool, error) {
		c, err := s.GetConversion(ctx, x.tenant, x.id)
		if err != nil || c.Status != ConversionProcessing {
			return false, err
		}
		if c.fill != nil {
			err = s.bookConversion(ctx, x.tenant, c, *c.fill)
			return err == nil, err
		}
		t, err := s.trade(ctx, c, true)
		c, err = s.concludeConversion(ctx, x.tenant, c, t, err)
		return err == nil && c.Status != ConversionProcessing, err
	})
}

// ensureFunded tops up the platform's reais at a venue in the sandbox, as treasury would
// before trading; in production the shortfall is an error for treasury to fix.
func (s *Service) ensureFunded(ctx context.Context, tenantID, account string, need int64) error {
	have, err := s.ledger.Balance(ctx, tenantID, account)
	if err != nil {
		return err
	}
	if have >= need {
		return nil
	}
	if s.cfg.Env == "production" {
		return fmt.Errorf("%w: treasury must fund %s (has %d, needs %d)", ErrUnavailable, account, have, need)
	}
	if err := s.post(ctx, tenantID, ids.New("fund"), "treasury_funding", account, []ledger.Posting{
		{Account: account, Direction: ledger.Debit, Amount: need - have}, {Account: ledger.AccSettlementBank, Direction: ledger.Credit, Amount: need - have}}); err != nil {
		return err
	}
	s.fundVenue(account, need-have)
	return nil
}

// moved is how many basis points the market moved against the merchant since price.
func moved(side, quoted, now string) int64 {
	q, n := rat(quoted), rat(now)
	if q == nil || n == nil || q.Sign() == 0 {
		return 1 << 30
	}
	d := new(big.Rat).Sub(n, q) // a buy suffers a rise, a sell a fall
	if side == exchange.Sell {
		d.Neg(d)
	}
	d.Quo(d, q)
	d.Mul(d, big.NewRat(10000, 1))
	f, _ := d.Float64()
	return int64(f)
}
