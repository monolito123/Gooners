package exchange

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Coinbase speaks the Coinbase Advanced Trade API (https://docs.cdp.coinbase.com): each
// request carries a fresh ES256 JWT naming its method, host and path. It trades USD and EUR
// pairs; deposits and withdrawals go through Coinbase's v2 wallet API, which this adapter
// leaves out (ErrUnsupported), so the router uses it for trading only.
type Coinbase struct {
	BaseURL string // default https://api.coinbase.com
	KeyName string // organizations/{org}/apiKeys/{id}
	Key     *ecdsa.PrivateKey
	Client  *http.Client
	Now     func() time.Time

	lots lotCache
}

// ParseCoinbaseKey reads the EC private key Coinbase issues (PEM, SEC 1 or PKCS #8).
func ParseCoinbaseKey(pemText string) (*ecdsa.PrivateKey, error) {
	b, _ := pem.Decode([]byte(strings.ReplaceAll(pemText, `\n`, "\n")))
	if b == nil {
		return nil, errors.New("coinbase: the key is not PEM")
	}
	if k, err := x509.ParseECPrivateKey(b.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	if err != nil {
		return nil, fmt.Errorf("coinbase: %w", err)
	}
	ec, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("coinbase: not an EC key")
	}
	return ec, nil
}

// Name implements Exchange.
func (c *Coinbase) Name() string { return "coinbase" }

func (c *Coinbase) base() string {
	if c.BaseURL != "" {
		return strings.TrimRight(c.BaseURL, "/")
	}
	return "https://api.coinbase.com"
}

// jwt signs the token for one request: uri is "METHOD host/path".
func (c *Coinbase) jwt(method, host, path string) (string, error) {
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	t := now().Unix()
	hdr, _ := json.Marshal(map[string]any{"alg": "ES256", "kid": c.KeyName, "nonce": hex.EncodeToString(nonce), "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{"sub": c.KeyName, "iss": "cdp", "nbf": t, "exp": t + 120, "uri": method + " " + host + path})
	enc := base64.RawURLEncoding
	signing := enc.EncodeToString(hdr) + "." + enc.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, c.Key, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64) // JOSE: r ‖ s, 32 bytes each
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signing + "." + enc.EncodeToString(sig), nil
}

func (c *Coinbase) do(ctx context.Context, method, path string, q url.Values, body, out any) error {
	u, err := url.Parse(c.base() + path)
	if err != nil {
		return err
	}
	token, err := c.jwt(method, u.Host, u.Path)
	if err != nil {
		return err
	}
	if len(q) > 0 {
		u.RawQuery = q.Encode()
	}
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	return doJSON(httpClient(c.Client), req, out, func(status int, b []byte) error {
		var e struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		if json.Unmarshal(b, &e) == nil && (e.Error != "" || e.Message != "") {
			return fmt.Errorf("coinbase: %s %s: %w", e.Error, e.Message, &statusError{status, method, path})
		}
		return nil
	})
}

// Book implements Exchange.
func (c *Coinbase) Book(ctx context.Context, base, quote string) (Book, error) {
	var r struct {
		Pricebooks []struct {
			Bids []struct {
				Price string `json:"price"`
			} `json:"bids"`
			Asks []struct {
				Price string `json:"price"`
			} `json:"asks"`
		} `json:"pricebooks"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v3/brokerage/best_bid_ask", url.Values{"product_ids": {base + "-" + quote}}, nil, &r); err != nil {
		return Book{}, err
	}
	if len(r.Pricebooks) == 0 || len(r.Pricebooks[0].Bids) == 0 || len(r.Pricebooks[0].Asks) == 0 {
		return Book{}, fmt.Errorf("%w: %s-%s", ErrUnsupported, base, quote)
	}
	pb := r.Pricebooks[0]
	return Book{Exchange: c.Name(), Base: base, Quote: quote, Bid: pb.Bids[0].Price, Ask: pb.Asks[0].Price, At: time.Now()}, nil
}

// Lot implements Exchange (GET /api/v3/brokerage/products/{product_id}).
func (c *Coinbase) Lot(ctx context.Context, base, quote string) (Lot, error) {
	return c.lots.get(base+"-"+quote, func() (Lot, error) {
		var r struct {
			Step     string `json:"base_increment"`
			Min      string `json:"base_min_size"`
			MinQuote string `json:"quote_min_size"`
		}
		if err := c.do(ctx, http.MethodGet, "/api/v3/brokerage/products/"+base+"-"+quote, nil, nil, &r); err != nil {
			return Lot{}, err
		}
		var l Lot
		var err error
		if l.Step, err = size(r.Step, base); err != nil {
			return Lot{}, err
		}
		if l.Min, err = size(r.Min, base); err != nil {
			return Lot{}, err
		}
		l.MinQuote, err = size(r.MinQuote, quote)
		return l, err
	})
}

// coinbaseOrder is an order as Coinbase shows it.
type coinbaseOrder struct {
	OrderID       string `json:"order_id"`
	ClientOrderID string `json:"client_order_id"`
	Status        string `json:"status"`
	FilledSize    string `json:"filled_size"`
	FilledValue   string `json:"filled_value"`
	TotalFees     string `json:"total_fees"`
}

// fill reads an order that ended. A canceled or expired one can have traded in part.
func (c *Coinbase) fill(o Order, r coinbaseOrder) (Fill, error) {
	f := Fill{Exchange: c.Name(), OrderID: r.OrderID, ClientID: o.ClientID, FeeAsset: o.Quote}
	switch r.Status {
	case "FILLED", "CANCELLED", "EXPIRED", "FAILED":
	default: // PENDING, OPEN, QUEUED and the like
		return Fill{}, fmt.Errorf("coinbase: order %s is still %s", r.OrderID, r.Status)
	}
	var err error
	if f.BaseUnits, err = size(r.FilledSize, o.Base); err != nil {
		return Fill{}, err
	}
	if f.QuoteUnits, err = size(r.FilledValue, o.Quote); err != nil {
		return Fill{}, err
	}
	if f.FeeUnits, err = size(r.TotalFees, o.Quote); err != nil {
		return Fill{}, err
	}
	if f.BaseUnits == 0 {
		return Fill{}, refused("coinbase: order %s is %s with nothing executed", r.OrderID, r.Status)
	}
	return f, nil
}

// Market implements Exchange: a market IOC order, then its historical record for the fill.
func (c *Coinbase) Market(ctx context.Context, o Order) (Fill, error) {
	if err := o.validate(); err != nil {
		return Fill{}, err
	}
	amount := map[string]string{}
	if o.BaseUnits > 0 {
		amount["base_size"] = trimmed(o.BaseUnits, o.Base)
	} else {
		amount["quote_size"] = trimmed(o.QuoteUnits, o.Quote)
	}
	var placed struct {
		Success         bool `json:"success"`
		SuccessResponse struct {
			OrderID string `json:"order_id"`
		} `json:"success_response"`
		ErrorResponse struct {
			Error   string `json:"error"`
			Message string `json:"message"`
			Reason  string `json:"new_order_failure_reason"`
		} `json:"error_response"`
	}
	req := map[string]any{"client_order_id": o.ClientID, "product_id": o.Base + "-" + o.Quote, "side": strings.ToUpper(o.Side),
		"order_configuration": map[string]any{"market_market_ioc": amount}}
	if err := c.do(ctx, http.MethodPost, "/api/v3/brokerage/orders", nil, req, &placed); err != nil {
		return Fill{}, verdict(err)
	}
	if !placed.Success {
		e := placed.ErrorResponse
		return Fill{}, refused("coinbase: %s %s %s", e.Error, e.Reason, e.Message)
	}
	path := "/api/v3/brokerage/orders/historical/" + url.PathEscape(placed.SuccessResponse.OrderID)
	for attempt := 0; ; attempt++ { // a market order ends at once; give it a moment
		var h struct {
			Order coinbaseOrder `json:"order"`
		}
		if err := c.do(ctx, http.MethodGet, path, nil, nil, &h); err != nil {
			return Fill{}, err
		}
		f, err := c.fill(o, h.Order)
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

// FindOrder implements Exchange. Coinbase does not filter orders by the client's ID, but shows it:
// the product's orders of those minutes are read through.
func (c *Coinbase) FindOrder(ctx context.Context, o Order) (Fill, error) {
	q := url.Values{"product_ids": {o.Base + "-" + o.Quote}, "limit": {"250"},
		"start_date": {o.PlacedAt.Add(-5 * time.Minute).UTC().Format(time.RFC3339)}, "end_date": {o.PlacedAt.Add(5 * time.Minute).UTC().Format(time.RFC3339)}}
	for range 100 {
		var r struct {
			Orders  []coinbaseOrder `json:"orders"`
			HasNext bool            `json:"has_next"`
			Cursor  string          `json:"cursor"`
		}
		if err := c.do(ctx, http.MethodGet, "/api/v3/brokerage/orders/historical/batch", q, nil, &r); err != nil {
			return Fill{}, err
		}
		for _, x := range r.Orders {
			if x.ClientOrderID == o.ClientID {
				return c.fill(o, x)
			}
		}
		if !r.HasNext || r.Cursor == "" {
			return Fill{}, ErrNotFound
		}
		q.Set("cursor", r.Cursor)
	}
	return Fill{}, errors.New("coinbase: more than 100 pages of orders in ten minutes")
}

// DepositAddress implements Exchange (not through Advanced Trade).
func (c *Coinbase) DepositAddress(context.Context, string, string) (string, string, error) {
	return "", "", fmt.Errorf("%w: coinbase deposits go through the v2 wallet API", ErrUnsupported)
}

// Deposits implements Exchange (not through Advanced Trade).
func (c *Coinbase) Deposits(context.Context, string, time.Time) ([]Deposit, error) {
	return nil, fmt.Errorf("%w: coinbase deposits go through the v2 wallet API", ErrUnsupported)
}

// Withdraw implements Exchange (not through Advanced Trade).
func (c *Coinbase) Withdraw(context.Context, Withdrawal) (Transfer, error) {
	return Transfer{}, refused("%w: coinbase withdrawals go through the v2 wallet API", ErrUnsupported)
}

// FindWithdrawal implements Exchange (not through Advanced Trade).
func (c *Coinbase) FindWithdrawal(context.Context, Withdrawal) (Transfer, error) {
	return Transfer{}, ErrNotFound
}

// Balances implements Exchange (GET /api/v3/brokerage/accounts, every page): available plus
// on hold.
func (c *Coinbase) Balances(ctx context.Context) (map[string]int64, error) {
	out := map[string]int64{}
	cursor := ""
	for range 100 {
		q := url.Values{"limit": {"250"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var r struct {
			Accounts []struct {
				Currency  string `json:"currency"`
				Available struct {
					Value string `json:"value"`
				} `json:"available_balance"`
				Hold struct {
					Value string `json:"value"`
				} `json:"hold"`
			} `json:"accounts"`
			HasNext bool   `json:"has_next"`
			Cursor  string `json:"cursor"`
		}
		if err := c.do(ctx, http.MethodGet, "/api/v3/brokerage/accounts", q, nil, &r); err != nil {
			return nil, err
		}
		for _, a := range r.Accounts {
			if err := addBalance(out, a.Currency, a.Available.Value); err != nil {
				return nil, err
			}
			if err := addBalance(out, a.Currency, a.Hold.Value); err != nil {
				return nil, err
			}
		}
		if !r.HasNext || r.Cursor == "" {
			return out, nil
		}
		cursor = r.Cursor
	}
	return nil, fmt.Errorf("coinbase: more than 100 pages of accounts")
}
