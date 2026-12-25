// Package fx moves money across currencies and borders through a regulated partner: rates,
// conversions between the platform's balances, the account details where merchants are paid
// from abroad, the credits that arrive there, and payments to banks abroad (docs/09). Wise
// speaks the Wise Platform API; Memory is a provider in memory for the sandbox and tests.
package fx

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/assets"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
)

// Conversion exchanges FromUnits of From for To at the provider.
type Conversion struct {
	ClientID  string // idempotency: the same ClientID and quote convert once
	From, To  string
	FromUnits int64

	QuoteID  string // from Quote
	QuotedAt time.Time
	Again    bool // an earlier Convert had no answer
}

// Converted is what a conversion produced.
type Converted struct {
	ID      string
	ToUnits int64
	Rate    string
}

// Details are where others pay into the platform's account in a currency; Reference tells
// the merchant's money apart and must go with every payment.
type Details struct {
	Currency      string `json:"currency"`
	Holder        string `json:"holder"`
	Bank          string `json:"bank"`
	IBAN          string `json:"iban,omitempty"`
	BIC           string `json:"bic,omitempty"`
	AccountNumber string `json:"account_number,omitempty"`
	RoutingNumber string `json:"routing_number,omitempty"` // ABA (USD)
	SortCode      string `json:"sort_code,omitempty"`      // GBP
	Reference     string `json:"reference"`
}

// Beneficiary is a bank account abroad.
type Beneficiary struct {
	Name          string `json:"name"`
	Type          string `json:"type"` // private or business
	Country       string `json:"country"`
	IBAN          string `json:"iban,omitempty"`
	BIC           string `json:"bic,omitempty"`
	AccountNumber string `json:"account_number,omitempty"`
	RoutingNumber string `json:"routing_number,omitempty"`
	SortCode      string `json:"sort_code,omitempty"`
}

// Payment sends Units of Currency to a beneficiary.
type Payment struct {
	ClientID    string
	Currency    string
	Units       int64
	Beneficiary Beneficiary
	Reference   string
	AskedAt     time.Time // for FindPayment: when it was asked for
}

// What has become of a payment.
const (
	Pending = "pending" // the provider has it, and the money has not left it yet
	Sent    = "sent"    // paid out to the beneficiary's bank
	Failed  = "failed"  // canceled or returned: the money is back in the platform's balance
)

// Paid is what a provider says about a payment.
type Paid struct {
	ID, State, Reason string
	// FeeUnits is what the provider charged for it, when it says so (HasFee).
	FeeUnits int64
	HasFee   bool
}

// Credit is money that arrived in the platform's account abroad.
type Credit struct {
	ID, Currency, Reference, Payer string
	Units                          int64
	At                             time.Time
	// Number is the provider's own for the transfer. A payment that comes back has the ID it was
	// paid with (Paid.ID).
	Number string
}

// Provider is the FX and international-accounts partner.
type Provider interface {
	Name() string
	// Rate is the mid-market price of one whole from in to, a decimal string.
	Rate(ctx context.Context, from, to string) (string, error)
	// Quote prices a conversion. Nothing moves, and its ID must be kept before Convert: without
	// an answer, only the same quote can be asked about again.
	Quote(ctx context.Context, c Conversion) (id string, err error)
	// Convert carries a quote out. ErrRefused means that nothing was converted and nothing will
	// be. After any other error it may have been: asking again, with the same ClientID and quote
	// and with Again set, converts nothing more and gives the answer.
	Convert(ctx context.Context, c Conversion) (Converted, error)
	AccountDetails(ctx context.Context, currency, reference string) (Details, error)
	// Credits lists what arrived since, but not what a conversion brought.
	Credits(ctx context.Context, currency string, since time.Time) ([]Credit, error)
	// Pay asks for a payment. ErrRefused means that nothing left and nothing will. After any
	// other error it may have: FindPayment tells.
	Pay(ctx context.Context, p Payment) (Paid, error)
	// FindPayment is what became of a payment asked for before. It goes on with one that stopped
	// halfway. ErrNotFound is one the provider has never seen, final only from LostAfter on: a
	// request on its way can still arrive.
	FindPayment(ctx context.Context, p Payment) (Paid, error)
	// Balances is what the platform's account holds, reserved amounts included, per currency.
	Balances(ctx context.Context) (map[string]int64, error)
}

var (
	// ErrUnsupported is a currency or a beneficiary format the provider does not serve.
	ErrUnsupported = errors.New("fx: not supported")
	// ErrRefused is a conversion or a payment the provider did not carry out and will not.
	ErrRefused = errors.New("fx: refused")
	// ErrNotFound is a payment the provider has no record of.
	ErrNotFound = errors.New("fx: the provider has no record of it")
)

// LostAfter is how long after asking a provider without an answer a missing record means that
// the request never arrived.
const LostAfter = 2 * time.Minute

func refused(format string, args ...any) error {
	return fmt.Errorf("%w: %w", ErrRefused, fmt.Errorf(format, args...))
}

// Currencies are the foreign currencies merchants can hold.
var Currencies = []string{"USD", "EUR", "GBP"}

// Reference is the payment reference that routes money from abroad to a merchant: short,
// alphanumeric, the same every time.
func Reference(merchantID string) string {
	h := sha256.Sum256([]byte("goonerspay/v1/fx-reference:" + merchantID))
	return "GP" + strings.ToUpper(hex.EncodeToString(h[:5]))
}

// ---------------------------------------------------------------- validation

// ValidIBAN checks an IBAN's length and ISO 13616 mod-97 check digits.
func ValidIBAN(iban string) bool {
	s := strings.ToUpper(strings.ReplaceAll(iban, " ", ""))
	if len(s) < 15 || len(s) > 34 {
		return false
	}
	r := s[4:] + s[:4]
	n := new(big.Int)
	var b strings.Builder
	for _, c := range r {
		switch {
		case c >= '0' && c <= '9':
			b.WriteRune(c)
		case c >= 'A' && c <= 'Z':
			fmt.Fprintf(&b, "%d", c-'A'+10)
		default:
			return false
		}
	}
	n.SetString(b.String(), 10)
	return new(big.Int).Mod(n, big.NewInt(97)).Int64() == 1
}

// ValidABA checks a US routing number's 3-7-1 checksum.
func ValidABA(rtn string) bool {
	if len(rtn) != 9 {
		return false
	}
	w := []int{3, 7, 1, 3, 7, 1, 3, 7, 1}
	sum := 0
	for i, c := range rtn {
		if c < '0' || c > '9' {
			return false
		}
		sum += int(c-'0') * w[i]
	}
	return sum%10 == 0
}

// Validate checks that a beneficiary can be paid in currency: an IBAN (and BIC) for EUR, an
// ABA routing and account number for USD, a sort code and account number or an IBAN for GBP.
func (b Beneficiary) Validate(currency string) error {
	if strings.TrimSpace(b.Name) == "" || len(b.Country) != 2 {
		return errors.New("fx: the beneficiary needs a name and a two-letter country")
	}
	if b.Type != "private" && b.Type != "business" {
		return errors.New("fx: the beneficiary type is private or business")
	}
	switch currency {
	case "EUR":
		if !ValidIBAN(b.IBAN) {
			return errors.New("fx: a valid IBAN is required for euros")
		}
	case "USD":
		if !ValidABA(b.RoutingNumber) || len(b.AccountNumber) < 4 || len(b.AccountNumber) > 17 {
			return errors.New("fx: a valid ABA routing number and account number are required for dollars")
		}
	case "GBP":
		if !ValidIBAN(b.IBAN) && (len(b.SortCode) != 6 || len(b.AccountNumber) != 8) {
			return errors.New("fx: a sort code and 8-digit account number, or an IBAN, are required for pounds")
		}
	default:
		return fmt.Errorf("%w: %s", ErrUnsupported, currency)
	}
	return nil
}

// ---------------------------------------------------------------- memory provider

// Memory is a provider in memory: mid rates set by the operator, conversions at mid, fixed
// account details, credits the sandbox simulates, payments recorded.
type Memory struct {
	Now       func() time.Time
	mu        sync.Mutex
	rates     map[string]string // "USD/BRL"
	converted map[string]Converted
	credits   []Credit
	paid      map[string]Paid
	payments  map[string]Payment
	refused   map[string]bool // conversions and payments it refused, by client ID
	next      []Trouble       // what goes wrong with the next requests
	held      map[string]int64
}

// NewMemory returns a provider with the sandbox's reference rates.
func NewMemory() *Memory {
	return &Memory{Now: time.Now, converted: map[string]Converted{}, paid: map[string]Paid{}, payments: map[string]Payment{}, refused: map[string]bool{}, held: map[string]int64{},
		rates: map[string]string{"USD/BRL": "5.40", "EUR/BRL": "5.85", "GBP/BRL": "6.85"}}
}

// Trouble is what goes wrong with a conversion or a payment.
type Trouble string

// The troubles a real provider gives.
const (
	None       Trouble = ""
	LoseAnswer Trouble = "lose_answer" // it is carried out, and the answer never comes
	LoseAsking Trouble = "lose_asking" // it never arrives
	Refuse     Trouble = "refuse"
	Hold       Trouble = "hold" // a payment takes its time: see Decide
)

// Next sets what goes wrong with the next conversions and payments, in order.
func (m *Memory) Next(ts ...Trouble) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.next = append(m.next, ts...)
}

func (m *Memory) trouble() Trouble {
	if len(m.next) == 0 {
		return None
	}
	t := m.next[0]
	m.next = m.next[1:]
	return t
}

var errNoAnswer = errors.New("sandbox: no answer")

// SetRate sets a currency's mid rate in reais.
func (m *Memory) SetRate(currency, brl string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rates[currency+"/BRL"] = brl
}

// Name implements Provider.
func (m *Memory) Name() string { return "memfx" }

// Rate implements Provider, crossing through reais when neither side is BRL.
func (m *Memory) Rate(_ context.Context, from, to string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inBRL := func(c string) (*big.Rat, bool) {
		if c == "BRL" {
			return big.NewRat(1, 1), true
		}
		r, ok := new(big.Rat).SetString(m.rates[c+"/BRL"])
		return r, ok && m.rates[c+"/BRL"] != ""
	}
	f, ok1 := inBRL(from)
	t, ok2 := inBRL(to)
	if !ok1 || !ok2 {
		return "", fmt.Errorf("%w: %s/%s", ErrUnsupported, from, to)
	}
	return new(big.Rat).Quo(f, t).FloatString(10), nil
}

// Quote implements Provider.
func (m *Memory) Quote(ctx context.Context, c Conversion) (string, error) {
	if _, err := m.Rate(ctx, c.From, c.To); err != nil {
		return "", err
	}
	return ids.New("fxq"), nil
}

// Convert implements Provider, at mid.
func (m *Memory) Convert(ctx context.Context, c Conversion) (Converted, error) {
	rate, err := m.Rate(ctx, c.From, c.To)
	if err != nil {
		return Converted{}, refused("%w", err)
	}
	from, err1 := assets.Get(c.From)
	to, err2 := assets.Get(c.To)
	if err1 != nil || err2 != nil {
		return Converted{}, refused("%w: %s/%s", ErrUnsupported, c.From, c.To)
	}
	n, err := assets.Convert(c.FromUnits, from, to, rate)
	if err != nil {
		return Converted{}, refused("%w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.converted[c.ClientID]; ok {
		return v, nil
	}
	if m.refused[c.ClientID] {
		return Converted{}, refused("sandbox: the conversion was refused")
	}
	trouble := m.trouble()
	switch trouble {
	case LoseAsking:
		return Converted{}, errNoAnswer
	case Refuse:
		m.refused[c.ClientID] = true
		return Converted{}, refused("sandbox: the conversion was refused")
	}
	v := Converted{ID: ids.New("fxc"), ToUnits: n, Rate: rate}
	m.converted[c.ClientID] = v
	m.held[c.From] -= c.FromUnits
	m.held[c.To] += n
	if trouble == LoseAnswer {
		return Converted{}, errNoAnswer
	}
	return v, nil
}

// AccountDetails implements Provider.
func (m *Memory) AccountDetails(_ context.Context, currency, reference string) (Details, error) {
	d := Details{Currency: currency, Holder: "goonerspay (sandbox)", Reference: reference}
	switch currency {
	case "USD":
		d.Bank, d.RoutingNumber, d.AccountNumber = "Sandbox Bank NA", "026009593", "8310004421"
	case "EUR":
		d.Bank, d.IBAN, d.BIC = "Sandbox Bank SA", "BE68539007547034", "SANDBEBB"
	case "GBP":
		d.Bank, d.SortCode, d.AccountNumber = "Sandbox Bank Ltd", "040075", "31926819"
	default:
		return Details{}, fmt.Errorf("%w: %s", ErrUnsupported, currency)
	}
	return d, nil
}

// SimulateCredit records money arriving from abroad (the sandbox's "a client paid you").
func (m *Memory) SimulateCredit(currency, reference, payer string, units int64) Credit {
	id := ids.New("fxin")
	c := Credit{ID: id, Number: id, Currency: currency, Reference: reference, Payer: payer, Units: units, At: m.Now()}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.arrive(c)
	return c
}

func (m *Memory) arrive(c Credit) {
	m.credits = append(m.credits, c)
	m.held[c.Currency] += c.Units
}

// Credits implements Provider.
func (m *Memory) Credits(_ context.Context, currency string, since time.Time) ([]Credit, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Credit
	for _, c := range m.credits {
		if c.Currency == currency && !c.At.Before(since) {
			out = append(out, c)
		}
	}
	return out, nil
}

// Pay implements Provider. The sandbox pays at once, for nothing.
func (m *Memory) Pay(_ context.Context, p Payment) (Paid, error) {
	if err := p.Beneficiary.Validate(p.Currency); err != nil {
		return Paid{}, refused("%w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if x, ok := m.paid[p.ClientID]; ok {
		return x, nil
	}
	x := Paid{ID: ids.New("fxout"), State: Sent, HasFee: true}
	trouble := m.trouble()
	switch trouble {
	case LoseAsking:
		return Paid{}, errNoAnswer
	case Refuse:
		m.refused[p.ClientID] = true
		return Paid{}, refused("sandbox: the payment was refused")
	case Hold:
		x.State = Pending
	}
	m.paid[p.ClientID], m.payments[p.ClientID] = x, p
	m.held[p.Currency] -= p.Units
	if trouble == LoseAnswer {
		return Paid{}, errNoAnswer
	}
	return x, nil
}

// FindPayment implements Provider.
func (m *Memory) FindPayment(_ context.Context, p Payment) (Paid, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if x, ok := m.paid[p.ClientID]; ok {
		return x, nil
	}
	if m.refused[p.ClientID] {
		return Paid{}, refused("sandbox: the payment was refused")
	}
	return Paid{}, ErrNotFound
}

// Decide ends a payment on hold, or returns one that was sent (Failed).
func (m *Memory) Decide(clientID, state string, feeUnits int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	x, p := m.paid[clientID], m.payments[clientID]
	m.held[p.Currency] -= feeUnits - x.FeeUnits
	if state == Failed && x.State != Failed {
		x.Reason = "returned by the beneficiary's bank"
		m.arrive(Credit{ID: "TRANSFER-" + x.ID, Number: x.ID, Currency: p.Currency, Payer: p.Beneficiary.Name, Units: p.Units, At: m.Now()})
	}
	x.State, x.FeeUnits = state, feeUnits
	m.paid[clientID] = x
}

// Fund adds to what the provider holds, as a deposit by treasury would.
func (m *Memory) Fund(code string, units int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.held[code] += units
}

// Balances implements Provider.
func (m *Memory) Balances(context.Context) (map[string]int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return maps.Clone(m.held), nil
}
