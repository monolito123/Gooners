package payments

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/monolito123/Gooners/payments/platform/internal/assets"
	"github.com/monolito123/Gooners/payments/platform/internal/db"
	"github.com/monolito123/Gooners/payments/platform/internal/exchange"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/travelrule"
)

// Crypto defaults (Config overrides them).
const (
	defaultCryptoFeeBps    = 150 // the merchant's fee on a crypto payment or conversion
	defaultCryptoSpreadBps = 50  // margin over the venue's price in a quote
	cryptoChargeTTL        = 15 * time.Minute
	conversionTTL          = 30 * time.Second
	maxSlippageBps         = 100 // a conversion refuses to execute if the market moved more against it
)

// cryptoNetworkFees are what a withdrawal costs on each network, in the asset's units: the
// venue keeps them, the merchant pays them. Set from the venues' current fees in production.
var cryptoNetworkFees = map[string]int64{
	"BTC/bitcoin": 10_000, "ETH/ethereum": 500_000, "USDT/ethereum": 5_000_000, "USDT/tron": 1_000_000,
	"USDT/polygon": 500_000, "USDT/solana": 500_000, "USDC/ethereum": 5_000_000, "USDC/polygon": 500_000, "USDC/solana": 500_000,
}

var addressFormats = map[string]*regexp.Regexp{
	"bitcoin":  regexp.MustCompile(`^(bc1[02-9ac-hj-np-z]{11,87}|[13][1-9A-HJ-NP-Za-km-z]{25,34})$`),
	"ethereum": regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`),
	"polygon":  regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`),
	"tron":     regexp.MustCompile(`^T[1-9A-HJ-NP-Za-km-z]{33}$`),
	"solana":   regexp.MustCompile(`^[1-9A-HJ-NP-Za-km-z]{32,44}$`),
}

// ErrCryptoDisabled is a crypto call without a configured exchange.
var ErrCryptoDisabled = fmt.Errorf("%w: no crypto exchange is configured", ErrDisabled)

func (s *Service) cryptoFeeBps() int64 {
	if s.cfg.CryptoFeeBps > 0 {
		return int64(s.cfg.CryptoFeeBps)
	}
	return defaultCryptoFeeBps
}

func (s *Service) cryptoSpreadBps() int {
	if s.cfg.CryptoSpreadBps > 0 {
		return s.cfg.CryptoSpreadBps
	}
	return defaultCryptoSpreadBps
}

func cryptoAsset(code string) (assets.Asset, error) {
	a, err := assets.Get(code)
	if err != nil || a.Kind != "crypto" {
		return assets.Asset{}, invalid("asset must be one of BTC, ETH, USDT, USDC")
	}
	return a, nil
}

// ensure opens the ledger accounts a flow needs, once per process and tenant.
func (s *Service) ensure(ctx context.Context, tenantID string, accts ...ledger.Account) error {
	for _, a := range accts {
		key := tenantID + "/" + a.ID
		if _, ok := s.opened.Load(key); ok {
			continue
		}
		a.TenantID = tenantID
		if err := s.ledger.EnsureAccount(ctx, a); err != nil {
			return err
		}
		s.opened.Store(key, true)
	}
	return nil
}

func custodyAcct(venue, code string) ledger.Account {
	return ledger.Account{ID: ledger.Custody(venue, code), Code: "asset.custody", Currency: code, NormalSide: ledger.Debit}
}

func holdingAcct(m, code string) ledger.Account {
	return ledger.Account{ID: ledger.MerchantHolding(m, code), Code: "liability.merchant_holding", Currency: code, NormalSide: ledger.Credit}
}

func venueFeesAcct(code string) ledger.Account {
	return ledger.Account{ID: ledger.VenueFees(code), Code: "expense.venue_fees", Currency: code, NormalSide: ledger.Debit}
}

func clearingAcct(code string) ledger.Account {
	return ledger.Account{ID: ledger.AssetClearing(code), Code: "liability.asset_clearing", Currency: code, NormalSide: ledger.Credit}
}

func (s *Service) conversionAccts(ctx context.Context, tenantID string) error {
	return s.ensure(ctx, tenantID,
		ledger.Account{ID: ledger.AccRevenueConversionFees, Code: "revenue.conversion_fees", Currency: assets.Base, NormalSide: ledger.Credit},
		ledger.Account{ID: ledger.AccConversionResult, Code: "revenue.conversion_result", Currency: assets.Base, NormalSide: ledger.Credit, AllowNegative: true},
		ledger.Account{ID: ledger.AccIOFPayable, Code: "liability.iof_payable", Currency: assets.Base, NormalSide: ledger.Credit})
}

// result books the difference between what a conversion promised and what it raised.
func result(n int64) []ledger.Posting {
	switch {
	case n > 0:
		return []ledger.Posting{{Account: ledger.AccConversionResult, Direction: ledger.Credit, Amount: n}}
	case n < 0:
		return []ledger.Posting{{Account: ledger.AccConversionResult, Direction: ledger.Debit, Amount: -n}}
	}
	return nil
}

// ---------------------------------------------------------------- crypto payments

// CryptoCharge is what the customer must send.
type CryptoCharge struct {
	Asset, Network, Address, Memo, Amount, Price string
	Units                                        int64
	ExpiresAt                                    time.Time
	URI                                          string
}

// ConfirmCrypto quotes a crypto payment: the asset amount for the intent's reais at the best
// venue's bid less the spread, made unique among recent charges on the same address, and the
// address to send it to. The quote holds for 15 minutes. Payer, when the checkout asked, is
// who the customer declared they are: the originator of the deposit for the travel rule.
func (s *Service) ConfirmCrypto(ctx context.Context, tenantID, id, code, network string, payer *travelrule.Party) (*Intent, error) {
	if s.exchanges == nil {
		return nil, ErrCryptoDisabled
	}
	var payerJSON []byte
	if payer != nil {
		p, err := payer.Person("")
		if err == nil {
			err = travelrule.ValidateOriginator(p, s.cfg.Now())
		}
		if err != nil {
			return nil, invalid("payer: %v", err)
		}
		payerJSON, _ = json.Marshal(payer)
	}
	var payerSealed string
	if len(payerJSON) > 0 {
		sealed, err := s.sealPII(ctx, tenantID, payerJSON, id) // bound to the payment intent
		if err != nil {
			return nil, err
		}
		if sealed != "" {
			payerSealed, payerJSON = sealed, nil
		}
	}
	a, err := cryptoAsset(code)
	if err != nil {
		return nil, err
	}
	if !a.OnNetwork(network) {
		return nil, invalid("%s moves on %s, not %q", a.Code, strings.Join(a.Networks, ", "), network)
	}
	pi, err := s.GetIntent(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if pi.Channel != "crypto" {
		return nil, invalid("payment intent channel is %s", pi.Channel)
	}
	if pi.Status == StatusRequiresAction {
		return pi, nil // already quoted: the same address and amount
	}
	if err := s.claim(ctx, tenantID, id, StatusProcessing, StatusRequiresPaymentMethod); err != nil {
		return nil, err
	}
	release := func() { _ = s.claim(ctx, tenantID, id, StatusRequiresPaymentMethod, StatusProcessing) }
	venue, book, err := s.exchanges.Best(ctx, exchange.Sell, a.Code, assets.Base)
	if err != nil {
		release()
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	address, memo, err := venue.DepositAddress(ctx, a.Code, network)
	if err != nil {
		release()
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	// The customer pays at the bid less the spread: the sale must raise the reais even if
	// the market moves a little before the coins arrive.
	price, _ := assets.ApplyBps(book.Bid, -s.cryptoSpreadBps())
	brl, _ := assets.Get(assets.Base)
	units, err := ceilConvert(pi.Amount, brl, a, price)
	if err != nil {
		release()
		return nil, err
	}
	expires := s.cfg.Now().Add(cryptoChargeTTL)
	for attempt := 0; ; attempt++ {
		// The tail tells this payment's deposit apart from others to the same address: from open
		// charges, and from those of the last day, whose coins may still arrive. Every partner's
		// charges share the venue's addresses.
		u := units + uniqueTail(a)
		var tag pgconn.CommandTag
		tag, err = s.pool.Exec(db.Everywhere(ctx), `INSERT INTO crypto_charges (payment_intent_id, tenant_id, merchant_id, exchange, asset, network, address, memo, units, price, status, expires_at, payer, payer_sealed)
			SELECT $1, $2::uuid, $3, $4::text, $5::text, $6::text, $7::text, $8::text, $9::bigint, $10, 'pending', $11::timestamptz, $12::jsonb, NULLIF($13, '')
			WHERE NOT EXISTS (SELECT 1 FROM crypto_charges WHERE exchange = $4 AND asset = $5 AND network = $6 AND address = $7 AND memo = $8 AND units = $9 AND expires_at > $11::timestamptz - interval '1 day')`,
			id, tenantID, pi.MerchantID, venue.Name(), a.Code, network, address, memo, u, price, expires, payerJSON, payerSealed)
		if err == nil && tag.RowsAffected() == 1 {
			break
		}
		if attempt < 19 && (err == nil || strings.Contains(err.Error(), "crypto_charges_match")) {
			continue
		}
		release()
		if err == nil {
			err = fmt.Errorf("%w: too many payments of this amount are open; try again in a moment", ErrUnavailable)
		}
		return nil, err
	}
	if err := s.claim(ctx, tenantID, id, StatusRequiresAction, StatusProcessing); err != nil {
		return nil, err
	}
	s.notify(ctx, tenantID, "payment_intent.requires_action", map[string]any{"id": id, "next_action": "crypto_transfer"})
	return s.GetIntent(ctx, tenantID, id)
}

// ceilConvert is the asset amount worth at least brlUnits at price (reais per whole asset).
func ceilConvert(brlUnits int64, brl, a assets.Asset, price string) (int64, error) {
	p, ok := new(big.Rat).SetString(price)
	if !ok || p.Sign() <= 0 {
		return 0, fmt.Errorf("bad price %q", price)
	}
	v := new(big.Rat).SetFrac(big.NewInt(brlUnits), brl.Scale())
	v.Quo(v, p)
	v.Mul(v, new(big.Rat).SetInt(a.Scale()))
	q, r := new(big.Int).QuoRem(v.Num(), v.Denom(), new(big.Int))
	if r.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return 0, errors.New("amount out of range")
	}
	return q.Int64(), nil
}

// uniqueTail is a few of the asset's smallest units: worth a fraction of a centavo.
func uniqueTail(a assets.Asset) int64 {
	b := make([]byte, 2)
	_, _ = rand.Read(b)
	n := int64(b[0])<<8 | int64(b[1])
	if a.Decimals >= 8 {
		return 1 + n%999
	}
	return 1 + n%99
}

func (s *Service) cryptoAction(ctx context.Context, in *Intent) {
	var c CryptoCharge
	var status string
	var txid *string
	err := s.pool.QueryRow(ctx, `SELECT asset, network, address, memo, units, price, expires_at, status, txid FROM crypto_charges WHERE payment_intent_id = $1`, in.ID).
		Scan(&c.Asset, &c.Network, &c.Address, &c.Memo, &c.Units, &c.Price, &c.ExpiresAt, &status, &txid)
	if err != nil {
		return
	}
	a, _ := assets.Get(c.Asset)
	c.Amount = a.Format(c.Units)
	att := map[string]any{"type": "crypto", "asset": c.Asset, "network": c.Network, "status": status}
	if txid != nil {
		att["txid"] = *txid
	}
	in.LatestAttempt = att
	if in.Status == StatusRequiresAction && status == "pending" {
		act := map[string]any{"type": "crypto_transfer", "asset": c.Asset, "network": c.Network, "address": c.Address, "amount": c.Amount,
			"amount_units": c.Units, "price": c.Price, "expires_at": c.ExpiresAt.UTC().Format(time.RFC3339), "uri": paymentURI(c, a)}
		if c.Memo != "" {
			act["memo"] = c.Memo
		}
		in.NextAction = act
	}
}

// paymentURI is what a wallet reads from the QR code (BIP-21 for bitcoin, EIP-681-style for
// the others; wallets that do not parse it still read the address).
func paymentURI(c CryptoCharge, a assets.Asset) string {
	switch c.Network {
	case "bitcoin":
		return "bitcoin:" + c.Address + "?amount=" + strings.TrimRight(strings.TrimRight(c.Amount, "0"), ".")
	case "ethereum", "polygon":
		if c.Asset == "ETH" {
			return "ethereum:" + c.Address + "?value=" + new(big.Int).Mul(big.NewInt(c.Units), big.NewInt(1_000_000_000)).String() // gwei to wei
		}
	}
	return c.Address
}

func (s *Service) sandboxExchange() (*exchange.Memory, bool) {
	if s.exchanges == nil || s.cfg.Env == "production" {
		return nil, false
	}
	for _, v := range s.exchanges.Venues {
		if m, ok := v.(*exchange.Memory); ok {
			return m, true
		}
	}
	return nil, false
}

// ---------------------------------------------------------------- markets and holdings

// Market is an asset's price in reais at the best venues.
type Market struct {
	Asset    string   `json:"asset"`
	Name     string   `json:"name"`
	Networks []string `json:"networks"`
	Bid      string   `json:"bid,omitempty"` // the best price to sell at
	BidVenue string   `json:"bid_venue,omitempty"`
	Ask      string   `json:"ask,omitempty"` // the best price to buy at
	AskVenue string   `json:"ask_venue,omitempty"`
}

// CryptoMarkets lists every crypto-asset's best prices in reais.
func (s *Service) CryptoMarkets(ctx context.Context) ([]Market, error) {
	if s.exchanges == nil {
		return nil, ErrCryptoDisabled
	}
	out := []Market{}
	for _, a := range assets.All() {
		if a.Kind != "crypto" {
			continue
		}
		m := Market{Asset: a.Code, Name: a.Name, Networks: a.Networks}
		if v, b, err := s.exchanges.Best(ctx, exchange.Sell, a.Code, assets.Base); err == nil {
			m.Bid, m.BidVenue = b.Bid, v.Name()
		}
		if v, b, err := s.exchanges.Best(ctx, exchange.Buy, a.Code, assets.Base); err == nil {
			m.Ask, m.AskVenue = b.Ask, v.Name()
		}
		out = append(out, m)
	}
	return out, nil
}

// Holding is a merchant's balance in an asset other than reais.
type Holding struct {
	Asset    string `json:"asset"`
	Kind     string `json:"kind"`
	Units    int64  `json:"units"`
	Amount   string `json:"amount"`
	ValueBRL *int64 `json:"value_brl"` // at the best price to sell now; null when no venue quotes it
}

// Holdings lists a merchant's balances in crypto-assets and foreign currencies.
func (s *Service) Holdings(ctx context.Context, tenantID, merchantID string) ([]Holding, error) {
	rows, err := s.pool.Query(ctx, `SELECT a.account_id, a.currency, COALESCE(SUM(b.balance), 0) FROM ledger_accounts a LEFT JOIN balances b USING (tenant_id, account_id)
		WHERE a.tenant_id = $1 AND a.account_id LIKE $2 GROUP BY 1, 2 ORDER BY 2`, tenantID, ledger.MerchantHolding(merchantID, "")+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Holding{}
	brl, _ := assets.Get(assets.Base)
	for rows.Next() {
		var acct, code string
		var units int64
		if err := rows.Scan(&acct, &code, &units); err != nil {
			return nil, err
		}
		a, err := assets.Get(strings.TrimSpace(code))
		if err != nil {
			continue
		}
		h := Holding{Asset: a.Code, Kind: a.Kind, Units: units, Amount: a.Format(units)}
		if price, ok := s.sellPrice(ctx, a); ok && units > 0 {
			if v, err := assets.Convert(units, a, brl, price); err == nil {
				h.ValueBRL = &v
			}
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// sellPrice is the reais one whole unit of a would fetch now.
func (s *Service) sellPrice(ctx context.Context, a assets.Asset) (string, bool) {
	if a.Kind == "crypto" && s.exchanges != nil {
		if _, b, err := s.exchanges.Best(ctx, exchange.Sell, a.Code, assets.Base); err == nil {
			return b.Bid, true
		}
	}
	if a.Kind == "fiat" && s.fx != nil {
		if q, err := s.fx.Rate(ctx, a.Code, assets.Base); err == nil {
			return q, true
		}
	}
	return "", false
}
