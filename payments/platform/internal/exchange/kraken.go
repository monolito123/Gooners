package exchange

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Kraken speaks the Kraken spot REST API (https://docs.kraken.com/api): private calls are
// form POSTs signed with API-Sign = base64(HMAC-SHA512(secret, path ‖ SHA-256(nonce ‖ body))).
// It lists USD and EUR pairs, used for merchants' international (USD, EUR) balances.
type Kraken struct {
	BaseURL   string // default https://api.kraken.com
	APIKey    string
	SecretKey string // base64, as Kraken issues it
	// WithdrawKeys maps a destination address to the withdrawal key name registered for it
	// at Kraken, which only withdraws to addresses approved in advance.
	WithdrawKeys map[string]string
	Client       *http.Client
	Now          func() time.Time

	lots lotCache
}

var krakenAssets = map[string]string{"BTC": "XBT"}

// krakenMethods are Kraken's deposit method names per asset and network.
var krakenMethods = map[string]string{
	"BTC/bitcoin": "Bitcoin", "ETH/ethereum": "Ether (Hex)", "USDT/ethereum": "Tether USD (ERC20)",
	"USDT/tron": "Tether USD (TRC20)", "USDC/ethereum": "USDC", "USDC/solana": "USDC (SPL)",
}

// Name implements Exchange.
func (k *Kraken) Name() string { return "kraken" }

func ka(code string) string {
	if a, ok := krakenAssets[code]; ok {
		return a
	}
	return code
}

func (k *Kraken) base() string {
	if k.BaseURL != "" {
		return strings.TrimRight(k.BaseURL, "/")
	}
	return "https://api.kraken.com"
}

type krakenEnvelope struct {
	Error  []string        `json:"error"`
	Result json.RawMessage `json:"result"`
}

func (k *Kraken) public(ctx context.Context, path string, q url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.base()+path+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	return k.decode(req, out)
}

func (k *Kraken) now() time.Time {
	if k.Now != nil {
		return k.Now()
	}
	return time.Now()
}

func (k *Kraken) private(ctx context.Context, method string, form url.Values, out any) error {
	nonce := strconv.FormatInt(k.now().UnixMicro(), 10)
	form.Set("nonce", nonce)
	body := form.Encode()
	path := "/0/private/" + method
	secret, err := base64.StdEncoding.DecodeString(k.SecretKey)
	if err != nil {
		return fmt.Errorf("kraken: the secret is not base64: %w", err)
	}
	sum := sha256.Sum256([]byte(nonce + body))
	m := hmac.New(sha512.New, secret)
	m.Write([]byte(path))
	m.Write(sum[:])
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, k.base()+path, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("API-Key", k.APIKey)
	req.Header.Set("API-Sign", base64.StdEncoding.EncodeToString(m.Sum(nil)))
	return k.decode(req, out)
}

func (k *Kraken) decode(req *http.Request, out any) error {
	var env krakenEnvelope
	if err := doJSON(httpClient(k.Client), req, &env, func(int, []byte) error { return nil }); err != nil {
		return err
	}
	if len(env.Error) > 0 {
		return krakenError(env.Error)
	}
	return json.Unmarshal(env.Result, out)
}

// krakenError is Kraken's list of errors, each as "ECategory:Message".
type krakenError []string

func (e krakenError) Error() string { return "kraken: " + strings.Join(e, "; ") }

// answer is verdict for Kraken's own errors. The ones about the order, the funding, the key or the
// arguments are refusals. Those about the service (EService:Deadline elapsed, Unavailable, Busy)
// and EGeneral:Internal error leave the outcome open.
func (k *Kraken) answer(err error) error {
	var e krakenError
	if !errors.As(err, &e) {
		return verdict(err)
	}
	for _, x := range e {
		category, _, _ := strings.Cut(x, ":")
		switch category {
		case "EOrder", "EFunding", "EAPI", "EQuery", "ETrade":
		case "EGeneral":
			if x == "EGeneral:Internal error" {
				return err
			}
		default:
			return err
		}
	}
	return refused("%w", err)
}

// ReferenceAt is what a venue finds an order or a withdrawal of ours by. Kraken takes no reference of
// ours for a withdrawal, which is found by its time, amount and address.
func ReferenceAt(venue, id string) string {
	if venue == "kraken" {
		return clientOrder(id)
	}
	return id
}

// clientOrder is the platform's order ID as Kraken takes one: a UUID, or up to 18 characters.
func clientOrder(id string) string {
	h := sha256.Sum256([]byte(id))
	h[6], h[8] = h[6]&0x0f|0x80, h[8]&0x3f|0x80 // version 8 (RFC 9562): the application's own scheme
	return fmt.Sprintf("%x-%x-%x-%x-%x", h[:4], h[4:6], h[6:8], h[8:10], h[10:16])
}

// Book implements Exchange.
func (k *Kraken) Book(ctx context.Context, base, quote string) (Book, error) {
	var r map[string]struct {
		A []string `json:"a"`
		B []string `json:"b"`
	}
	if err := k.public(ctx, "/0/public/Ticker", url.Values{"pair": {ka(base) + ka(quote)}}, &r); err != nil {
		return Book{}, err
	}
	for _, t := range r { // one pair asked, one returned (under Kraken's own pair name)
		if len(t.A) > 0 && len(t.B) > 0 {
			return Book{Exchange: k.Name(), Base: base, Quote: quote, Bid: t.B[0], Ask: t.A[0], At: time.Now()}, nil
		}
	}
	return Book{}, fmt.Errorf("%w: %s/%s", ErrUnsupported, base, quote)
}

// Lot implements Exchange (GET /0/public/AssetPairs).
func (k *Kraken) Lot(ctx context.Context, base, quote string) (Lot, error) {
	return k.lots.get(base+"/"+quote, func() (Lot, error) {
		var r map[string]struct {
			Decimals int    `json:"lot_decimals"`
			OrderMin string `json:"ordermin"`
			CostMin  string `json:"costmin"`
		}
		if err := k.public(ctx, "/0/public/AssetPairs", url.Values{"pair": {ka(base) + ka(quote)}}, &r); err != nil {
			return Lot{}, err
		}
		for _, p := range r { // one pair asked, one returned (under Kraken's own pair name)
			l := Lot{Step: 1}
			for range asset(base).Decimals - p.Decimals {
				l.Step *= 10
			}
			var err error
			if l.Min, err = size(p.OrderMin, base); err != nil {
				return Lot{}, err
			}
			l.MinQuote, err = size(p.CostMin, quote)
			return l, err
		}
		return Lot{}, fmt.Errorf("%w: %s/%s", ErrUnsupported, base, quote)
	})
}

// krakenOrder is an order as OpenOrders, ClosedOrders and QueryOrders show it.
type krakenOrder struct {
	Status   string `json:"status"` // pending, open, closed, canceled, expired
	Reason   string `json:"reason"`
	VolExec  string `json:"vol_exec"`
	Cost     string `json:"cost"`
	Fee      string `json:"fee"`
	ClientID string `json:"cl_ord_id"`
}

// fill reads an order that ended. A canceled or expired one can have traded in part.
func (k *Kraken) fill(o Order, id string, r krakenOrder) (Fill, error) {
	f := Fill{Exchange: k.Name(), OrderID: id, ClientID: o.ClientID, FeeAsset: o.Quote}
	switch r.Status {
	case "closed", "canceled", "expired":
	default:
		return Fill{}, fmt.Errorf("kraken: order %s is still %s", id, r.Status)
	}
	var err error
	if f.BaseUnits, err = decimal(r.VolExec, o.Base); err != nil {
		return Fill{}, err
	}
	if f.QuoteUnits, err = decimal(r.Cost, o.Quote); err != nil {
		return Fill{}, err
	}
	if f.FeeUnits, err = decimal(r.Fee, o.Quote); err != nil {
		return Fill{}, err
	}
	if f.BaseUnits == 0 {
		return Fill{}, refused("kraken: order %s is %s with nothing executed: %s", id, r.Status, r.Reason)
	}
	return f, nil
}

// orderDeadline is how long the matching engine may take to see an order. Kraken refuses one
// that arrives later, so an order without an answer does not trade minutes afterwards.
const orderDeadline = 10 * time.Second

// Market implements Exchange. A quote-sized order is a buy with the viqc flag (volume in quote
// currency). cl_ord_id is unique among open orders only: it names the order for FindOrder.
func (k *Kraken) Market(ctx context.Context, o Order) (Fill, error) {
	if err := o.validate(); err != nil {
		return Fill{}, err
	}
	form := url.Values{"pair": {ka(o.Base) + ka(o.Quote)}, "type": {o.Side}, "ordertype": {"market"}, "cl_ord_id": {clientOrder(o.ClientID)},
		"deadline": {k.now().Add(orderDeadline).UTC().Format(time.RFC3339)}}
	if o.BaseUnits > 0 {
		form.Set("volume", trimmed(o.BaseUnits, o.Base))
	} else {
		if o.Side != Buy {
			return Fill{}, refused("%w: kraken sizes sells in the base asset", ErrUnsupported)
		}
		form.Set("volume", trimmed(o.QuoteUnits, o.Quote))
		form.Set("oflags", "viqc")
	}
	var placed struct {
		TxID []string `json:"txid"`
	}
	if err := k.private(ctx, "AddOrder", form, &placed); err != nil {
		return Fill{}, k.answer(err)
	}
	if len(placed.TxID) == 0 {
		return Fill{}, errors.New("kraken: no order ID")
	}
	id := placed.TxID[0]
	for attempt := 0; ; attempt++ { // a market order closes at once; give it a moment
		var q map[string]krakenOrder
		if err := k.private(ctx, "QueryOrders", url.Values{"txid": {id}}, &q); err != nil {
			return Fill{}, err
		}
		f, err := k.fill(o, id, q[id])
		if err == nil || errors.Is(err, ErrRefused) || attempt == 4 {
			return f, err
		}
		select {
		case <-ctx.Done():
			return Fill{}, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// FindOrder implements Exchange, by the client order ID: first among the open orders, then among
// the closed ones, so that an order closing meanwhile is seen.
func (k *Kraken) FindOrder(ctx context.Context, o Order) (Fill, error) {
	id := clientOrder(o.ClientID)
	for _, method := range []string{"OpenOrders", "ClosedOrders"} {
		form := url.Values{"cl_ord_id": {id}}
		if method == "ClosedOrders" {
			form.Set("start", strconv.FormatInt(o.PlacedAt.Add(-time.Hour).Unix(), 10))
		}
		var r struct {
			Open   map[string]krakenOrder `json:"open"`
			Closed map[string]krakenOrder `json:"closed"`
		}
		if err := k.private(ctx, method, form, &r); err != nil {
			return Fill{}, err
		}
		for _, orders := range []map[string]krakenOrder{r.Open, r.Closed} {
			for txid, x := range orders {
				if x.ClientID == id {
					return k.fill(o, txid, x)
				}
			}
		}
	}
	return Fill{}, ErrNotFound
}

// DepositAddress implements Exchange.
func (k *Kraken) DepositAddress(ctx context.Context, code, network string) (string, string, error) {
	method, ok := krakenMethods[code+"/"+network]
	if !ok {
		return "", "", fmt.Errorf("%w: %s on %s", ErrUnsupported, code, network)
	}
	var r []struct {
		Address string `json:"address"`
		Tag     string `json:"tag"`
		Memo    string `json:"memo"`
	}
	if err := k.private(ctx, "DepositAddresses", url.Values{"asset": {ka(code)}, "method": {method}}, &r); err != nil {
		return "", "", err
	}
	if len(r) == 0 {
		return "", "", errors.New("kraken: no deposit address")
	}
	return r[0].Address, r[0].Tag + r[0].Memo, nil
}

// krakenPage is a page of a funding list. Kraken documents next_cursor, and the list's own name
// only for deposits, so the one array in the answer is the list.
type krakenPage[T any] struct {
	List []T
	Next string
}

// UnmarshalJSON implements json.Unmarshaler.
func (p *krakenPage[T]) UnmarshalJSON(b []byte) error {
	*p = krakenPage[T]{}
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '[' {
		return json.Unmarshal(b, &p.List)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return err
	}
	for name, v := range fields {
		switch {
		case name == "next_cursor":
			var next *string // null on the last page
			if err := json.Unmarshal(v, &next); err != nil {
				return err
			}
			if next != nil {
				p.Next = *next
			}
		case v[0] == '[':
			if err := json.Unmarshal(v, &p.List); err != nil {
				return err
			}
		}
	}
	return nil
}

// Deposits implements Exchange, page by page.
func (k *Kraken) Deposits(ctx context.Context, code string, since time.Time) ([]Deposit, error) {
	type record struct {
		Method string `json:"method"`
		RefID  string `json:"refid"`
		TxID   string `json:"txid"`
		Info   string `json:"info"`
		Amount string `json:"amount"`
		Time   int64  `json:"time"`
		Status string `json:"status"`
	}
	var out []Deposit
	for cursor := "true"; cursor != ""; {
		var page krakenPage[record]
		form := url.Values{"asset": {ka(code)}, "start": {strconv.FormatInt(since.Unix(), 10)}, "cursor": {cursor}}
		if err := k.private(ctx, "DepositStatus", form, &page); err != nil {
			return nil, err
		}
		for _, r := range page.List {
			units, err := decimal(r.Amount, code)
			if err != nil {
				return nil, err
			}
			network := ""
			for key, m := range krakenMethods {
				if m == r.Method && strings.HasPrefix(key, code+"/") {
					network = strings.TrimPrefix(key, code+"/")
				}
			}
			out = append(out, Deposit{ID: r.RefID, Asset: code, Network: network, Address: r.Info, TxID: r.TxID, Units: units,
				Confirmed: r.Status == "Success", At: time.Unix(r.Time, 0)})
		}
		if page.Next == cursor {
			return nil, errors.New("kraken: the list of deposits does not end")
		}
		cursor = page.Next
	}
	return out, nil
}

// quoteWithdrawal finds the amount to ask for so that w.Units reach the address, and what the
// withdrawal costs. WithdrawInfo answers with the net amount, after fees.
func (k *Kraken) quoteWithdrawal(ctx context.Context, w Withdrawal, key string) (gross, fee int64, err error) {
	gross = w.Units + w.FeeUnits
	for range 3 {
		var r struct {
			Amount string `json:"amount"`
			Fee    string `json:"fee"`
		}
		if err := k.private(ctx, "WithdrawInfo", url.Values{"asset": {ka(w.Asset)}, "key": {key}, "amount": {trimmed(gross, w.Asset)}}, &r); err != nil {
			return 0, 0, err
		}
		net, err := decimal(r.Amount, w.Asset)
		if err != nil {
			return 0, 0, err
		}
		if fee, err = decimal(r.Fee, w.Asset); err != nil {
			return 0, 0, err
		}
		if net == w.Units {
			return gross, fee, nil
		}
		gross += w.Units - net
	}
	return 0, 0, fmt.Errorf("kraken: no amount leaves %s %s after the fee", trimmed(w.Units, w.Asset), w.Asset)
}

// Withdraw implements Exchange, to an address registered at Kraken under a withdrawal key.
// max_fee refuses it if the fee rose since it was asked.
func (k *Kraken) Withdraw(ctx context.Context, w Withdrawal) (Transfer, error) {
	key, ok := k.WithdrawKeys[w.Address]
	if !ok {
		return Transfer{}, refused("%w: register %s at Kraken as a withdrawal key first", ErrUnsupported, w.Address)
	}
	gross, fee, err := k.quoteWithdrawal(ctx, w, key)
	if err != nil {
		return Transfer{}, refused("what a withdrawal costs is not known: %w", err) // nothing was asked for
	}
	if err := w.dear(fee); err != nil {
		return Transfer{}, err
	}
	var r struct {
		RefID string `json:"refid"`
	}
	if err := k.private(ctx, "Withdraw", url.Values{"asset": {ka(w.Asset)}, "key": {key}, "address": {w.Address},
		"amount": {trimmed(gross, w.Asset)}, "max_fee": {trimmed(fee, w.Asset)}}, &r); err != nil {
		return Transfer{}, k.answer(err)
	}
	return Transfer{ID: r.RefID, State: Pending, FeeUnits: fee, HasFee: true}, nil
}

// withdrawalMatch is how far from the asking a withdrawal without an answer is looked for: wide,
// so that a clock that is off does not make one that was sent look like one never received.
const withdrawalMatch = 15 * time.Minute

// FindWithdrawal implements Exchange (WithdrawStatus). Kraken takes no reference with a
// withdrawal. One whose answer came is found by its refid. One without is the only withdrawal of
// that amount to that address around that time that no other withdrawal here has; when two fit, a
// person has to tell.
func (k *Kraken) FindWithdrawal(ctx context.Context, w Withdrawal) (Transfer, error) {
	type record struct {
		RefID  string `json:"refid"`
		TxID   string `json:"txid"`
		Amount string `json:"amount"`
		Fee    string `json:"fee"`
		Status string `json:"status"`
		Prop   string `json:"status-prop"`
		Key    string `json:"key"`
	}
	var page krakenPage[record]
	key := k.WithdrawKeys[w.Address]
	form := url.Values{"asset": {ka(w.Asset)}, "cursor": {"true"}, "limit": {"500"},
		"start": {strconv.FormatInt(w.AskedAt.Add(-withdrawalMatch).Unix(), 10)}, "end": {strconv.FormatInt(w.AskedAt.Add(withdrawalMatch).Unix(), 10)}}
	if err := k.private(ctx, "WithdrawStatus", form, &page); err != nil {
		return Transfer{}, err
	}
	var found []Transfer
	for _, r := range page.List {
		if w.VenueID != "" && r.RefID != w.VenueID {
			continue
		}
		net, err := decimal(r.Amount, w.Asset)
		if err != nil {
			return Transfer{}, err
		}
		fee, err := size(r.Fee, w.Asset)
		if err != nil {
			return Transfer{}, err
		}
		same := net == w.Units || net == w.Units+fee // Kraken does not say whether it includes the fee
		if w.VenueID == "" && (r.Key != key || !same || w.Used != nil && w.Used(r.RefID)) {
			continue
		}
		t := Transfer{ID: r.RefID, State: Pending, TxID: r.TxID, Reason: strings.TrimSpace(r.Status + " " + r.Prop), FeeUnits: fee, HasFee: r.Fee != ""}
		switch {
		case r.Status == "Failure" || r.Prop == "canceled":
			t.State = Failed
		case r.Status == "Success" && r.Prop != "return":
			t.State = Sent
		}
		found = append(found, t)
	}
	switch {
	case len(found) == 1:
		return found[0], nil
	case len(found) > 1:
		return Transfer{}, fmt.Errorf("kraken: %d withdrawals fit %s", len(found), w.ClientID)
	case page.Next != "":
		return Transfer{}, fmt.Errorf("kraken: more than 500 withdrawals of %s around %s", w.Asset, w.AskedAt.UTC().Format(time.RFC3339))
	}
	return Transfer{}, ErrNotFound
}

// fromKraken maps Kraken's asset codes back to the registry's: the legacy four-letter codes
// (XXBT, XETH, ZEUR) lose their prefix, and XBT is BTC. Codes with a suffix (".F" earn, ".S"
// staked) are other products, not custody.
func fromKraken(code string) string {
	if strings.Contains(code, ".") {
		return ""
	}
	if len(code) == 4 && (code[0] == 'X' || code[0] == 'Z') {
		code = code[1:]
	}
	for ours, theirs := range krakenAssets {
		if code == theirs {
			return ours
		}
	}
	return code
}

// Balances implements Exchange (private Balance).
func (k *Kraken) Balances(ctx context.Context) (map[string]int64, error) {
	var r map[string]string
	if err := k.private(ctx, "Balance", url.Values{}, &r); err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for code, amount := range r {
		if c := fromKraken(code); c != "" {
			if err := addBalance(out, c, amount); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}
