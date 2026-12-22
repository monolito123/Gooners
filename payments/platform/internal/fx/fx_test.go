package fx

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var ctx = context.Background()

func TestValidation(t *testing.T) {
	for iban, ok := range map[string]bool{"BE68 5390 0754 7034": true, "GB82WEST12345698765432": true, "GB82WEST12345698765433": false, "XX00": false} {
		if ValidIBAN(iban) != ok {
			t.Errorf("IBAN %s", iban)
		}
	}
	for rtn, ok := range map[string]bool{"026009593": true, "021000021": true, "026009594": false, "12345": false} {
		if ValidABA(rtn) != ok {
			t.Errorf("ABA %s", rtn)
		}
	}
	us := Beneficiary{Name: "Acme Inc", Type: "business", Country: "US", RoutingNumber: "026009593", AccountNumber: "12345678"}
	if err := us.Validate("USD"); err != nil {
		t.Fatal(err)
	}
	if err := us.Validate("EUR"); err == nil {
		t.Fatal("euros need an IBAN")
	}
	if err := (Beneficiary{Name: "x", Type: "other", Country: "US"}).Validate("USD"); err == nil {
		t.Fatal("type")
	}
	first, again := Reference("mer_1"), Reference("mer_1") // the same merchant always gets the same reference
	if first != again || first == Reference("mer_2") || len(first) != 12 {
		t.Fatal("reference")
	}
}

func TestMemory(t *testing.T) {
	m := NewMemory()
	if r, err := m.Rate(ctx, "USD", "BRL"); err != nil || !strings.HasPrefix(r, "5.4") {
		t.Fatalf("rate %s %v", r, err)
	}
	if r, _ := m.Rate(ctx, "EUR", "USD"); !strings.HasPrefix(r, "1.083") {
		t.Fatalf("cross rate %s", r)
	}
	quote := Conversion{ClientID: "c1", From: "BRL", To: "USD", FromUnits: 540_00}
	if id, err := m.Quote(ctx, quote); err != nil || id == "" {
		t.Fatalf("quote %s %v", id, err)
	}
	c, err := m.Convert(ctx, quote)
	if err != nil || c.ToUnits != 100_00 {
		t.Fatalf("convert %+v %v", c, err)
	}
	if again, _ := m.Convert(ctx, quote); again != c {
		t.Fatal("idempotent")
	}
	d, err := m.AccountDetails(ctx, "EUR", "GPABC")
	if err != nil || !ValidIBAN(d.IBAN) || d.Reference != "GPABC" {
		t.Fatalf("details %+v %v", d, err)
	}
	m.SimulateCredit("USD", "GPABC", "Client LLC", 250_00)
	if cs, _ := m.Credits(ctx, "USD", time.Now().Add(-time.Minute)); len(cs) != 1 || cs[0].Units != 250_00 {
		t.Fatalf("credits %+v", cs)
	}
	m.Fund("BRL", 1_000_00)
	if b, err := m.Balances(ctx); err != nil || b["BRL"] != 460_00 || b["USD"] != 350_00 {
		t.Fatalf("balances %v %v", b, err)
	}
	if _, err := m.Pay(ctx, Payment{ClientID: "p", Currency: "USD", Units: 1, Beneficiary: Beneficiary{Name: "x", Type: "private", Country: "US", RoutingNumber: "1"}}); !errors.Is(err, ErrRefused) {
		t.Fatalf("a bad routing number is refused before anything moves: %v", err)
	}
}

// What goes wrong at a real provider, on demand.
func TestMemoryTroubles(t *testing.T) {
	m := NewMemory()
	c := Conversion{From: "BRL", To: "USD", FromUnits: 540_00}
	p := Payment{Currency: "USD", Units: 1, Beneficiary: acme}
	for _, x := range []struct {
		trouble   Trouble
		id        string
		converted bool // when asked again
		refused   bool
	}{{LoseAnswer, "a", true, false}, {LoseAsking, "b", true, false}, {Refuse, "c", false, true}} {
		c.ClientID, p.ClientID = x.id, x.id
		m.Next(x.trouble, x.trouble)
		if _, err := m.Convert(ctx, c); err == nil || errors.Is(err, ErrRefused) != x.refused {
			t.Errorf("%s: %v", x.trouble, err)
		}
		if _, err := m.Pay(ctx, p); err == nil || errors.Is(err, ErrRefused) != x.refused {
			t.Errorf("%s: %v", x.trouble, err)
		}
		if got, err := m.Convert(ctx, c); (err == nil) != x.converted || x.converted && got.ToUnits != 100_00 {
			t.Errorf("%s, asked again: %+v %v", x.trouble, got, err)
		}
		got, err := m.FindPayment(ctx, p)
		want := map[Trouble]error{LoseAsking: ErrNotFound, Refuse: ErrRefused}[x.trouble]
		if !errors.Is(err, want) || err == nil && got.State != Sent {
			t.Errorf("%s, looked for: %+v %v", x.trouble, got, err)
		}
	}
	p.ClientID = "d"
	m.Next(Hold)
	if x, err := m.Pay(ctx, p); err != nil || x.State != Pending {
		t.Fatalf("on its way: %+v %v", x, err)
	}
	m.Decide("d", Failed, 0)
	x, err := m.FindPayment(ctx, p)
	if err != nil || x.State != Failed || x.Reason == "" {
		t.Fatalf("returned: %+v %v", x, err)
	}
	if cs, _ := m.Credits(ctx, "USD", time.Now().Add(-time.Minute)); len(cs) != 1 || cs[0].Number != x.ID || cs[0].Units != 1 {
		t.Fatalf("what came back is a credit with the payment's number: %+v", cs)
	}
}

var acme = Beneficiary{Name: "Acme Inc", Type: "business", Country: "US", RoutingNumber: "026009593", AccountNumber: "12345678"}

// fakeWise answers each call as a test says, and keeps the calls. It checks the token, and the IDs
// that conversions and transfers go by.
type fakeWise struct {
	mu      sync.Mutex
	calls   []string
	answers map[string]string // by "METHOD path": a body, "!409" and the like for a status, "lost" for none
}

func (f *fakeWise) set(call, answer string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[call] = answer
}

// asked is the calls since the last time.
func (f *fakeWise) asked() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := strings.Join(f.calls, ",")
	f.calls = nil
	return out
}

func (f *fakeWise) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer tok" {
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"errors":[{"code":"unauthorized","message":"bad token"}]}`))
		return
	}
	call := r.Method + " " + r.URL.Path
	f.calls = append(f.calls, call)
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	ok := true
	switch call {
	case "POST /v2/profiles/42/balance-movements":
		ok = r.Header.Get("X-idempotence-uuid") == uuidFor("cv_1") && body["quoteId"] == "q-1"
	case "POST /v1/accounts":
		ok = body["type"] == "aba"
	case "POST /v1/transfers":
		ok = body["customerTransactionId"] == uuidFor("ip_1") && body["quoteUuid"] == "q-1"
	case "GET /v1/transfers":
		q := r.URL.Query()
		ok = q.Get("profile") == "42" && q.Get("createdDateStart") != "" && q.Get("createdDateEnd") != ""
		if q.Get("offset") != "0" {
			call += " " + q.Get("offset")
		}
	}
	a, known := f.answers[call]
	switch {
	case !ok || !known:
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"errors":[{"code":"test","message":"unexpected ` + call + `"}]}`))
	case a == "lost":
		conn, _, _ := w.(http.Hijacker).Hijack()
		_ = conn.Close()
	case strings.HasPrefix(a, "!"):
		status, _ := strconv.Atoi(a[1:])
		w.WriteHeader(status)
	default:
		_, _ = w.Write([]byte(a))
	}
}

const (
	callQuote    = "POST /v3/profiles/42/quotes"
	callConvert  = "POST /v2/profiles/42/balance-movements"
	callAccount  = "POST /v1/accounts"
	callTransfer = "POST /v1/transfers"
	callFund     = "POST /v3/profiles/42/transfers/888/payments"
	callCancel   = "PUT /v1/transfers/888/cancel"
	callList     = "GET /v1/transfers"
)

func newFakeWise(t *testing.T) (*Wise, *fakeWise) {
	f := &fakeWise{answers: map[string]string{
		"GET /v1/rates": `[{"rate":5.4123,"source":"USD","target":"BRL"}]`,
		callQuote:       `{"id":"q-1","rate":0.18476,"paymentOptions":[{"payIn":"BANK_TRANSFER","fee":{"total":9}},{"payIn":"BALANCE","fee":{"transferwise":1.13,"total":1.13}}]}`,
		callConvert:     `{"id":77,"state":"COMPLETED","rate":0.18476,"targetAmount":{"value":99.77,"currency":"USD"}}`,
		"GET /v1/profiles/42/account-details": `[{"currency":{"code":"USD"},"receiveOptions":[{"type":"LOCAL","details":[{"type":"ACCOUNT_HOLDER","body":"goonerspay Ltda"},
			{"type":"ACCOUNT_NUMBER","body":"8310004421"},{"type":"ROUTING_NUMBER","body":"026073150"},{"type":"BANK_NAME_AND_ADDRESS","body":"Community Federal Savings Bank"}]}]}]`,
		"GET /v4/profiles/42/balances": `[{"id":9,"currency":"USD","amount":{"value":1200.10,"currency":"USD"},"reservedAmount":{"value":20.9,"currency":"USD"}},
			{"id":10,"currency":"BRL","amount":{"value":0.07}},{"id":11,"currency":"NZD","amount":{"value":5}}]`,
		"GET /v1/profiles/42/balance-statements/9/statement.json": `{"transactions":[{"type":"CREDIT","date":"2026-10-30T12:00:00Z","referenceNumber":"TRANSFER-1","amount":{"value":250.5,"currency":"USD"},
			"details":{"type":"DEPOSIT","senderName":"Client LLC","paymentReference":"GPABC"}},{"type":"CREDIT","referenceNumber":"BALANCE-7","amount":{"value":99.77},"details":{"type":"CONVERSION"}},
			{"type":"DEBIT","amount":{"value":-1}}]}`,
		callAccount:  `{"id":555}`,
		callTransfer: `{"id":888}`,
		callFund:     `{"status":"COMPLETED"}`,
		callCancel:   `{"id":888,"status":"cancelled"}`,
	}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return &Wise{BaseURL: srv.URL, Token: "tok", ProfileID: "42"}, f
}

func TestWise(t *testing.T) {
	w, _ := newFakeWise(t)
	if r, err := w.Rate(ctx, "USD", "BRL"); err != nil || r != "5.4123" {
		t.Fatalf("rate %s %v", r, err)
	}
	if d, err := w.AccountDetails(ctx, "USD", "GPABC"); err != nil || d.RoutingNumber != "026073150" || d.Holder != "goonerspay Ltda" {
		t.Fatalf("details %+v %v", d, err)
	}
	if cs, err := w.Credits(ctx, "USD", time.Now().Add(-time.Hour)); err != nil || len(cs) != 1 || cs[0].Units != 250_50 || cs[0].Reference != "GPABC" || cs[0].ID != "TRANSFER-1" || cs[0].Number != "1" {
		t.Fatalf("credits, without the platform's own conversion: %+v %v", cs, err)
	}
	if b, err := w.Balances(ctx); err != nil || len(b) != 2 || b["USD"] != 1_221_00 || b["BRL"] != 7 {
		t.Fatalf("balances %v %v", b, err)
	}
	if _, err := (&Wise{BaseURL: w.BaseURL, Token: "bad", ProfileID: "42"}).Rate(ctx, "USD", "BRL"); err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("bad token: %v", err)
	}
}

func TestWiseConversions(t *testing.T) {
	w, f := newFakeWise(t)
	c := Conversion{ClientID: "cv_1", From: "BRL", To: "USD", FromUnits: 540_00, QuotedAt: time.Now()}
	var err error
	if c.QuoteID, err = w.Quote(ctx, c); err != nil || c.QuoteID != "q-1" {
		t.Fatalf("quote %s %v", c.QuoteID, err)
	}
	if got, err := w.Convert(ctx, c); err != nil || got != (Converted{ID: "77", ToUnits: 99_77, Rate: "0.18476"}) {
		t.Fatalf("convert %+v %v", got, err)
	}
	for _, x := range []struct {
		answer               string
		again, late, refused bool
	}{
		{answer: "!422", refused: true}, {answer: "!429", refused: true}, {answer: "!403", refused: true},
		{answer: "!409"}, {answer: "!408"}, {answer: "!500"}, {answer: "lost"}, {answer: `{"id":77,"state":"PENDING"}`},
		{answer: `{"id":77,"state":"CANCELLED"}`, refused: true}, {answer: `{"id":77,"state":"REVERSED"}`, refused: true},
		// Asked again, only a refusal of the conversion itself, while the quote holds, is one.
		{answer: "!422", again: true, refused: true}, {answer: "!429", again: true}, {answer: "!403", again: true}, {answer: "!422", again: true, late: true},
		{answer: `{"id":77,"state":"CANCELLED"}`, again: true, late: true, refused: true},
	} {
		f.set(callConvert, x.answer)
		c.Again, c.QuotedAt = x.again, time.Now()
		if x.late {
			c.QuotedAt = time.Now().Add(-26 * time.Minute)
		}
		if _, err := w.Convert(ctx, c); err == nil || errors.Is(err, ErrRefused) != x.refused {
			t.Errorf("%+v: %v", x, err)
		}
	}
	if _, err := (&Wise{BaseURL: "http://127.0.0.1:1"}).Convert(ctx, Conversion{}); !errors.Is(err, ErrRefused) {
		t.Fatalf("no connection: it was never asked for: %v", err)
	}
}

func TestWisePayments(t *testing.T) {
	w, f := newFakeWise(t)
	p := Payment{ClientID: "ip_1", Currency: "USD", Units: 100_00, Reference: "Invoice 7", Beneficiary: acme, AskedAt: time.Now()}
	got, err := w.Pay(ctx, p)
	if err != nil || got != (Paid{ID: "888", State: Pending, FeeUnits: 1_13, HasFee: true}) {
		t.Fatalf("pay %+v %v", got, err)
	}
	if calls := f.asked(); calls != strings.Join([]string{callAccount, callQuote, callTransfer, callFund}, ",") {
		t.Fatalf("calls %v", calls)
	}
	for _, x := range []struct {
		call, answer string
		refused      bool
		last         string
	}{
		{callAccount, "lost", true, callAccount}, {callQuote, "!500", true, callQuote}, // money moves only with the funding
		{callTransfer, "!422", true, callTransfer}, {callTransfer, "lost", false, callTransfer},
		{callFund, "lost", false, callFund}, {callFund, "!500", false, callFund}, {callFund, `{"status":"PENDING"}`, false, callFund},
		{callFund, `{"status":"REJECTED","errorCode":"balance.insufficient-funds"}`, true, callCancel},
	} {
		w, f := newFakeWise(t)
		f.set(x.call, x.answer)
		_, err := w.Pay(ctx, p)
		if calls := f.asked(); err == nil || errors.Is(err, ErrRefused) != x.refused || !strings.HasSuffix(calls, x.last) {
			t.Errorf("%s %s: %v, after %s", x.call, x.answer, err, calls)
		}
	}
	// Neither funded nor canceled: somebody could still fund it.
	f.set(callFund, `{"status":"REJECTED","errorCode":"balance.insufficient-funds"}`)
	f.set(callCancel, "!500")
	if _, err := w.Pay(ctx, p); err == nil || errors.Is(err, ErrRefused) {
		t.Fatalf("not canceled: %v", err)
	}

	// What became of one: Wise lists transfers with the platform's ID.
	w, f = newFakeWise(t)
	row := func(id, status string) string {
		return `{"id":888,"status":"` + status + `","customerTransactionId":"` + uuidFor(id) + `"}`
	}
	for status, state := range map[string]string{"incoming_payment_initiated": Pending, "processing": Pending, "funds_converted": Pending, "bounced_back": Pending,
		"outgoing_payment_sent": Sent, "cancelled": Failed, "funds_refunded": Failed} {
		f.set(callList, "["+row("another", "outgoing_payment_sent")+","+row("ip_1", status)+"]")
		if got, err := w.FindPayment(ctx, p); err != nil || got != (Paid{ID: "888", State: state, Reason: status}) {
			t.Errorf("%s: %+v %v", status, got, err)
		}
	}
	f.set(callList, "["+row("ip_1", "charged_back")+"]")
	if _, err := w.FindPayment(ctx, p); err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrRefused) {
		t.Fatalf("a person has to tell: %v", err)
	}
	// On the second page, and waiting for its money: it is funded.
	f.set(callList, "["+strings.TrimSuffix(strings.Repeat(row("another", "processing")+",", 100), ",")+"]")
	f.set(callList+" 100", "["+row("ip_1", "incoming_payment_waiting")+"]")
	f.asked()
	for _, answer := range []string{`{"status":"COMPLETED"}`, "!409"} { // 409: it was funded meanwhile
		f.set(callFund, answer)
		if got, err := w.FindPayment(ctx, p); err != nil || got.State != Pending || got.ID != "888" {
			t.Fatalf("funded: %+v %v", got, err)
		}
	}
	if calls := f.asked(); calls != strings.Join([]string{callList, callList, callFund, callList, callList, callFund}, ",") {
		t.Fatalf("calls %v", calls)
	}
	f.set(callFund, `{"status":"REJECTED","errorCode":"balance.insufficient-funds"}`)
	if _, err := w.FindPayment(ctx, p); !errors.Is(err, ErrRefused) || !strings.HasSuffix(f.asked(), callCancel) {
		t.Fatalf("refused and canceled: %v", err)
	}
	f.set(callList+" 100", "[]")
	if _, err := w.FindPayment(ctx, p); !errors.Is(err, ErrNotFound) {
		t.Fatalf("never received: %v", err)
	}
	f.set(callList, "!500")
	if _, err := w.FindPayment(ctx, p); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("a lookup that fails says nothing: %v", err)
	}
}
