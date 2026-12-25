package authswitch_test

import (
	"context"
	"crypto/des"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/dialects"
	"github.com/monolito123/Gooners/payments/platform/internal/authswitch"
	"github.com/monolito123/Gooners/payments/platform/internal/scheme"
	"github.com/monolito123/Gooners/payments/platform/internal/schemesim"
	"github.com/monolito123/Gooners/payments/platform/pkg/iso8583"
	"github.com/monolito123/Gooners/payments/platform/pkg/pinblock"
)

type pans map[string]string

func (p pans) RevealPAN(_ context.Context, ref string) (string, error) {
	if v, ok := p[ref]; ok {
		return v, nil
	}
	return "", errors.New("unknown ref")
}

type env struct {
	sim   *schemesim.Sim
	store *authswitch.MemStore
	sw    *authswitch.Switch
	route *authswitch.Route
}

func newEnv(t *testing.T) *env {
	t.Helper()
	codec := iso8583.NewCodec(dialects.MustLoad(dialects.Generic))
	sim := schemesim.New(codec)
	sim.LateDelay = 300 * time.Millisecond
	addr, err := sim.Listen("127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); sim.Close() })
	sess := scheme.NewSession(scheme.Config{Name: "sponsor-a", Addr: addr, Codec: codec, SignOn: true, AcquirerID: "12345678"})
	pool := scheme.NewPool("sponsor", sess)
	go pool.Run(ctx)
	wctx, wc := context.WithTimeout(ctx, 3*time.Second)
	defer wc()
	if err := pool.WaitReady(wctx); err != nil {
		t.Fatal(err)
	}
	route := &authswitch.Route{Name: "sponsor", Pool: pool, Codec: codec, AcquirerID: "12345678", ApprovalPrior: 0.9}
	store := authswitch.NewMemStore()
	sw := authswitch.New([]*authswitch.Route{route}, store, pans{"vault:1": "4111111111111111"},
		authswitch.Config{CardPresentTimeout: 400 * time.Millisecond, ReversalTimeout: 400 * time.Millisecond})
	return &env{sim, store, sw, route}
}

var seq atomic.Int64

func request(amount int64) authswitch.Request {
	n := seq.Add(1)
	return authswitch.Request{
		AuthID: fmt.Sprintf("auth_%d", n), TenantID: "ten_1", Kind: authswitch.Purchase, Amount: amount,
		CurrencyNumeric: "986", Channel: "card_present", TerminalID: "TP000418", TerminalSTAN: fmt.Sprintf("%06d", n),
		TerminalLocal: time.Date(2026, 10, 29, 14, 42, 8, 0, time.FixedZone("BRT", -3*3600)),
		Card: authswitch.Card{PAN: "4111111111111111", PANRef: "vault:1", Expiry: "2911", EntryMode: "071", Funding: "credit", Brand: "visa",
			EMVHex: "9F2608A1B2C3D4E5F607089F2701809F3704C0FFEE119F360200429A032610299C0100"},
		Merchant: authswitch.Merchant{SchemeMID: "000000004127731", MCC: "5812", Name: "Café Aurora", City: "São Paulo", Country: "BR"},
	}
}

func TestApprovedAuthorization(t *testing.T) {
	e := newEnv(t)
	res, err := e.sw.Authorize(context.Background(), request(12990))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Approved || res.Status != authswitch.StatusApproved || len(res.AuthCode) != 6 || len(res.RRN) != 12 {
		t.Fatalf("unexpected result %+v", res)
	}
	sent := e.sim.ReceivedMTI("0100")
	m := sent[len(sent)-1]
	checks := map[int]string{3: "003000", 4: "000000012990", 18: "5812", 19: "076", 22: "071", 25: "00", 32: "12345678", 41: "TP000418", 49: "986",
		43: "CAFE AURORA              SAO PAULO    BR"}
	for n, want := range checks {
		if m.Get(n) != want {
			t.Errorf("DE%d = %q, want %q", n, m.Get(n), want)
		}
	}
	if m.Get(12) != "144208" || m.Get(13) != "1029" {
		t.Errorf("local time/date %s %s", m.Get(12), m.Get(13))
	}
	if res.IssuerEMVHex == "" || res.NetworkTxnID == "" {
		t.Error("issuer EMV data and network transaction ID expected on approval")
	}
}

func TestDeclinesAreClassified(t *testing.T) {
	e := newEnv(t)
	for cents, want := range map[int64]string{51: "insufficient_funds", 5: "do_not_honor", 54: "expired_card", 91: "issuer_unavailable", 65: "authentication_required"} {
		res, err := e.sw.Authorize(context.Background(), request(12900+cents))
		if err != nil {
			t.Fatal(err)
		}
		if res.Approved || res.Decline.Code != want {
			t.Errorf("cents %02d: %+v", cents, res.Decline)
		}
	}
}

func TestTimeoutQueuesReversalAndSAFDeliversIt(t *testing.T) {
	e := newEnv(t)
	res, err := e.sw.Authorize(context.Background(), request(12998))
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != authswitch.StatusTimedOut || res.Approved {
		t.Fatalf("want timed_out, got %+v", res)
	}
	q := e.store.Reversals()
	if len(q) != 1 || q[0].Done {
		t.Fatalf("reversal not queued: %+v", q)
	}
	e.sw.ProcessReversals(context.Background())
	q = e.store.Reversals()
	if !q[0].Done {
		t.Fatalf("reversal not delivered: %+v", q[0])
	}
	revs := e.sim.ReceivedMTI("0400")
	if len(revs) != 1 {
		t.Fatalf("host saw %d reversals", len(revs))
	}
	de90 := revs[0].Get(90)
	if len(de90) != 42 || de90[:4] != "0100" || de90[4:10] != res.NetworkSTAN {
		t.Fatalf("DE90 %q does not reference the original (STAN %s)", de90, res.NetworkSTAN)
	}
	if revs[0].Get(2) != "4111111111111111" {
		t.Fatal("reversal must carry the PAN revealed from the vault")
	}
}

func TestIdempotentReplay(t *testing.T) {
	e := newEnv(t)
	req := request(4500)
	first, err := e.sw.Authorize(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	again := req
	again.AuthID = "auth_retry"
	second, err := e.sw.Authorize(context.Background(), again)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Replayed || second.AuthID != first.AuthID || second.AuthCode != first.AuthCode {
		t.Fatalf("replay mismatch: %+v vs %+v", second, first)
	}
	if n := len(e.sim.ReceivedMTI("0100")); n != 1 {
		t.Fatalf("host received %d authorizations for one terminal STAN", n)
	}
}

// The stored result answers only the same request: another amount, payment or card under
// the same terminal STAN is refused, never approved by replay.
func TestSTANReuseWithAnotherRequestIsRefused(t *testing.T) {
	e := newEnv(t)
	req := request(4500)
	if _, err := e.sw.Authorize(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*authswitch.Request){
		"amount":         func(r *authswitch.Request) { r.Amount = 99999 },
		"payment intent": func(r *authswitch.Request) { r.PaymentIntentID = "pi_other" },
		"card":           func(r *authswitch.Request) { r.Card.PANRef = "pm_card_other" },
		"kind":           func(r *authswitch.Request) { r.Kind = authswitch.Refund },
	} {
		other := req
		other.AuthID = "auth_" + strings.ReplaceAll(name, " ", "_")
		change(&other)
		if res, err := e.sw.Authorize(context.Background(), other); !errors.Is(err, authswitch.ErrSTANReused) || res.Approved {
			t.Errorf("%s changed under the same STAN: %+v %v", name, res, err)
		}
	}
	if n := len(e.sim.ReceivedMTI("0100")); n != 1 {
		t.Fatalf("host received %d authorizations", n)
	}
}

func TestPartialAndFullReversal(t *testing.T) {
	e := newEnv(t)
	res, _ := e.sw.Authorize(context.Background(), request(10000))
	part, err := e.sw.Reverse(context.Background(), res.AuthID, 2500, "tip_adjust")
	if err != nil || part.Status != authswitch.StatusPartiallyRev {
		t.Fatalf("partial: %+v %v", part, err)
	}
	revs := e.sim.ReceivedMTI("0400")
	if de95 := revs[0].Get(95); de95[:12] != "000000007500" {
		t.Fatalf("DE95 should carry the remaining amount 75.00: %q", de95)
	}
	full, err := e.sw.Reverse(context.Background(), res.AuthID, 0, "void")
	if err != nil || full.Status != authswitch.StatusReversed {
		t.Fatalf("full: %+v %v", full, err)
	}
	if _, err := e.sw.Reverse(context.Background(), res.AuthID, 0, "again"); !errors.Is(err, authswitch.ErrAlreadyReversed) {
		t.Fatal("reversing a reversed authorization must fail")
	}
}

func TestCascadeWhenFirstRouteDown(t *testing.T) {
	e := newEnv(t)
	codec := e.route.Codec
	down := &authswitch.Route{Name: "direct-down", Codec: codec, ApprovalPrior: 0.99,
		Pool: scheme.NewPool("direct-down", scheme.NewSession(scheme.Config{Name: "x", Addr: "127.0.0.1:1", Codec: codec}))}
	sw := authswitch.New([]*authswitch.Route{down, e.route}, authswitch.NewMemStore(), nil, authswitch.Config{})
	res, err := sw.Authorize(context.Background(), request(2000))
	if err != nil || !res.Approved || res.Route != "sponsor" {
		t.Fatalf("expected the sponsor route to approve: %+v %v", res, err)
	}
}

// A test sale goes through the site it names, healthy or not, and is undone at once.
func TestTry(t *testing.T) {
	e := newEnv(t)
	other := newEnv(t)
	e.route.Name, other.route.Name = "tested", "better"
	other.route.ApprovalPrior = 0.99 // every customer goes there
	sw := authswitch.New([]*authswitch.Route{other.route, e.route}, e.store, pans{"vault:1": "4111111111111111"},
		authswitch.Config{CardPresentTimeout: 400 * time.Millisecond, ReversalTimeout: 400 * time.Millisecond})
	ctx := t.Context()
	seen := func() string {
		return fmt.Sprintf("%d/%d %d/%d", len(e.sim.ReceivedMTI("0100")), len(e.sim.ReceivedMTI("0400")), len(other.sim.ReceivedMTI("0100")), len(other.sim.ReceivedMTI("0400")))
	}

	good := request(100)
	sale, undone, err := sw.Try(ctx, "tested", "sponsor-a", good)
	if err != nil || !sale.Approved || sale.Route != "tested" || undone.Status != authswitch.StatusReversed {
		t.Fatalf("%+v, then %+v: %v", sale, undone, err)
	}
	if rec, err := e.store.Get(ctx, good.AuthID); err != nil || rec.Status != authswitch.StatusReversed || rec.ReversedAmount != 100 {
		t.Fatalf("%+v %v", rec, err)
	}
	if got := seen(); got != "1/1 0/0" {
		t.Fatalf("the hosts saw %s", got)
	}
	if sale.Waited <= 0 || sale.Waited > 400*time.Millisecond {
		t.Errorf("waited %s for the host", sale.Waited)
	}

	// The same one again is not made again.
	if sale, undone, err = sw.Try(ctx, "tested", "sponsor-a", good); err != nil || !sale.Replayed || undone.Status != "" || seen() != "1/1 0/0" {
		t.Errorf("%+v, then %+v: %v; the hosts saw %s", sale, undone, err, seen())
	}
	// Declined, or only a question whether the card is good: there is nothing to undo.
	if sale, undone, err = sw.Try(ctx, "tested", "sponsor-a", request(151)); err != nil || sale.ResponseCode != "51" || undone.Status != "" {
		t.Errorf("%+v, then %+v: %v", sale, undone, err)
	}
	ask := request(0)
	ask.Kind = authswitch.Verification
	if sale, undone, err = sw.Try(ctx, "tested", "sponsor-a", ask); err != nil || !sale.Approved || undone.Status != "" || seen() != "3/1 0/0" {
		t.Errorf("%+v, then %+v: %v; the hosts saw %s", sale, undone, err, seen())
	}
	// No answer: it is reversed like any other sale.
	if sale, undone, err = sw.Try(ctx, "tested", "sponsor-a", request(198)); err != nil || sale.Status != authswitch.StatusTimedOut || undone.Status != "" || sale.Waited < 400*time.Millisecond {
		t.Errorf("%+v, then %+v: %v", sale, undone, err)
	}
	if q := e.store.Reversals(); len(q) != 1 || q[0].Done {
		t.Errorf("queued: %+v", q)
	}
	// Nowhere to send it: it goes nowhere else.
	for _, to := range [][2]string{{"tested", "sponsor-b"}, {"no such route", "sponsor-a"}} {
		if sale, undone, err = sw.Try(ctx, to[0], to[1], request(100)); err != nil || sale.Status != authswitch.StatusError || sale.ResponseCode != "" || undone.Status != "" {
			t.Errorf("%v: %+v, then %+v: %v", to, sale, undone, err)
		}
	}
	// A route customers are kept from is tested all the same: that is how one sees it work again.
	for range 60 {
		if _, err := e.route.Pool.Exchange(ctx, late(), time.Millisecond); err == nil {
			t.Fatal("answered")
		}
	}
	if e.route.Pool.Healthy() {
		t.Fatal("the route is healthy")
	}
	if sale, undone, err = sw.Try(ctx, "tested", "sponsor-a", request(100)); err != nil || !sale.Approved || undone.Status != authswitch.StatusReversed {
		t.Errorf("%+v, then %+v: %v", sale, undone, err)
	}
	// And customers never notice: theirs goes where it always went.
	if res, err := sw.Authorize(ctx, request(100)); err != nil || res.Route != "better" {
		t.Errorf("%+v %v", res, err)
	}
	if len(other.sim.ReceivedMTI("0400")) != 0 {
		t.Error("the other host was asked to undo something")
	}
}

// late is a message nothing answers.
func late() *iso8583.Message {
	return iso8583.NewMessage("0100").Set(2, "4111111111111111").Set(3, "003000").Set(4, "000000012998").Set(7, time.Now().UTC().Format("0102150405")).
		Set(11, fmt.Sprintf("%06d", 500_000+seq.Add(1))).Set(37, "630217004211").Set(41, "TP000418").Set(42, "000000004127731").Set(49, "986")
}

func TestValidation(t *testing.T) {
	e := newEnv(t)
	bad := request(100)
	bad.Merchant.MCC = ""
	if _, err := e.sw.Authorize(context.Background(), bad); err == nil {
		t.Fatal("missing MCC accepted")
	}
}

// The worked example of docs/01-acquiring-engine.md §6.3.
func TestRankMatchesSpecExample(t *testing.T) {
	r := authswitch.Request{Amount: 20000, MDRCents: 638, InterchangeCents: 320, Card: authswitch.Card{Brand: "visa"}}
	routes := []*authswitch.Route{
		{Name: "R2 sponsor PAN", ApprovalPrior: 0.91, Fees: authswitch.Fees{BasisPoints: 35, PerAttemptCents: 5}},
		{Name: "R1b direct PAN", ApprovalPrior: 0.90, Fees: authswitch.Fees{BasisPoints: 10, PerAttemptCents: 3}},
		{Name: "R1a direct token", ApprovalPrior: 0.93, Fees: authswitch.Fees{BasisPoints: 10, PerAttemptCents: 3, TokenFeeCents: 2}},
	}
	got := authswitch.Rank(routes, r)
	want := []struct {
		name string
		e    float64
	}{{"R1a direct token", 272.28}, {"R1b direct PAN", 265.20}, {"R2 sponsor PAN", 220.68}}
	for i, w := range want {
		if got[i].Route.Name != w.name || math.Abs(got[i].ExpectedMargin-w.e) > 1e-9 {
			t.Errorf("rank %d: got %s %.4f, want %s %.2f", i, got[i].Route.Name, got[i].ExpectedMargin, w.name, w.e)
		}
	}
}

func TestMerchantAdvice(t *testing.T) {
	d, _ := authswitch.Classify("51")
	if authswitch.MerchantAdvice(d, "03").Retry != authswitch.RetryNever {
		t.Fatal("MAC 03 must forbid retries")
	}
	if got := authswitch.MerchantAdvice(d, "21"); got.Code != "stop_recurring" {
		t.Fatal("MAC 21 must cancel the mandate")
	}
	pin, _ := authswitch.Classify("65")
	if authswitch.MerchantAdvice(pin, "02").Retry != authswitch.RetryStepUp {
		t.Fatal("\"retry later\" turned the issuer's request for the PIN into a decline")
	}
	if authswitch.MerchantAdvice(pin, "03").Retry != authswitch.RetryNever {
		t.Fatal("MAC 03 must forbid even a step-up")
	}
}

func TestRRNFormat(t *testing.T) {
	if got := authswitch.RRN(time.Date(2026, 10, 29, 17, 0, 0, 0, time.UTC), "004211"); got != "630217004211" {
		t.Fatalf("RRN %s", got)
	}
}

// With the network's PIN key, the simulated issuer checks DE 52: the test PIN approves even an
// authorization its script answers "PIN required"; another PIN, or a block for another card,
// is an incorrect PIN.
func TestOnlinePINIsChecked(t *testing.T) {
	e := newEnv(t)
	key, _ := hex.DecodeString("C1D0F8FB4958670DBA40AB1F3752EF0D")
	e.sim.PINKey = key
	underKey := func(pin, pan string) string {
		blk, err := pinblock.Format0(pin, pan)
		if err != nil {
			t.Fatal(err)
		}
		c, _ := des.NewTripleDESCipher(append(append([]byte{}, key...), key[:8]...))
		out := make([]byte, 8)
		c.Encrypt(out, blk)
		return strings.ToUpper(hex.EncodeToString(out))
	}
	for _, c := range []struct {
		name   string
		cents  int64
		pin    string
		forPAN string
		want   string
	}{
		{"the issuer asked for the PIN and it came", 65, "1234", "4111111111111111", ""},
		{"a sale with the right PIN", 0, "1234", "4111111111111111", ""},
		{"a wrong PIN", 0, "4321", "4111111111111111", "incorrect_pin"},
		{"another card's block", 0, "1234", "5555555555554444", "incorrect_pin"},
		{"no PIN where the issuer wants one", 65, "", "", "authentication_required"},
		{"the script's own decline wins", 51, "1234", "4111111111111111", "insufficient_funds"},
	} {
		r := request(4200 + c.cents)
		if c.pin != "" {
			r.Card.PINBlockHex = underKey(c.pin, c.forPAN)
		}
		res, err := e.sw.Authorize(context.Background(), r)
		if err != nil {
			t.Fatal(err)
		}
		if got := res.Decline.Code; res.Approved != (c.want == "") || (c.want != "" && got != c.want) {
			t.Errorf("%s: approved=%v decline=%q", c.name, res.Approved, got)
		}
	}
	sent := e.sim.ReceivedMTI("0100")
	if len(sent) == 0 || !sent[0].Has(52) || len(sent[0].Get(52)) != 16 {
		t.Fatalf("DE 52 on the wire: %v", sent)
	}
}

// Two processes may decide the same authorization, one of them taken for dead: the first outcome
// stays, and an authorization left open ends, reversed when the network may have approved it.
func storesAgree(t *testing.T, e *env, store authswitch.Store, sw *authswitch.Switch, tenant string) {
	t.Helper()
	ctx := context.Background()
	begin := func(status authswitch.Status) string {
		t.Helper()
		r := request(5000)
		rec := &authswitch.Record{AuthID: r.AuthID, TenantID: tenant, Kind: r.Kind, TerminalID: r.TerminalID, TerminalSTAN: r.TerminalSTAN, LocalDate: "20261029", Amount: r.Amount,
			CurrencyNumeric: r.CurrencyNumeric, ProcessingCode: "003000", EntryMode: "071", PANRef: "vault:1", MerchantMID: r.Merchant.SchemeMID, MCC: r.Merchant.MCC, Status: authswitch.StatusReceived}
		if existing, err := store.Begin(ctx, rec); err != nil || existing != nil {
			t.Fatalf("begin: %+v %v", existing, err)
		}
		if status == authswitch.StatusSent {
			if err := store.MarkSent(ctx, r.AuthID, "sponsor", "000123", "430200000123", "1029174208"); err != nil {
				t.Fatal(err)
			}
		}
		return r.AuthID
	}
	statusOf := func(id string) authswitch.Status {
		t.Helper()
		rec, err := store.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return rec.Status
	}
	rv := func(id string) authswitch.Reversal {
		return authswitch.Reversal{AuthID: id, Route: "sponsor", Reason: "timeout", NetworkSTAN: "000124", DE7: "1029174218", NextAt: time.Now().Add(time.Hour), CreatedAt: time.Now()}
	}

	// An answer that comes after the authorization was closed changes nothing, and the other way round.
	late := begin(authswitch.StatusSent)
	if err := store.TimeOut(ctx, late, rv(late)); err != nil {
		t.Fatal(err)
	}
	if err := store.Complete(ctx, late, authswitch.StatusApproved, "00", "123456", ""); !errors.Is(err, authswitch.ErrNotFound) || statusOf(late) != authswitch.StatusTimedOut {
		t.Fatalf("an answer after the timeout: %v, %s", err, statusOf(late))
	}
	answered := begin(authswitch.StatusSent)
	if err := store.Complete(ctx, answered, authswitch.StatusApproved, "00", "123456", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.TimeOut(ctx, answered, rv(answered)); !errors.Is(err, authswitch.ErrNotFound) || statusOf(answered) != authswitch.StatusApproved {
		t.Fatalf("a timeout after the answer: %v, %s", err, statusOf(answered))
	}
	if due, err := store.DueReversals(ctx, time.Now().Add(2*time.Hour), 10); err != nil || len(due) != 1 || due[0].AuthID != late {
		t.Fatalf("queued reversals: %+v %v", due, err)
	}

	// What a stopped process left: never sent, and sent without an answer.
	unsent, sent := begin(authswitch.StatusReceived), begin(authswitch.StatusSent)
	if _, err := sw.Outcome(ctx, sent); !errors.Is(err, authswitch.ErrInFlight) {
		t.Fatalf("the outcome of an open authorization: %v", err)
	}
	if n, err := sw.FinishInterrupted(ctx, time.Hour); err != nil || n != 0 {
		t.Fatalf("closed %d that may still be running: %v", n, err)
	}
	if n, err := sw.FinishInterrupted(ctx, 0); err != nil || n != 2 {
		t.Fatalf("closed %d, want 2: %v", n, err)
	}
	if statusOf(unsent) != authswitch.StatusError || statusOf(sent) != authswitch.StatusTimedOut {
		t.Fatalf("left open: %s and %s", statusOf(unsent), statusOf(sent))
	}
	if n, err := sw.FinishInterrupted(ctx, 0); err != nil || n != 0 {
		t.Fatalf("closed %d twice: %v", n, err)
	}
	before := len(e.sim.ReceivedMTI("0400"))
	sw.ProcessReversals(ctx)
	if n := len(e.sim.ReceivedMTI("0400")) - before; n != 1 {
		t.Fatalf("%d reversals sent, want one, for the authorization the network saw", n)
	}

	// The outcome asked for later is the one that was stored.
	for id, want := range map[string]bool{answered: true, late: false, unsent: false} {
		if res, err := sw.Outcome(ctx, id); err != nil || res.Approved != want || !res.Replayed {
			t.Fatalf("outcome of %s: %+v %v", id, res, err)
		}
	}
	if _, err := sw.Outcome(ctx, "auth_never"); !errors.Is(err, authswitch.ErrNotFound) {
		t.Fatalf("an authorization nobody asked for: %v", err)
	}
	if err := store.EnqueueReversal(ctx, rv("auth_never")); !errors.Is(err, authswitch.ErrNotFound) {
		t.Fatalf("a reversal of an unknown authorization: %v", err)
	}
	if err := store.EnqueueReversal(ctx, rv(answered)); err != nil || statusOf(answered) != authswitch.StatusReversalPending {
		t.Fatalf("a queued reversal: %v, %s", err, statusOf(answered))
	}

	// Given up, no authorization can be an approval any more, whatever became of it.
	complete := func(id string, status authswitch.Status) error {
		return store.Complete(ctx, id, status, "00", "123456", "")
	}
	declined, approved := begin(authswitch.StatusSent), begin(authswitch.StatusSent)
	if err := errors.Join(complete(declined, authswitch.StatusDeclined), complete(approved, authswitch.StatusApproved)); err != nil {
		t.Fatal(err)
	}
	unsent, sent = begin(authswitch.StatusReceived), begin(authswitch.StatusSent)
	before = len(e.sim.ReceivedMTI("0400"))
	for _, c := range []struct {
		id   string
		want authswitch.Status
	}{{unsent, authswitch.StatusError}, {sent, authswitch.StatusTimedOut}, {approved, authswitch.StatusReversed}, {declined, authswitch.StatusDeclined}, {answered, authswitch.StatusReversalPending}} {
		for range 2 { // the second time there is nothing left to do
			if err := sw.GiveUp(ctx, c.id, "processing_error"); err != nil || statusOf(c.id) != c.want {
				t.Fatalf("given up: %v, %s, want %s", err, statusOf(c.id), c.want)
			}
		}
		if err := complete(c.id, authswitch.StatusApproved); !errors.Is(err, authswitch.ErrNotFound) || statusOf(c.id) != c.want {
			t.Fatalf("an answer to what was given up: %v, %s", err, statusOf(c.id))
		}
	}
	if n := len(e.sim.ReceivedMTI("0400")) - before; n != 1 {
		t.Fatalf("%d reversals sent, want the approved one's", n)
	}
	if due, err := store.DueReversals(ctx, time.Now().Add(time.Minute), 10); err != nil || len(due) != 1 || due[0].AuthID != sent || due[0].Reason != "processing_error" {
		t.Fatalf("queued reversals: %+v %v", due, err)
	}
	if err := sw.GiveUp(ctx, "auth_never", "processing_error"); !errors.Is(err, authswitch.ErrNotFound) {
		t.Fatalf("an authorization nobody asked for: %v", err)
	}
}

func TestInterruptedAuthorizationsEnd(t *testing.T) {
	e := newEnv(t)
	storesAgree(t, e, e.store, e.sw, "ten_1")
}

// raced is a store where something happens to an authorization just after it was read, before its
// reader acts.
type raced struct {
	authswitch.Store
	meanwhile func(rec *authswitch.Record) error
}

func (s *raced) Get(ctx context.Context, id string) (*authswitch.Record, error) {
	rec, err := s.Store.Get(ctx, id)
	if err == nil {
		err = s.meanwhile(rec)
	}
	return rec, err
}

// An approval that is written down while the sale is being given up is reversed too, and one that
// another replica reverses meanwhile is not reversed twice.
func TestApprovedWhileGivenUp(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	store := &raced{Store: e.store, meanwhile: func(rec *authswitch.Record) error {
		if rec.Status != authswitch.StatusSent {
			return nil
		}
		return e.store.Complete(ctx, rec.AuthID, authswitch.StatusApproved, "00", "123456", "")
	}}
	sw := authswitch.New([]*authswitch.Route{e.route}, store, pans{"vault:1": "4111111111111111"}, authswitch.Config{})
	begin := func() string {
		t.Helper()
		r := request(5000)
		if existing, err := e.store.Begin(ctx, &authswitch.Record{AuthID: r.AuthID, TenantID: "ten_1", Kind: r.Kind, TerminalID: r.TerminalID, TerminalSTAN: r.TerminalSTAN, LocalDate: "20261029",
			Amount: r.Amount, CurrencyNumeric: r.CurrencyNumeric, ProcessingCode: "003000", EntryMode: "071", PANRef: "vault:1", MerchantMID: r.Merchant.SchemeMID, MCC: r.Merchant.MCC, Status: authswitch.StatusReceived}); err != nil || existing != nil {
			t.Fatalf("begin: %+v %v", existing, err)
		}
		if err := e.store.MarkSent(ctx, r.AuthID, "sponsor", "000123", "430200000123", "1029174208"); err != nil {
			t.Fatal(err)
		}
		return r.AuthID
	}
	giveUp := func(id string, reversals int) {
		t.Helper()
		if err := sw.GiveUp(ctx, id, "processing_error"); err != nil {
			t.Fatal(err)
		}
		if rec, err := e.store.Get(ctx, id); err != nil || rec.Status != authswitch.StatusReversed || len(e.sim.ReceivedMTI("0400")) != reversals {
			t.Fatalf("%+v %v, %d reversals", rec, err, len(e.sim.ReceivedMTI("0400")))
		}
	}
	giveUp(begin(), 1)

	id := begin()
	if err := e.store.Complete(ctx, id, authswitch.StatusApproved, "00", "123456", ""); err != nil {
		t.Fatal(err)
	}
	store.meanwhile = func(rec *authswitch.Record) error {
		if rec.Status != authswitch.StatusApproved {
			return nil
		}
		return e.store.AddReversed(ctx, id, rec.Amount, authswitch.StatusReversed)
	}
	giveUp(id, 1)
}
