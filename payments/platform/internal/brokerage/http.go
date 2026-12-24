package brokerage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/trace"
)

// Brapi reads B3 quotes from brapi.dev (https://brapi.dev/docs): GET /api/quote/{ticker}.
// Most tickers need a token; quotes are delayed per brapi's plan, which is enough to show a
// price before an order (the broker executes at the market).
type Brapi struct {
	BaseURL string // default https://brapi.dev
	Token   string
	Client  *http.Client
}

// Quote returns a ticker's last price.
func (b *Brapi) Quote(ctx context.Context, ticker string) (Quote, error) {
	in, err := Parse(ticker)
	if err != nil {
		return Quote{}, err
	}
	base := "https://brapi.dev"
	if b.BaseURL != "" {
		base = strings.TrimRight(b.BaseURL, "/")
	}
	u := base + "/api/quote/" + url.PathEscape(in.Ticker)
	if b.Token != "" {
		u += "?token=" + url.QueryEscape(b.Token)
	}
	var r struct {
		Results []struct {
			Symbol            string      `json:"symbol"`
			ShortName         string      `json:"shortName"` // often the ticker again
			LongName          string      `json:"longName"`
			Currency          string      `json:"currency"`
			Price             json.Number `json:"regularMarketPrice"` // null, as the next two, when it has not traded
			ChangePercent     json.Number `json:"regularMarketChangePercent"`
			RegularMarketTime string      `json:"regularMarketTime"`
		} `json:"results"`
		Error   bool   `json:"error"`
		Message string `json:"message"`
	}
	if err := getJSON(ctx, b.Client, u, nil, &r); err != nil {
		return Quote{}, unlisted(err, in.Ticker)
	}
	if r.Error {
		return Quote{}, fmt.Errorf("brapi: %s", r.Message)
	}
	if len(r.Results) == 0 {
		return Quote{}, fmt.Errorf("%w: %s", ErrUnlisted, in.Ticker)
	}
	x := r.Results[0]
	q := Quote{Ticker: in.Ticker, Name: x.LongName, Last: decimal(x.Price, 2, 4), Change: decimal(x.ChangePercent, 2, 2)}
	if x.ShortName != "" && x.ShortName != x.Symbol {
		q.Name = x.ShortName
	}
	if q.At, err = time.Parse(time.RFC3339, x.RegularMarketTime); err != nil || q.Last == "" || x.Currency != "" && x.Currency != "BRL" {
		return Quote{}, fmt.Errorf("brapi: no price in reais for %s: %q %s at %q", in.Ticker, x.Price, x.Currency, x.RegularMarketTime)
	}
	return q, nil
}

// decimal is a JSON number (40.8, 1e-7) as the platform writes prices, with at least so many
// places and at most so many ("40.80"); empty when there is none.
func decimal(n json.Number, least, most int) string {
	v, ok := new(big.Rat).SetString(n.String())
	if !ok {
		return ""
	}
	s := v.FloatString(most)
	for i := most; i > least && strings.HasSuffix(s, "0"); i-- {
		s = s[:len(s)-1]
	}
	if strings.Trim(s, "-0.") == "" {
		s = strings.TrimPrefix(s, "-")
	}
	return s
}

// unlisted tells a price source's "there is no such instrument" from its other errors.
func unlisted(err error, ticker string) error {
	var se *statusError
	if errors.As(err, &se) && se.Status == http.StatusNotFound {
		return fmt.Errorf("%w: %s", ErrUnlisted, ticker)
	}
	return err
}

// Client speaks the broker contract an adapter to a CVM-authorized broker implements:
//
//	GET  {base}/quotes/{ticker}     → Quote (404: B3 does not list it)
//	POST {base}/orders              ← Order, → Execution (the same client_id trades once)
//	GET  {base}/orders/{client_id}  → Execution
//
// with a bearer token. A 4xx says that nothing was traded and nothing will be, except 404 on the
// lookup: an order that was never received. An order still open answers 409. Quotes come from
// Quotes when set (brapi), else from the broker.
type Client struct {
	BaseURL, Token, BrokerName string
	Quotes                     *Brapi
	HTTP                       *http.Client
}

// Name implements Broker.
func (c *Client) Name() string { return c.BrokerName }

// Quote implements Broker.
func (c *Client) Quote(ctx context.Context, ticker string) (Quote, error) {
	if c.Quotes != nil {
		return c.Quotes.Quote(ctx, ticker)
	}
	in, err := Parse(ticker)
	if err != nil {
		return Quote{}, err
	}
	var q Quote
	if err := getJSON(ctx, c.HTTP, strings.TrimRight(c.BaseURL, "/")+"/quotes/"+url.PathEscape(in.Ticker), c.auth(), &q); err != nil {
		return Quote{}, unlisted(err, in.Ticker)
	}
	return q, nil
}

// Place implements Broker.
func (c *Client) Place(ctx context.Context, o Order) (Execution, error) {
	b, _ := json.Marshal(o)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+"/orders", bytes.NewReader(b))
	if err != nil {
		return Execution{}, refused("%w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range c.auth() {
		req.Header.Set(k, v)
	}
	var e Execution
	if err := send(c.HTTP, req, &e); err != nil {
		return Execution{}, verdict(err)
	}
	return e, e.answers(o)
}

// Find implements Broker.
func (c *Client) Find(ctx context.Context, o Order) (Execution, error) {
	var e Execution
	err := getJSON(ctx, c.HTTP, strings.TrimRight(c.BaseURL, "/")+"/orders/"+url.PathEscape(o.ClientID), c.auth(), &e)
	var se *statusError
	switch {
	case errors.As(err, &se) && se.Status == http.StatusNotFound:
		return Execution{}, ErrNotFound
	case errors.As(err, &se) && se.Status == http.StatusUnprocessableEntity:
		return Execution{}, refused("%w", err) // it was refused when it was placed
	case err != nil:
		return Execution{}, err
	}
	return e, e.answers(o)
}

// answers checks that an execution is the one asked for: money is booked on its word.
func (e Execution) answers(o Order) error {
	if e.OrderID == "" || e.Ticker != o.Ticker || e.Quantity <= 0 || e.Quantity > o.Quantity || e.GrossCents <= 0 || e.FeesCents < 0 {
		return fmt.Errorf("brokerage: the answer to order %s does not match it: %+v", o.ClientID, e)
	}
	return nil
}

// statusError is an answer other than 2xx.
type statusError struct {
	Status       int
	Call, Detail string
}

func (e *statusError) Error() string {
	return strings.TrimSpace(fmt.Sprintf("%s: HTTP %d %s", e.Call, e.Status, e.Detail))
}

// verdict tells the error of a request that did nothing from one that leaves its outcome open.
func verdict(err error) error {
	var se *statusError
	var op *net.OpError
	switch {
	case errors.As(err, &op) && (op.Op == "dial" || op.Op == "proxyconnect"):
		return refused("%w", err)
	case errors.As(err, &se) && se.Status/100 == 4 && se.Status != http.StatusRequestTimeout && se.Status != http.StatusConflict:
		return refused("%w", err)
	}
	return err
}

func (c *Client) auth() map[string]string {
	return map[string]string{"Authorization": "Bearer " + c.Token}
}

func getJSON(ctx context.Context, hc *http.Client, u string, headers map[string]string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return send(hc, req, out)
}

func send(hc *http.Client, req *http.Request, out any) error {
	if hc == nil {
		hc = trace.HTTP(15 * time.Second)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return &statusError{Status: resp.StatusCode, Call: req.Method + " " + req.URL.Path, Detail: strings.TrimSpace(string(raw))}
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	return d.Decode(out)
}
