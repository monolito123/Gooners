package exchange

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Binance speaks the Binance spot and wallet APIs (https://developers.binance.com): requests
// signed with HMAC-SHA256 over the query string, the key in X-MBX-APIKEY. It lists BRL pairs
// (BTCBRL, ETHBRL, USDTBRL), the ones that settle crypto payments in reais.
type Binance struct {
	BaseURL   string // default https://api.binance.com
	APIKey    string
	SecretKey string
	Client    *http.Client
	Now       func() time.Time

	lots lotCache
}

var binanceNetworks = map[string]string{"bitcoin": "BTC", "ethereum": "ETH", "tron": "TRX", "polygon": "MATIC", "solana": "SOL"}

// Name implements Exchange.
func (b *Binance) Name() string { return "binance" }

func (b *Binance) base() string {
	if b.BaseURL != "" {
		return strings.TrimRight(b.BaseURL, "/")
	}
	return "https://api.binance.com"
}

// binanceError is the API's error body.
type binanceError struct {
	Status int    `json:"-"`
	Code   int    `json:"code"`
	Msg    string `json:"msg"`
}

// Binance's error codes the adapter tells apart.
const (
	binanceUnknown       = -1000 // "An unknown error occurred while processing the request."
	binanceDisconnected  = -1001
	binanceUnexpected    = -1006 // "Execution status unknown."
	binanceTimeout       = -1007 // "Send status unknown; execution status unknown."
	binanceInvalidSymbol = -1121
	binanceNoSuchOrder   = -2013
	binanceArchived      = -2026 // canceled or expired with nothing executed, over 90 days ago
)

func (b *Binance) do(ctx context.Context, method, path string, q url.Values, signed bool, out any) error {
	if q == nil {
		q = url.Values{}
	}
	if signed {
		now := time.Now
		if b.Now != nil {
			now = b.Now
		}
		q.Set("timestamp", strconv.FormatInt(now().UnixMilli(), 10))
		q.Set("recvWindow", "5000")
	}
	query := q.Encode()
	if signed {
		m := hmac.New(sha256.New, []byte(b.SecretKey))
		m.Write([]byte(query))
		query += "&signature=" + hex.EncodeToString(m.Sum(nil))
	}
	req, err := http.NewRequestWithContext(ctx, method, b.base()+path+"?"+query, nil)
	if err != nil {
		return err
	}
	if b.APIKey != "" {
		req.Header.Set("X-MBX-APIKEY", b.APIKey)
	}
	return doJSON(httpClient(b.Client), req, out, func(status int, body []byte) error {
		e := binanceError{Status: status}
		if json.Unmarshal(body, &e) == nil && e.Msg != "" {
			return &e
		}
		return nil
	})
}

func (e *binanceError) Error() string { return fmt.Sprintf("binance: %d %s", e.Code, e.Msg) }

// answer is verdict for Binance's own errors: a 4xx is a refusal, but for the codes that say the
// execution status is unknown.
func (b *Binance) answer(err error) error {
	var e *binanceError
	if errors.As(err, &e) {
		switch e.Code {
		case binanceUnknown, binanceDisconnected, binanceUnexpected, binanceTimeout:
			return err
		}
		if e.Status/100 == 4 {
			return refused("%w", err)
		}
	}
	return verdict(err)
}

// Book implements Exchange.
func (b *Binance) Book(ctx context.Context, base, quote string) (Book, error) {
	var r struct {
		BidPrice string `json:"bidPrice"`
		AskPrice string `json:"askPrice"`
	}
	if err := b.do(ctx, http.MethodGet, "/api/v3/ticker/bookTicker", url.Values{"symbol": {base + quote}}, false, &r); err != nil {
		return Book{}, err
	}
	return Book{Exchange: b.Name(), Base: base, Quote: quote, Bid: r.BidPrice, Ask: r.AskPrice, At: time.Now()}, nil
}

// Lot implements Exchange (GET /api/v3/exchangeInfo): the pair's LOT_SIZE and MARKET_LOT_SIZE,
// and the least a market order may be worth (NOTIONAL or MIN_NOTIONAL).
func (b *Binance) Lot(ctx context.Context, base, quote string) (Lot, error) {
	return b.lots.get(base+quote, func() (Lot, error) {
		var r struct {
			Symbols []struct {
				Filters []struct {
					Type             string `json:"filterType"`
					MinQty           string `json:"minQty"`
					StepSize         string `json:"stepSize"`
					MinNotional      string `json:"minNotional"`
					ApplyMinToMarket bool   `json:"applyMinToMarket"` // NOTIONAL
					ApplyToMarket    bool   `json:"applyToMarket"`    // MIN_NOTIONAL
				} `json:"filters"`
			} `json:"symbols"`
		}
		if err := b.do(ctx, http.MethodGet, "/api/v3/exchangeInfo", url.Values{"symbol": {base + quote}}, false, &r); err != nil {
			var e *binanceError
			if errors.As(err, &e) && e.Code == binanceInvalidSymbol {
				return Lot{}, fmt.Errorf("%w: %s/%s", ErrUnsupported, base, quote)
			}
			return Lot{}, err
		}
		if len(r.Symbols) != 1 {
			return Lot{}, fmt.Errorf("%w: %s/%s", ErrUnsupported, base, quote)
		}
		var l Lot
		for _, f := range r.Symbols[0].Filters {
			switch f.Type {
			case "LOT_SIZE", "MARKET_LOT_SIZE":
				step, err := size(f.StepSize, base)
				if err != nil {
					return Lot{}, err
				}
				least, err := size(f.MinQty, base)
				if err != nil {
					return Lot{}, err
				}
				l.Step, l.Min = max(l.Step, step), max(l.Min, least) // both are powers of ten
			case "NOTIONAL", "MIN_NOTIONAL":
				if f.ApplyMinToMarket || f.ApplyToMarket {
					least, err := size(f.MinNotional, quote)
					if err != nil {
						return Lot{}, err
					}
					l.MinQuote = max(l.MinQuote, least)
				}
			}
		}
		return l, nil
	})
}

type binanceCommission struct {
	Commission      string `json:"commission"`
	CommissionAsset string `json:"commissionAsset"`
}

type binanceOrder struct {
	OrderID             int64               `json:"orderId"`
	Status              string              `json:"status"`
	ExecutedQty         string              `json:"executedQty"`
	CummulativeQuoteQty string              `json:"cummulativeQuoteQty"`
	Fills               []binanceCommission `json:"fills"`
}

// fill reads an order that ended: FILLED, or EXPIRED with the part the book could fill.
func (b *Binance) fill(o Order, r binanceOrder) (Fill, error) {
	f := Fill{Exchange: b.Name(), OrderID: strconv.FormatInt(r.OrderID, 10), ClientID: o.ClientID, FeeAsset: o.Quote}
	var err error
	if f.BaseUnits, err = decimal(r.ExecutedQty, o.Base); err != nil {
		return Fill{}, err
	}
	if f.QuoteUnits, err = decimal(r.CummulativeQuoteQty, o.Quote); err != nil {
		return Fill{}, err
	}
	switch r.Status {
	case "FILLED", "EXPIRED", "EXPIRED_IN_MATCH", "CANCELED", "REJECTED":
	default: // NEW, PARTIALLY_FILLED
		return Fill{}, fmt.Errorf("binance: order %s is still %s", o.ClientID, r.Status)
	}
	if f.BaseUnits == 0 {
		return Fill{}, refused("binance: order %s is %s with nothing executed", o.ClientID, r.Status)
	}
	for i, c := range r.Fills {
		if i == 0 {
			f.FeeAsset = c.CommissionAsset
		}
		if c.CommissionAsset != f.FeeAsset { // BNB ran out halfway: the smaller part is left to the reconciliation
			continue
		}
		n, err := decimal(c.Commission, c.CommissionAsset)
		if err != nil {
			return Fill{}, err
		}
		f.FeeUnits += n
	}
	return f, nil
}

// Market implements Exchange.
func (b *Binance) Market(ctx context.Context, o Order) (Fill, error) {
	if err := o.validate(); err != nil {
		return Fill{}, err
	}
	q := url.Values{"symbol": {o.Base + o.Quote}, "side": {strings.ToUpper(o.Side)}, "type": {"MARKET"},
		"newClientOrderId": {o.ClientID}, "newOrderRespType": {"FULL"}}
	if o.BaseUnits > 0 {
		q.Set("quantity", trimmed(o.BaseUnits, o.Base))
	} else {
		q.Set("quoteOrderQty", trimmed(o.QuoteUnits, o.Quote))
	}
	var r binanceOrder
	if err := b.do(ctx, http.MethodPost, "/api/v3/order", q, true, &r); err != nil {
		return Fill{}, b.answer(err)
	}
	return b.fill(o, r)
}

// FindOrder implements Exchange. The order itself does not say what it cost in fees; its trades
// do (GET /api/v3/myTrades).
func (b *Binance) FindOrder(ctx context.Context, o Order) (Fill, error) {
	symbol := o.Base + o.Quote
	var r binanceOrder
	err := b.do(ctx, http.MethodGet, "/api/v3/order", url.Values{"symbol": {symbol}, "origClientOrderId": {o.ClientID}}, true, &r)
	var e *binanceError
	if errors.As(err, &e) {
		switch e.Code {
		case binanceNoSuchOrder:
			return Fill{}, ErrNotFound
		case binanceArchived:
			return Fill{}, refused("%w", err)
		}
	}
	if err != nil {
		return Fill{}, err
	}
	f, err := b.fill(o, r)
	if err != nil {
		return Fill{}, err
	}
	if err := b.do(ctx, http.MethodGet, "/api/v3/myTrades", url.Values{"symbol": {symbol}, "orderId": {f.OrderID}}, true, &r.Fills); err != nil {
		return Fill{}, err
	}
	if len(r.Fills) == 0 {
		return Fill{}, fmt.Errorf("binance: the trades of order %s are not listed yet", o.ClientID)
	}
	return b.fill(o, r)
}

// DepositAddress implements Exchange.
func (b *Binance) DepositAddress(ctx context.Context, code, network string) (string, string, error) {
	nw, ok := binanceNetworks[network]
	if !ok {
		return "", "", fmt.Errorf("%w: network %s", ErrUnsupported, network)
	}
	var r struct {
		Address string `json:"address"`
		Tag     string `json:"tag"`
	}
	if err := b.do(ctx, http.MethodGet, "/sapi/v1/capital/deposit/address", url.Values{"coin": {code}, "network": {nw}}, true, &r); err != nil {
		return "", "", err
	}
	return r.Address, r.Tag, nil
}

// binancePage is the most Binance lists at once.
const binancePage = 1000

// Deposits implements Exchange: status 1 (success) and 6 (credited, withdrawal locked) are
// confirmed; 0 is pending.
func (b *Binance) Deposits(ctx context.Context, code string, since time.Time) ([]Deposit, error) {
	type record struct {
		ID         string `json:"id"`
		Amount     string `json:"amount"`
		Coin       string `json:"coin"`
		Network    string `json:"network"`
		Status     int    `json:"status"`
		Address    string `json:"address"`
		AddressTag string `json:"addressTag"`
		TxID       string `json:"txId"`
		InsertTime int64  `json:"insertTime"`
	}
	var out []Deposit
	for offset := 0; ; offset += binancePage {
		q := url.Values{"coin": {code}, "startTime": {strconv.FormatInt(since.UnixMilli(), 10)}, "limit": {strconv.Itoa(binancePage)}}
		if offset > 0 {
			q.Set("offset", strconv.Itoa(offset))
		}
		var rs []record
		if err := b.do(ctx, http.MethodGet, "/sapi/v1/capital/deposit/hisrec", q, true, &rs); err != nil {
			return nil, err
		}
		for _, r := range rs {
			units, err := decimal(r.Amount, r.Coin)
			if err != nil {
				return nil, err
			}
			out = append(out, Deposit{ID: r.ID, Asset: r.Coin, Network: networkFrom(binanceNetworks, r.Network), Address: r.Address, Memo: r.AddressTag,
				TxID: r.TxID, Units: units, Confirmed: r.Status == 1 || r.Status == 6, At: time.UnixMilli(r.InsertTime)})
		}
		if len(rs) < binancePage {
			return out, nil
		}
	}
}

// toll is what a withdrawal costs on a network, and which amounts it takes, in units.
type toll struct {
	fee, least, step int64
	enabled          bool
}

// toll reads GET /sapi/v1/capital/config/getall, which lists every coin at once. Fees change
// without notice, so it is read for each withdrawal.
func (b *Binance) toll(ctx context.Context, code, network string) (toll, error) {
	var coins []struct {
		Coin     string `json:"coin"`
		Networks []struct {
			Network  string `json:"network"`
			Fee      string `json:"withdrawFee"`
			Least    string `json:"withdrawMin"`
			Multiple string `json:"withdrawIntegerMultiple"`
			Enabled  bool   `json:"withdrawEnable"`
		} `json:"networkList"`
	}
	if err := b.do(ctx, http.MethodGet, "/sapi/v1/capital/config/getall", nil, true, &coins); err != nil {
		return toll{}, err
	}
	for _, c := range coins {
		for _, n := range c.Networks {
			if c.Coin != code || n.Network != network {
				continue
			}
			t := toll{enabled: n.Enabled}
			var err error
			if t.fee, err = size(n.Fee, code); err != nil {
				return toll{}, err
			}
			if t.least, err = size(n.Least, code); err != nil {
				return toll{}, err
			}
			if t.step, err = size(n.Multiple, code); err != nil {
				return toll{}, err
			}
			return t, nil
		}
	}
	return toll{}, fmt.Errorf("%w: %s on %s", ErrUnsupported, code, network)
}

// Withdraw implements Exchange. Binance does not say that it refuses a withdrawOrderId it has
// seen, so a withdrawal is asked for once and then looked up by it. The network fee comes out of
// the amount: for transfers inside Binance, which cost nothing, transactionFeeFlag chooses
// whether it is returned to the destination or to the departure account.
func (b *Binance) Withdraw(ctx context.Context, w Withdrawal) (Transfer, error) {
	nw, ok := binanceNetworks[w.Network]
	if !ok {
		return Transfer{}, refused("%w: network %s", ErrUnsupported, w.Network)
	}
	t, err := b.toll(ctx, w.Asset, nw)
	gross := w.Units + t.fee
	switch {
	case err != nil:
		return Transfer{}, refused("binance: what a withdrawal costs is not known: %w", err) // nothing was asked for
	case !t.enabled:
		return Transfer{}, refused("binance: withdrawals of %s on %s are suspended", w.Asset, w.Network)
	case w.dear(t.fee) != nil:
		return Transfer{}, w.dear(t.fee)
	case gross < t.least:
		return Transfer{}, refused("binance: a withdrawal of %s on %s is of %s at least, the fee included", w.Asset, w.Network, trimmed(t.least, w.Asset))
	case t.step > 1 && gross%t.step != 0:
		return Transfer{}, refused("binance: a withdrawal of %s on %s is a multiple of %s", w.Asset, w.Network, trimmed(t.step, w.Asset))
	}
	q := url.Values{"coin": {w.Asset}, "network": {nw}, "address": {w.Address}, "amount": {trimmed(gross, w.Asset)}, "withdrawOrderId": {w.ClientID}}
	if w.Memo != "" {
		q.Set("addressTag", w.Memo)
	}
	var r struct {
		ID string `json:"id"`
	}
	if err := b.do(ctx, http.MethodPost, "/sapi/v1/capital/withdraw/apply", q, true, &r); err != nil {
		return Transfer{}, b.answer(err)
	}
	return Transfer{ID: r.ID, State: Pending, FeeUnits: t.fee, HasFee: true}, nil
}

// FindWithdrawal implements Exchange (GET /sapi/v1/capital/withdraw/history), by the platform's
// reference in the week from when it was asked for: 6 is completed, 1 canceled, 3 rejected.
func (b *Binance) FindWithdrawal(ctx context.Context, w Withdrawal) (Transfer, error) {
	var rs []struct {
		ID              string `json:"id"`
		TxID            string `json:"txId"`
		Status          int    `json:"status"`
		Info            string `json:"info"`
		Fee             string `json:"transactionFee"`
		WithdrawOrderID string `json:"withdrawOrderId"`
	}
	from := w.AskedAt.Add(-time.Hour)
	q := url.Values{"withdrawOrderId": {w.ClientID}, "startTime": {strconv.FormatInt(from.UnixMilli(), 10)},
		"endTime": {strconv.FormatInt(from.Add(7*24*time.Hour-time.Minute).UnixMilli(), 10)}}
	if err := b.do(ctx, http.MethodGet, "/sapi/v1/capital/withdraw/history", q, true, &rs); err != nil {
		return Transfer{}, err
	}
	for _, r := range rs {
		if r.WithdrawOrderID != w.ClientID {
			continue
		}
		t := Transfer{ID: r.ID, State: Pending, TxID: r.TxID, Reason: r.Info, HasFee: r.Fee != ""}
		var err error
		if t.FeeUnits, err = size(r.Fee, w.Asset); err != nil {
			return Transfer{}, err
		}
		switch r.Status {
		case 6:
			t.State = Sent
		case 1, 3:
			t.State = Failed
		}
		return t, nil
	}
	return Transfer{}, ErrNotFound
}

// Balances implements Exchange (GET /api/v3/account): free plus locked.
func (b *Binance) Balances(ctx context.Context) (map[string]int64, error) {
	var r struct {
		Balances []struct {
			Asset  string `json:"asset"`
			Free   string `json:"free"`
			Locked string `json:"locked"`
		} `json:"balances"`
	}
	if err := b.do(ctx, http.MethodGet, "/api/v3/account", url.Values{"omitZeroBalances": {"true"}}, true, &r); err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, x := range r.Balances {
		if err := addBalance(out, x.Asset, x.Free); err != nil {
			return nil, err
		}
		if err := addBalance(out, x.Asset, x.Locked); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func networkFrom(m map[string]string, venue string) string {
	for k, v := range m {
		if v == venue {
			return k
		}
	}
	return strings.ToLower(venue)
}
