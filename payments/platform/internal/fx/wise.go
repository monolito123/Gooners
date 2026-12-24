package fx

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/assets"
	"github.com/monolito123/Gooners/payments/platform/internal/trace"
)

// Wise speaks the Wise Platform API (https://docs.wise.com/api-docs) for a business profile:
// rates, balance conversions (a quote, then a balance movement), the profile's account
// details, balance statements for incoming credits, and transfers (recipient, quote,
// transfer, funding from the balance). Conversions and transfers carry an ID derived from the
// platform's own, by which one without an answer is asked about again.
type Wise struct {
	BaseURL   string // https://api.wise.com (sandbox: https://api.sandbox.transferwise.tech)
	Token     string
	ProfileID string
	Client    *http.Client
}

// Name implements Provider.
func (w *Wise) Name() string { return "wise" }

func (w *Wise) base() string {
	if w.BaseURL != "" {
		return strings.TrimRight(w.BaseURL, "/")
	}
	return "https://api.wise.com"
}

// ReferenceAt is what a provider's website finds a conversion or a payment of ours by.
func ReferenceAt(provider, id string) string {
	if provider == "wise" {
		return uuidFor(id)
	}
	return id
}

// uuidFor turns a platform ID into the UUID Wise expects for idempotency.
func uuidFor(id string) string {
	h := sha256.Sum256([]byte("goonerspay/v1/wise:" + id))
	h[6] = h[6]&0x0f | 0x50 // version 5 layout
	h[8] = h[8]&0x3f | 0x80
	x := hex.EncodeToString(h[:16])
	return x[:8] + "-" + x[8:12] + "-" + x[12:16] + "-" + x[16:20] + "-" + x[20:32]
}

func (w *Wise) do(ctx context.Context, method, path string, body any, idem string, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, w.base()+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+w.Token)
	req.Header.Set("Content-Type", "application/json")
	if idem != "" {
		req.Header.Set("X-idempotence-uuid", idem)
	}
	c := w.Client
	if c == nil {
		c = trace.HTTP(20 * time.Second)
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Errors []struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"errors"`
		}
		out := &wiseError{Status: resp.StatusCode, Call: method + " " + path}
		if json.Unmarshal(raw, &e) == nil && len(e.Errors) > 0 {
			out.Reason = e.Errors[0].Code + " " + e.Errors[0].Message
		}
		return out
	}
	if out == nil {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber() // amounts and rates stay exact
	return d.Decode(out)
}

// wiseError is an answer other than 2xx.
type wiseError struct {
	Status       int
	Call, Reason string
}

func (e *wiseError) Error() string {
	return strings.TrimSpace(fmt.Sprintf("wise: %s: HTTP %d %s", e.Call, e.Status, e.Reason))
}

// verdict tells the error of a request that did nothing from one that leaves its outcome open.
// One that never left, or was answered with a 4xx, did nothing, but for a timeout (408) and a
// conflict with an earlier one (409).
func verdict(err error) error {
	var we *wiseError
	var op *net.OpError
	switch {
	case errors.As(err, &op) && (op.Op == "dial" || op.Op == "proxyconnect"):
		return refused("%w", err)
	case errors.As(err, &we) && we.Status/100 == 4 && we.Status != http.StatusRequestTimeout && we.Status != http.StatusConflict:
		return refused("%w", err)
	}
	return err
}

func units(n json.Number, currency string) (int64, error) {
	a, err := assets.Get(currency)
	if err != nil {
		return 0, err
	}
	s := n.String()
	if i := strings.IndexByte(s, '.'); i >= 0 && len(s)-i-1 > a.Decimals {
		s = s[:i+1+a.Decimals]
	}
	return a.Parse(s)
}

func amount(n int64, currency string) json.Number {
	a, _ := assets.Get(currency)
	return json.Number(a.Format(n))
}

// Rate implements Provider (GET /v1/rates).
func (w *Wise) Rate(ctx context.Context, from, to string) (string, error) {
	var rs []struct {
		Rate json.Number `json:"rate"`
	}
	if err := w.do(ctx, http.MethodGet, "/v1/rates?"+url.Values{"source": {from}, "target": {to}}.Encode(), nil, "", &rs); err != nil {
		return "", err
	}
	if len(rs) == 0 {
		return "", fmt.Errorf("%w: %s/%s", ErrUnsupported, from, to)
	}
	return rs[0].Rate.String(), nil
}

type wiseQuote struct {
	ID      string `json:"id"`
	Options []struct {
		PayIn string `json:"payIn"`
		Fee   struct {
			Total json.Number `json:"total"`
		} `json:"fee"`
	} `json:"paymentOptions"`
}

func (w *Wise) quote(ctx context.Context, body map[string]any) (wiseQuote, error) {
	var q wiseQuote
	err := w.do(ctx, http.MethodPost, "/v3/profiles/"+w.ProfileID+"/quotes", body, "", &q)
	return q, err
}

// Quote implements Provider. The rate holds for 30 minutes.
func (w *Wise) Quote(ctx context.Context, c Conversion) (string, error) {
	q, err := w.quote(ctx, map[string]any{"sourceCurrency": c.From, "targetCurrency": c.To, "sourceAmount": amount(c.FromUnits, c.From), "payOut": "BALANCE"})
	return q.ID, err
}

// quoteHolds is how long after a quote a refusal of a repeated conversion still means that the
// first one did not happen. Later, the quote's own end may be all that is refused.
const quoteHolds = 25 * time.Minute

// Convert implements Provider: a balance movement between the profile's balances
// (POST /v2/profiles/{id}/balance-movements). X-idempotence-uuid is for asking again.
func (w *Wise) Convert(ctx context.Context, c Conversion) (Converted, error) {
	var mv struct {
		ID           json.Number `json:"id"`
		State        string      `json:"state"`
		Rate         json.Number `json:"rate"`
		TargetAmount struct {
			Value    json.Number `json:"value"`
			Currency string      `json:"currency"`
		} `json:"targetAmount"`
	}
	err := w.do(ctx, http.MethodPost, "/v2/profiles/"+w.ProfileID+"/balance-movements", map[string]any{"quoteId": c.QuoteID}, uuidFor(c.ClientID), &mv)
	if err != nil && c.Again {
		// Only an answer about the conversion itself says that the first one did not happen.
		var we *wiseError
		if errors.As(err, &we) && (we.Status == http.StatusBadRequest || we.Status == http.StatusUnprocessableEntity) && time.Since(c.QuotedAt) < quoteHolds {
			return Converted{}, refused("%w", err)
		}
		return Converted{}, err
	}
	if err != nil {
		return Converted{}, verdict(err)
	}
	switch mv.State {
	case "COMPLETED", "":
	case "CANCELLED", "REVERSED":
		return Converted{}, refused("wise: conversion %s is %s", mv.ID, mv.State)
	default:
		return Converted{}, fmt.Errorf("wise: conversion %s is still %s", mv.ID, mv.State)
	}
	n, err := units(mv.TargetAmount.Value, c.To)
	if err != nil {
		return Converted{}, err
	}
	return Converted{ID: mv.ID.String(), ToUnits: n, Rate: mv.Rate.String()}, nil
}

// AccountDetails implements Provider (GET /v1/profiles/{id}/account-details): the local
// receiving details of the profile's balance in currency.
func (w *Wise) AccountDetails(ctx context.Context, currency, reference string) (Details, error) {
	var rs []struct {
		Currency struct {
			Code string `json:"code"`
		} `json:"currency"`
		ReceiveOptions []struct {
			Type    string `json:"type"`
			Details []struct {
				Type string `json:"type"`
				Body string `json:"body"`
			} `json:"details"`
		} `json:"receiveOptions"`
	}
	if err := w.do(ctx, http.MethodGet, "/v1/profiles/"+w.ProfileID+"/account-details", nil, "", &rs); err != nil {
		return Details{}, err
	}
	for _, r := range rs {
		if r.Currency.Code != currency {
			continue
		}
		d := Details{Currency: currency, Reference: reference}
		for _, o := range r.ReceiveOptions {
			for _, f := range o.Details {
				switch f.Type {
				case "ACCOUNT_HOLDER":
					d.Holder = f.Body
				case "BANK_NAME_AND_ADDRESS", "BANK_NAME":
					d.Bank = f.Body
				case "IBAN":
					d.IBAN = f.Body
				case "SWIFT_CODE", "BIC":
					d.BIC = f.Body
				case "ACCOUNT_NUMBER":
					d.AccountNumber = f.Body
				case "ROUTING_NUMBER", "ACH_ROUTING_NUMBER":
					d.RoutingNumber = f.Body
				case "SORT_CODE":
					d.SortCode = f.Body
				}
			}
		}
		return d, nil
	}
	return Details{}, fmt.Errorf("%w: no %s account details on the profile", ErrUnsupported, currency)
}

type wiseBalance struct {
	ID       json.Number `json:"id"`
	Currency string      `json:"currency"`
	Amount   struct {
		Value json.Number `json:"value"`
	} `json:"amount"` // available
	Reserved struct {
		Value json.Number `json:"value"`
	} `json:"reservedAmount"`
}

func (w *Wise) balances(ctx context.Context) ([]wiseBalance, error) {
	var bs []wiseBalance
	return bs, w.do(ctx, http.MethodGet, "/v4/profiles/"+w.ProfileID+"/balances?types=STANDARD", nil, "", &bs)
}

// Balances implements Provider, for reais and the currencies merchants can hold.
func (w *Wise) Balances(ctx context.Context) (map[string]int64, error) {
	bs, err := w.balances(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, b := range bs {
		if b.Currency != assets.Base && !slices.Contains(Currencies, b.Currency) {
			continue
		}
		for _, v := range []json.Number{b.Amount.Value, b.Reserved.Value} {
			if v == "" {
				continue
			}
			n, err := units(v, b.Currency)
			if err != nil {
				return nil, err
			}
			out[b.Currency] += n
		}
	}
	return out, nil
}

// Credits implements Provider: the incoming lines of the currency's balance statement. Its
// conversions are left out: they are the platform's own.
func (w *Wise) Credits(ctx context.Context, currency string, since time.Time) ([]Credit, error) {
	bs, err := w.balances(ctx)
	if err != nil {
		return nil, err
	}
	var balance string
	for _, b := range bs {
		if b.Currency == currency {
			balance = b.ID.String()
		}
	}
	if balance == "" {
		return nil, fmt.Errorf("%w: no %s balance", ErrUnsupported, currency)
	}
	q := url.Values{"currency": {currency}, "intervalStart": {since.UTC().Format(time.RFC3339)}, "intervalEnd": {time.Now().UTC().Format(time.RFC3339)}, "type": {"COMPACT"}}
	var st struct {
		Transactions []struct {
			Type            string `json:"type"`
			Date            string `json:"date"`
			ReferenceNumber string `json:"referenceNumber"`
			Amount          struct {
				Value json.Number `json:"value"`
			} `json:"amount"`
			Details struct {
				Type             string `json:"type"`
				SenderName       string `json:"senderName"`
				PaymentReference string `json:"paymentReference"`
			} `json:"details"`
		} `json:"transactions"`
	}
	if err := w.do(ctx, http.MethodGet, "/v1/profiles/"+w.ProfileID+"/balance-statements/"+balance+"/statement.json?"+q.Encode(), nil, "", &st); err != nil {
		return nil, err
	}
	var out []Credit
	for _, t := range st.Transactions {
		if t.Type != "CREDIT" || t.Details.Type == "CONVERSION" {
			continue
		}
		n, err := units(t.Amount.Value, currency)
		if err != nil {
			return nil, err
		}
		at, _ := time.Parse(time.RFC3339, t.Date)
		// A refund has the reference number of the transfer it returns.
		out = append(out, Credit{ID: t.ReferenceNumber, Number: t.ReferenceNumber[strings.LastIndexByte(t.ReferenceNumber, '-')+1:], Currency: currency,
			Reference: t.Details.PaymentReference, Payer: t.Details.SenderName, Units: n, At: at})
	}
	return out, nil
}

// Pay implements Provider: the recipient, a quote for it, the transfer, then funding from the
// profile's balance. Money moves only with the funding.
func (w *Wise) Pay(ctx context.Context, p Payment) (Paid, error) {
	if err := p.Beneficiary.Validate(p.Currency); err != nil {
		return Paid{}, refused("%w", err)
	}
	b := p.Beneficiary
	details := map[string]any{"legalType": strings.ToUpper(b.Type)}
	typ := "iban"
	switch {
	case p.Currency == "USD":
		typ = "aba"
		details["abartn"], details["accountNumber"], details["accountType"] = b.RoutingNumber, b.AccountNumber, "CHECKING"
	case p.Currency == "GBP" && b.IBAN == "":
		typ = "sort_code"
		details["sortCode"], details["accountNumber"] = b.SortCode, b.AccountNumber
	default:
		details["IBAN"] = strings.ReplaceAll(b.IBAN, " ", "")
		if b.BIC != "" {
			details["BIC"] = b.BIC
		}
	}
	var rcp struct {
		ID json.Number `json:"id"`
	}
	if err := w.do(ctx, http.MethodPost, "/v1/accounts", map[string]any{"currency": p.Currency, "type": typ, "profile": w.ProfileID,
		"accountHolderName": b.Name, "details": details}, "", &rcp); err != nil {
		return Paid{}, refused("%w", err)
	}
	q, err := w.quote(ctx, map[string]any{"sourceCurrency": p.Currency, "targetCurrency": p.Currency, "targetAmount": amount(p.Units, p.Currency),
		"targetAccount": rcp.ID, "payOut": "BANK_TRANSFER"})
	if err != nil {
		return Paid{}, refused("%w", err)
	}
	var tr struct {
		ID json.Number `json:"id"`
	}
	if err := w.do(ctx, http.MethodPost, "/v1/transfers", map[string]any{"targetAccount": rcp.ID, "quoteUuid": q.ID, "customerTransactionId": uuidFor(p.ClientID),
		"details": map[string]any{"reference": p.Reference}}, "", &tr); err != nil {
		return Paid{}, verdict(err)
	}
	if err := w.fund(ctx, tr.ID.String()); err != nil {
		return Paid{}, err
	}
	out := Paid{ID: tr.ID.String(), State: Pending}
	for _, o := range q.Options {
		if o.PayIn == "BALANCE" && o.Fee.Total != "" {
			if out.FeeUnits, err = units(o.Fee.Total, p.Currency); err == nil {
				out.HasFee = true
			}
		}
	}
	return out, nil
}

// fund pays a transfer from the profile's balance. Funding one twice answers 409, and changes
// nothing. A transfer whose funding is refused is canceled, so that nobody funds it later.
func (w *Wise) fund(ctx context.Context, transfer string) error {
	var r struct {
		Status string `json:"status"`
		Code   string `json:"errorCode"`
	}
	err := w.do(ctx, http.MethodPost, "/v3/profiles/"+w.ProfileID+"/transfers/"+transfer+"/payments", map[string]any{"type": "BALANCE"}, "", &r)
	var we *wiseError
	switch {
	case errors.As(err, &we) && we.Status == http.StatusConflict:
		return nil // funded before
	case err != nil:
		return err // it may have been funded
	case r.Status == "REJECTED":
		if err := w.do(ctx, http.MethodPut, "/v1/transfers/"+transfer+"/cancel", nil, "", nil); err != nil {
			return fmt.Errorf("wise: transfer %s was not funded (%s), nor canceled: %w", transfer, r.Code, err)
		}
		return refused("wise: funding transfer %s from the balance was refused: %s", transfer, r.Code)
	case r.Status != "COMPLETED":
		return fmt.Errorf("wise: the funding of transfer %s is %s", transfer, r.Status)
	}
	return nil
}

// FindPayment implements Provider. Wise lists transfers by when they were created, each with the
// platform's ID. One that waits for its money is funded.
func (w *Wise) FindPayment(ctx context.Context, p Payment) (Paid, error) {
	const page = 100
	q := url.Values{"profile": {w.ProfileID}, "limit": {strconv.Itoa(page)},
		"createdDateStart": {p.AskedAt.Add(-10 * time.Minute).UTC().Format(time.RFC3339)}, "createdDateEnd": {p.AskedAt.Add(10 * time.Minute).UTC().Format(time.RFC3339)}}
	for offset := 0; ; offset += page {
		q.Set("offset", strconv.Itoa(offset))
		var ts []struct {
			ID       json.Number `json:"id"`
			Status   string      `json:"status"`
			ClientID string      `json:"customerTransactionId"`
		}
		if err := w.do(ctx, http.MethodGet, "/v1/transfers?"+q.Encode(), nil, "", &ts); err != nil {
			return Paid{}, err
		}
		for _, t := range ts {
			if t.ClientID != uuidFor(p.ClientID) {
				continue
			}
			out := Paid{ID: t.ID.String(), State: Pending, Reason: t.Status}
			switch t.Status {
			case "incoming_payment_waiting":
				if err := w.fund(ctx, out.ID); err != nil {
					return Paid{}, err
				}
			case "incoming_payment_initiated", "processing", "funds_converted", "bounced_back":
			case "outgoing_payment_sent":
				out.State = Sent
			case "cancelled", "funds_refunded":
				out.State = Failed
			default: // charged_back, unknown: a person has to tell
				return Paid{}, fmt.Errorf("wise: transfer %s is %s", out.ID, t.Status)
			}
			return out, nil
		}
		if len(ts) < page {
			return Paid{}, ErrNotFound
		}
	}
}
