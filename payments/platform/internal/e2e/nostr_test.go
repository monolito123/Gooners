package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/internal/receipts"
	"github.com/monolito123/Gooners/payments/platform/internal/relay"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// aRelay is a relay that can be down, or take what it is sent without ever answering.
type aRelay struct {
	relay.Relay
	down, mute atomic.Bool
	url        string
}

func newRelay(t *testing.T) *aRelay {
	r := &aRelay{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case r.down.Load():
			http.Error(w, "down", http.StatusServiceUnavailable)
		case r.mute.Load():
			ws, err := websocket.Accept(w, req, nil)
			for err == nil {
				_, _, err = ws.Read(req.Context())
			}
		default:
			r.ServeHTTP(w, req)
		}
	}))
	t.Cleanup(srv.Close)
	r.url = "ws" + strings.TrimPrefix(srv.URL, "http")
	return r
}

// publishTo has the platform publish to these relays only.
func publishTo(relays ...*aRelay) func(*payments.Deps) {
	return func(d *payments.Deps) {
		d.Publisher = &receipts.Publisher{Timeout: time.Second}
		for _, r := range relays {
			d.Publisher.Relays = append(d.Publisher.Relays, r.url)
		}
	}
}

// read returns what a relay holds for a filter, oldest first, authenticated as key when there is
// one (NIP-42).
func read(t *testing.T, url string, key *nostr.Keys, filter map[string]any) (out []*nostr.Event) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	ws.SetReadLimit(1 << 20)
	send := func(v ...any) { b, _ := json.Marshal(v); _ = ws.Write(ctx, websocket.MessageText, b) }
	for {
		_, b, err := ws.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var f []json.RawMessage
		_ = json.Unmarshal(b, &f)
		switch string(f[0]) {
		case `"AUTH"`:
			if key == nil {
				send("REQ", "r", filter)
				continue
			}
			var challenge string
			_ = json.Unmarshal(f[1], &challenge)
			auth := &nostr.Event{Kind: 22242, CreatedAt: time.Now().Unix(), Tags: [][]string{{"relay", url}, {"challenge", challenge}}}
			_ = auth.Sign(*key, nil)
			send("AUTH", auth)
		case `"OK"`:
			send("REQ", "r", filter)
		case `"EVENT"`:
			var ev nostr.Event
			_ = json.Unmarshal(f[2], &ev)
			out = append(out, &ev)
		case `"EOSE"`:
			slices.Reverse(out)
			return out
		default:
			t.Fatalf("relay: %s", b)
		}
	}
}

// aCopy is a gift wrap and the event in it.
type aCopy struct{ wrap, ev *nostr.Event }

// copies opens every gift wrap a relay holds for key, oldest first, and checks who sealed it.
func (st *stack) copies(url string, key nostr.Keys) (out []aCopy) {
	st.t.Helper()
	for _, w := range read(st.t, url, &key, map[string]any{"kinds": []int{1059}, "#p": []string{key.PubHex}}) {
		ev, seal, err := nostr.Unwrap(w, key)
		if err != nil || seal.PubKey != st.receiptsKey.PubHex {
			st.t.Fatalf("a copy that does not open: %v", err)
		}
		out = append(out, aCopy{w, ev})
	}
	return out
}

// claimKey is the key in the QR code of a sale's receipt.
func (st *stack) claimKey(paymentIntentID string) nostr.Keys {
	st.t.Helper()
	url := str(st.intent(paymentIntentID)["receipt"].(map[string]any)["claim_url"])
	k, err := nostr.KeysFromHex(url[strings.Index(url, "#k=")+3:])
	if err != nil {
		st.t.Fatal(err)
	}
	return k
}

// receipted is every sale that has a receipt.
func (st *stack) receipted() (ids []string) {
	st.t.Helper()
	if err := st.pool.QueryRow(context.Background(), `SELECT COALESCE(array_agg(id ORDER BY id), '{}') FROM payment_intents WHERE receipt_event_id IS NOT NULL`).Scan(&ids); err != nil {
		st.t.Fatal(err)
	}
	return ids
}

// sendNostr is one pass of the job that sends what is due; dueNow makes what waits for a retry due.
func (st *stack) sendNostr() {
	st.t.Helper()
	if err := st.svc.SendNostr(context.Background()); err != nil {
		st.t.Fatal(err)
	}
}

func (st *stack) dueNow() {
	st.t.Helper()
	st.exec(`UPDATE nostr_deliveries SET next_at = now() WHERE delivered_at IS NULL AND abandoned_at IS NULL`)
}

// runNostr runs the job itself until the test ends.
func (st *stack) runNostr() {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { st.svc.RunNostr(ctx) })
	st.t.Cleanup(func() { cancel(); wg.Wait() })
}

func (st *stack) giveRoot(merchant string) nostr.Keys {
	st.t.Helper()
	k, _ := nostr.GenerateKeys()
	st.exec(`UPDATE merchants SET root_pubkey = $2 WHERE id = $1`, merchant, k.PubHex)
	return k
}

type adjustmentNote struct {
	ID              string `json:"adjustment_id"`
	Type            string `json:"type"`
	RefundID        string `json:"refund_id"`
	PaymentIntentID string `json:"payment_intent_id"`
	Reason          string `json:"reason"`
	ProcessedAt     string `json:"processed_at"`
	Amount          struct {
		Value int64 `json:"value"`
	} `json:"amount"`
}

func noteOf(t *testing.T, ev *nostr.Event) (n adjustmentNote) {
	t.Helper()
	if err := json.Unmarshal([]byte(ev.Content), &n); err != nil || ev.Kind != receipts.KindAdjustment {
		t.Fatalf("not an adjustment: %v %+v", err, ev)
	}
	return n
}

// What goes back of a sale is signed for everybody who got its receipt: the customer by the key
// in the QR code and by their own, and the merchant.
func TestSignedAdjustments(t *testing.T) {
	st := newStack(t)
	document := cnpj("112223330001")
	merchant, _, terminal := st.tiered(document, "A")
	owner := st.giveRoot(merchant)
	customer, _ := nostr.GenerateKeys()
	npub, _ := nostr.EncodeNpub(customer.PubHex)
	_, p := st.call("POST", "/v1/payment-intents", map[string]any{"merchant_id": merchant, "amount": 20_000, "channel": "card_present", "receipt": map[string]any{"recipient_npub": npub}}, 201)
	sale := str(p["id"])
	if r := st.tap(sale, terminal, "4111111111111111", visaAID, "credit"); r["status"] != "approved" {
		t.Fatalf("tap: %v", r)
	}
	st.sendNostr()
	_, first := st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": sale, "amount": 5_000, "reason": "requested_by_customer"}, 201)
	st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": sale, "amount": 1_000, "reason": "fraudulent"}, 201)
	st.sendNostr()

	claim := st.claimKey(sale)
	receipt := str(st.intent(sale)["receipt"].(map[string]any)["nostr_event_id"])
	_, signed := st.call("GET", "/v1/payment-intents/"+sale+"/receipt", nil, 200)
	archived := signed["adjustments"].([]any)
	if signed["receipt"].(map[string]any)["id"] != receipt || len(archived) != 2 {
		t.Fatalf("the signed receipt: %v", signed)
	}
	if !strings.Contains(str(signed["receipt"].(map[string]any)["content"]), `"method":{"aid":"A0000000031010","brand":"visa",`) {
		t.Fatalf("the receipt does not say which application of the card was used: %v", signed["receipt"])
	}
	if want := `"merchant":{"cnpj":"11.222.333/0001-` + document[12:] + `","id":"` + merchant + `","name":"Loja"}`; !strings.Contains(str(signed["receipt"].(map[string]any)["content"]), want) {
		t.Fatalf("the receipt does not name the shop as %s: %v", want, signed["receipt"])
	}
	for who, k := range map[string]nostr.Keys{"the QR code's key": claim, "the customer's own key": customer, "the merchant": owner} {
		got := st.copies(st.relayURL, k)
		if len(got) != 3 || got[0].ev.ID != receipt || got[1].ev.ID != archived[0].(map[string]any)["id"] || got[2].ev.ID != archived[1].(map[string]any)["id"] {
			t.Fatalf("%s has %d events", who, len(got))
		}
		// The customer's one-time key and what it opens are forgotten together.
		for _, c := range got {
			if exp := c.wrap.Tag("expiration"); (exp != nil) != (k.PubHex == claim.PubHex) || exp != nil && exp[1] != got[0].wrap.Tag("expiration")[1] {
				t.Fatalf("%s: a copy expires at %v", who, exp)
			}
		}
		if e := got[1].ev.Tag("e"); e[1] != receipt || e[3] != "receipt" || got[1].ev.Tag("merchant")[1] != owner.PubHex {
			t.Fatalf("tags %v", got[1].ev.Tags)
		}
		one, two := noteOf(t, got[1].ev), noteOf(t, got[2].ev)
		if one.Type != "refund" || one.RefundID != first["id"] || one.PaymentIntentID != sale || one.Amount.Value != 5_000 || one.Reason != "requested_by_customer" || one.ID == two.ID {
			t.Fatalf("the first refund's note: %+v", one)
		}
		if two.Amount.Value != 1_000 || two.Reason != "" {
			t.Fatalf("a suspicion of fraud was signed for the customer to read: %+v", two)
		}
	}
	// Nothing is signed or sent twice.
	st.sendNostr()
	if got := st.copies(st.relayURL, claim); len(got) != 3 {
		t.Fatalf("%d copies after another pass", len(got))
	}

	// A sale cancelled the same day, by a merchant whose root key somebody else may have: the
	// customer hears of it, and nobody by that key.
	st.exec(`UPDATE merchants SET payouts_frozen_reason = $2 WHERE id = $1`, merchant, payments.FrozenRootCompromised)
	cancelled := st.sale(merchant, terminal, 3_000)
	st.call("POST", "/v1/payment-intents/"+cancelled+"/cancel", nil, 200)
	st.sendNostr()
	got := st.copies(st.relayURL, st.claimKey(cancelled))
	if len(got) != 2 || noteOf(t, got[1].ev).Type != "reversal" || noteOf(t, got[1].ev).RefundID != "" {
		t.Fatalf("the cancelled sale: %+v", got)
	}
	if n := len(st.copies(st.relayURL, owner)); n != 3 {
		t.Fatalf("a root key reported compromised was sent a sale: %d events", n)
	}

	// Another tenant, or a sale without a receipt, has none to show.
	st.call("GET", "/v1/payment-intents/pi_00000000000000000000000000/receipt", nil, 404)
	_, unpaid := st.call("POST", "/v1/payment-intents", map[string]any{"merchant_id": merchant, "amount": 100, "channel": "card_present"}, 201)
	st.call("GET", "/v1/payment-intents/"+str(unpaid["id"])+"/receipt", nil, 404)
}

// While the signer is down sales go on. Their receipts, and what went back meanwhile, are signed
// once it is back, and one signed days later says when the sale was paid.
func TestLateReceipt(t *testing.T) {
	signer, ck := &outage{}, &clock{}
	st := newStack(t, func(c *payments.Config) { c.Now = ck.now }, func(d *payments.Deps) {
		signer.Author = d.Receipts.Author
		d.Receipts = &receipts.Issuer{Author: signer, ClaimBase: d.Receipts.ClaimBase}
	})
	ctx := context.Background()
	merchant, _, terminal := st.tiered(cnpj("112223330001"), "A")
	early := st.sale(merchant, terminal, 4_000)
	st.sendNostr()

	signer.down.Store(true)
	paid := ck.now()
	late := st.sale(merchant, terminal, 5_000)
	for _, id := range []string{early, late} {
		st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": id, "amount": 1_000}, 201)
	}
	if err := st.svc.SendNostr(ctx); err == nil || !strings.Contains(err.Error(), "the signer is down") {
		t.Fatalf("signed by a signer that is down: %v", err)
	}
	st.exec(`UPDATE adjustments SET occurred_at = occurred_at - interval '6 minutes'`)
	if m := st.metric("goonerspay_receipts_missing"); m != "goonerspay_receipts_missing 1" { // the early sale's refund: the late one has no receipt to name
		t.Fatalf("missing: %q", m)
	}

	ck.advance(73 * time.Hour)
	signer.down.Store(false)
	if n, err := st.svc.IssueMissingReceipts(ctx); err != nil || n != 1 {
		t.Fatalf("missing receipts: %d %v", n, err)
	}
	st.sendNostr()
	got := st.copies(st.relayURL, st.claimKey(late))
	if len(got) != 2 {
		t.Fatalf("the late sale has %d events", len(got))
	}
	var body struct {
		PaidAt string `json:"paid_at"`
	}
	_ = json.Unmarshal([]byte(got[0].ev.Content), &body)
	at, err := time.Parse(time.RFC3339, body.PaidAt)
	if err != nil || at.Sub(paid).Abs() > 5*time.Second || ck.now().Sub(time.Unix(got[0].ev.CreatedAt, 0)).Abs() > 5*time.Second {
		t.Fatalf("paid at %q, signed at %d", body.PaidAt, got[0].ev.CreatedAt)
	}
	if got := st.copies(st.relayURL, st.claimKey(early)); len(got) != 2 || strings.Contains(got[0].ev.Content, "paid_at") {
		t.Fatalf("the early sale: %+v", got)
	}

	// The key in the QR code outlives neither its receipt nor what comes after it.
	ck.advance(90 * 24 * time.Hour)
	st.exec(`UPDATE nostr_deliveries SET expires_at = now() - interval '1 minute' WHERE expires_at IS NOT NULL`)
	st.exec(`INSERT INTO adjustments (id, tenant_id, merchant_id, payment_intent_id, type, subject, amount, occurred_at)
		VALUES ('adj_01JBMQ0A9S8D7F6G5H4J3K2M1N', $1, $2, $3, 'chargeback', 'chargeback:dp_x', 1, now())`, tenant, merchant, early)
	st.exec(`UPDATE nostr_deliveries SET expires_at = $1 WHERE expires_at IS NOT NULL`, ck.now().Add(-time.Minute))
	st.sendNostr()
	if _, signed := st.call("GET", "/v1/payment-intents/"+early+"/receipt", nil, 200); len(signed["adjustments"].([]any)) != 2 {
		t.Fatalf("a chargeback after 90 days: %v", signed)
	}
	if n := len(st.copies(st.relayURL, st.claimKey(early))); n != 2 {
		t.Fatalf("the expired key has %d events", n)
	}
}

// A relay that is down gets what was signed meanwhile. What waited too long is given up, and sent
// again when an operator asks.
func TestRelayOutage(t *testing.T) {
	r := newRelay(t)
	st := newStack(t, publishTo(r))
	ctx := context.Background()
	merchant, _, terminal := st.tiered(cnpj("112223330001"), "A")

	r.down.Store(true)
	sale := st.sale(merchant, terminal, 1_990)
	claim := st.claimKey(sale)
	st.sendNostr()
	delivery := func() (attempts int, wrapID, lastError string, waiting bool) {
		t.Helper()
		if err := st.pool.QueryRow(ctx, `SELECT d.attempts, d.wrap_id, COALESCE(d.last_error, ''), d.wrap IS NOT NULL FROM nostr_deliveries d JOIN nostr_events e ON e.id = d.event_id
			WHERE e.payment_intent_id = $1`, sale).Scan(&attempts, &wrapID, &lastError, &waiting); err != nil {
			t.Fatal(err)
		}
		return
	}
	n, wrap, why, waiting := delivery()
	if n != 1 || !waiting || !strings.Contains(why, "0 of 1 relays took it") {
		t.Fatalf("after a failure: %d attempts, %q", n, why)
	}
	st.sendNostr() // not due yet
	if n, _, _, _ := delivery(); n != 1 {
		t.Fatalf("tried again at once: %d attempts", n)
	}
	st.exec(`UPDATE nostr_deliveries SET queued_at = now() - interval '2 minutes'`)
	if m := st.metric("goonerspay_nostr_late"); m != `goonerspay_nostr_late{relays="platform"} 1` {
		t.Fatalf("late: %q", m)
	}

	// Back: two processes send at once, and each copy is sent by one of them.
	r.down.Store(false)
	others := []string{st.sale(merchant, terminal, 1_100), st.sale(merchant, terminal, 1_200), st.sale(merchant, terminal, 1_300)}
	st.dueNow()
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if err := st.svc.SendNostr(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for _, id := range append(others, sale) {
		if got := st.copies(r.url, st.claimKey(id)); len(got) != 1 {
			t.Fatalf("%s has %d copies", id, len(got))
		}
	}
	if n, id, why, waiting := delivery(); n != 2 || waiting || why != "" || id != wrap || r.Claimed(wrap).IsZero() {
		t.Fatalf("after it was back: %d attempts, wrap %s then %s, %q", n, wrap, id, why)
	}

	// Three days down.
	r.down.Store(true)
	lost := st.sale(merchant, terminal, 2_990)
	st.sendNostr()
	st.exec(`UPDATE nostr_deliveries SET queued_at = now() - interval '73 hours' WHERE delivered_at IS NULL`)
	st.dueNow()
	st.sendNostr()
	if m := st.metric("goonerspay_nostr_abandoned"); m != `goonerspay_nostr_abandoned{relays="platform"} 1` {
		t.Fatalf("abandoned: %q", m)
	}
	r.down.Store(false)
	st.dueNow()
	st.sendNostr()
	if got := st.copies(r.url, st.claimKey(lost)); len(got) != 0 {
		t.Fatalf("sent after it was given up: %d", len(got))
	}
	since, until := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	for reason, period := range map[string][2]time.Time{"": {since, until}, "disk lost": {until, since}} {
		if _, err := st.svc.Republish(ctx, period[0], period[1], 0, reason, "ops:ana"); err == nil {
			t.Fatalf("republished %v for %q", period, reason)
		}
	}
	if n, err := st.svc.Republish(ctx, since, until, receipts.KindAdjustment, "disk lost", "ops:ana"); err != nil || n != 0 {
		t.Fatalf("no adjustment was signed: %d %v", n, err)
	}
	if n, err := st.svc.Republish(ctx, since, until, 0, "disk lost", "ops:ana"); err != nil || n != 5 {
		t.Fatalf("republish: %d %v", n, err)
	}
	st.sendNostr()
	if got := st.copies(r.url, st.claimKey(lost)); len(got) != 1 {
		t.Fatalf("the lost receipt: %d copies", len(got))
	}
	// A relay that had it now has two wraps of the same receipt.
	if got := st.copies(r.url, claim); len(got) != 2 || got[0].ev.ID != got[1].ev.ID || got[0].wrap.ID == got[1].wrap.ID {
		t.Fatalf("the republished receipt: %+v", got)
	}
	var audited int
	_ = st.pool.QueryRow(ctx, `SELECT count(*) FROM ops_audit WHERE action = 'nostr.republished' AND actor = 'ops:ana'`).Scan(&audited)
	if audited != 2 {
		t.Fatalf("%d audit entries", audited)
	}

	// Who got what is forgotten after a year; what was signed is not.
	if n, err := st.svc.PurgeNostrDeliveries(ctx, time.Now().AddDate(0, 14, 0)); err != nil || n != 5 {
		t.Fatalf("purge: %d %v", n, err)
	}
	st.call("GET", "/v1/payment-intents/"+sale+"/receipt", nil, 200)
}

// Copies that can never arrive are given up at once and do not keep the others waiting.
func TestHopelessCopies(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	merchant, _, terminal := st.tiered(cnpj("112223330001"), "A")
	owner := st.giveRoot(merchant)
	earlier, _ := nostr.GenerateKeys()
	for name, x := range map[string]struct {
		by   nostr.Keys
		size int
		why  string
	}{
		"a statement larger than relays take": {st.receiptsKey, 50_000, "larger than relays take"},
		"one that cannot even be encrypted":   {st.receiptsKey, 70_000, "larger than relays take"},
		"signed by an earlier key":            {earlier, 10, "an earlier receipts key signed it"},
	} {
		ev := &nostr.Event{Kind: 7713, CreatedAt: time.Now().Unix(), Tags: [][]string{}, Content: strings.Repeat("x", x.size)}
		if err := ev.Sign(x.by, nil); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(ev)
		st.exec(`INSERT INTO nostr_events (id, kind, tenant_id, merchant_id, event) VALUES ($1, 7713, $2, $3, $4)`, ev.ID, tenant, merchant, raw)
		st.exec(`INSERT INTO nostr_deliveries (event_id, tenant_id, role, recipient, relays) VALUES ($1, $2, 'merchant', $3, '{}')`, ev.ID, tenant, owner.PubHex)
		sale := st.sale(merchant, terminal, 1_000+int64(x.size))
		st.sendNostr()
		var why string
		var abandoned bool
		if err := st.pool.QueryRow(ctx, `SELECT last_error, abandoned_at IS NOT NULL FROM nostr_deliveries WHERE event_id = $1`, ev.ID).Scan(&why, &abandoned); err != nil || !abandoned || !strings.Contains(why, x.why) {
			t.Fatalf("%s: abandoned %v, %q, %v", name, abandoned, why, err)
		}
		if got := st.copies(st.relayURL, st.claimKey(sale)); len(got) != 1 {
			t.Fatalf("%s: the sale's receipt did not arrive", name)
		}
	}
}

// The daily root also goes to relays somebody else runs, and nothing else does. One of those that
// hangs does not hold up a receipt.
func TestRootMirrors(t *testing.T) {
	own, mirror, hung := newRelay(t), newRelay(t), newRelay(t)
	hung.mute.Store(true)
	st := newStack(t, publishTo(own), func(c *payments.Config) { c.RootMirrors = []string{mirror.url, hung.url} })
	ctx := context.Background()
	p, root := enrolledPhone(t, st)
	st.runNostr()
	eventually := func(what string, within time.Duration, ok func() bool) {
		t.Helper()
		for start := time.Now(); !ok(); time.Sleep(5 * time.Millisecond) {
			if time.Since(start) > within {
				t.Fatalf("%s did not arrive in %s", what, within)
			}
		}
	}
	arrives := func(sale string, within time.Duration) {
		t.Helper()
		k := st.claimKey(sale)
		eventually("the receipt", within, func() bool { return len(st.copies(own.url, k)) == 1 })
	}
	arrives(st.sale(p.merchant, p.terminal, 5_000), 2*time.Second)

	day, err := st.svc.CloseDay(ctx, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	roots := map[string]any{"kinds": []int{7715}}
	for _, url := range []string{own.url, mirror.url} {
		eventually("the root", 3*time.Second, func() bool {
			evs := read(t, url, nil, roots)
			return len(evs) == 1 && evs[0].ID == day.Event.ID
		})
	}
	if evs := read(t, mirror.url, nil, map[string]any{}); len(evs) != 1 {
		t.Fatalf("the public relay has %d events", len(evs))
	}
	// The statement is for the owner and for the merchant's phones.
	for who, k := range map[string]nostr.Keys{"the owner": root, "the phone": p.device} {
		eventually(who+"'s statement", 3*time.Second, func() bool {
			return slices.ContainsFunc(st.copies(own.url, k), func(c aCopy) bool { return c.ev.Kind == 7713 })
		})
	}
	// While the hung relay is being waited for, a sale's receipt arrives at once.
	st.dueNow()
	time.Sleep(50 * time.Millisecond)
	arrives(st.sale(p.merchant, p.terminal, 6_000), 800*time.Millisecond)
	eventually("the record of what arrived", time.Second, func() bool {
		var late []string
		if err := st.pool.QueryRow(ctx, `SELECT array_agg(r) FROM nostr_deliveries, unnest(CASE WHEN relays = '{}' THEN '{own}' ELSE relays END) r WHERE delivered_at IS NULL`).Scan(&late); err != nil {
			t.Fatal(err)
		}
		return slices.Equal(late, []string{hung.url})
	})
}
