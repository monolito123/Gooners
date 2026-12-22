package receipts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// fakeRelay accepts EVENT frames, verifies signatures and answers OK (NIP-01). A mute one reads
// them and never answers.
type fakeRelay struct {
	mu     sync.Mutex
	stored map[string]*nostr.Event
	mute   bool
}

func (f *fakeRelay) has(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stored[id] != nil
}

func (f *fakeRelay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.Close(websocket.StatusNormalClosure, "")
	for {
		_, data, err := c.Read(r.Context())
		if err != nil {
			return
		}
		var frame []json.RawMessage
		if json.Unmarshal(data, &frame) != nil || len(frame) != 2 {
			continue
		}
		var ev nostr.Event
		_ = json.Unmarshal(frame[1], &ev)
		ok, msg := true, ""
		if err := ev.Verify(); err != nil {
			ok, msg = false, "invalid: "+err.Error()
		} else {
			f.mu.Lock()
			f.stored[ev.ID] = &ev
			f.mu.Unlock()
		}
		if f.mute {
			continue
		}
		resp, _ := json.Marshal([]any{"OK", ev.ID, ok, msg})
		_ = c.Write(r.Context(), websocket.MessageText, resp)
	}
}

func receipt(root string) Receipt {
	return Receipt{
		PaymentIntentID: "pi_01JBK3Z9Y8X7W6V5T4S3R2Q1P0", MerchantID: "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P", MerchantName: "Café Aurora",
		MerchantCNPJ: "12.345.678/0001-95", MerchantRootPub: root, Amount: 12990, Currency: "BRL",
		Method:         map[string]any{"type": "card", "brand": "visa", "funding": "credit", "last4": "0119", "entry_mode": "contactless", "cvm": "no_cvm"},
		Authorization:  map[string]any{"code": "B7K2Q9", "rrn": "630217004211", "approved_at": "2026-10-29T17:42:10Z"},
		SettlementDate: "2026-10-29",
	}
}

func TestIssue(t *testing.T) {
	signer, _ := nostr.GenerateKeys()
	is := &Issuer{Author: signer, ClaimBase: "https://r.goonerspay.example/c"}
	out, err := is.Issue(receipt(strings.Repeat("ab", 32)))
	if err != nil {
		t.Fatal(err)
	}
	if err := out.Receipt.Verify(); err != nil || out.Receipt.Kind != KindReceipt {
		t.Fatal(err)
	}
	if strings.Contains(out.Receipt.Content, "4111") {
		t.Fatal("receipt content looks like it carries card data")
	}
	if m := out.Receipt.Tag("merchant"); len(m) != 2 || m[1] != strings.Repeat("ab", 32) {
		t.Fatalf("merchant tag %v", m)
	}
	// The key the copy is wrapped to is the one in the QR code.
	secret, ok := strings.CutPrefix(out.ClaimURL, "https://r.goonerspay.example/c#k=")
	claim, err := nostr.KeysFromHex(secret)
	if !ok || err != nil || claim.PubHex != out.ClaimKey {
		t.Fatalf("claim url %s for key %s: %v", out.ClaimURL, out.ClaimKey, err)
	}
	if pub, err := ClaimKey(out.ClaimURL); err != nil || pub != out.ClaimKey {
		t.Fatalf("claim key read back: %s %v", pub, err)
	}
	if _, err := ClaimKey("https://r.goonerspay.example/c"); err == nil {
		t.Fatal("a claim url without a key was accepted")
	}

	// A merchant without a root key has no merchant tag; a receipt signed late says when the
	// sale was paid.
	r := receipt("")
	r.CreatedAt, r.PaidAt = time.Unix(1793302930, 0), time.Unix(1793300000, 0)
	ev, err := Build(r)
	if err != nil || ev.Tag("merchant") != nil || ev.CreatedAt != 1793302930 || !strings.Contains(ev.Content, `"paid_at":"2026-10-29T18:53:20Z"`) {
		t.Fatalf("%v %+v", err, ev)
	}
}

func TestAdjustment(t *testing.T) {
	a := Adjustment{ID: "adj_1", Type: "refund", RefundID: "re_1", PaymentIntentID: "pi_1", ReceiptEventID: strings.Repeat("cd", 32), Amount: 500, Currency: "BRL",
		Reason: "requested_by_customer", ProcessedAt: time.Unix(1793300000, 0), RelayURL: "wss://relay.example", CreatedAt: time.Unix(1793302930, 0)}
	ev, err := BuildAdjustment(a)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"adjustment_id":"adj_1","amount":{"currency":"BRL","exponent":2,"value":500},"payment_intent_id":"pi_1","processed_at":"2026-10-29T18:53:20Z","reason":"requested_by_customer","refund_id":"re_1","type":"refund","v":1}`
	if ev.Kind != KindAdjustment || ev.Content != want || len(ev.Tags) != 1 {
		t.Fatalf("%+v", ev)
	}
	if e := ev.Tag("e"); len(e) != 4 || e[1] != a.ReceiptEventID || e[2] != a.RelayURL || e[3] != "receipt" {
		t.Fatalf("e tag %v", e)
	}
	// The customer gets the same event: it does not say that the merchant suspected fraud.
	a.Reason = "fraudulent"
	if ev, err = BuildAdjustment(a); err != nil || strings.Contains(ev.Content, "reason") {
		t.Fatalf("%v %+v", err, ev)
	}
	a.ReceiptEventID = ""
	if _, err := BuildAdjustment(a); err == nil {
		t.Fatal("an adjustment of no receipt was accepted")
	}
}

func TestRefusesCardData(t *testing.T) {
	r := receipt("")
	r.Method["pan"] = "4111111111111111"
	if _, err := Build(r); err == nil {
		t.Fatal("PAN accepted on a receipt")
	}
}

func TestPublish(t *testing.T) {
	relay := func(mute bool) (*fakeRelay, string) {
		r := &fakeRelay{stored: map[string]*nostr.Event{}, mute: mute}
		srv := httptest.NewServer(r)
		t.Cleanup(srv.Close)
		return r, "ws" + strings.TrimPrefix(srv.URL, "http")
	}
	a, ua := relay(false)
	b, ub := relay(false)
	mute, um := relay(true)
	const down = "ws://127.0.0.1:1"
	signer, _ := nostr.GenerateKeys()
	n := int64(0)
	event := func() *nostr.Event {
		n++
		r := receipt("")
		r.Amount = n
		out, err := (&Issuer{Author: signer, ClaimBase: "https://r/c"}).Issue(r)
		if err != nil {
			t.Fatal(err)
		}
		return out.Receipt
	}
	ctx := context.Background()

	ev := event()
	p := &Publisher{Relays: []string{ua, ub}, Timeout: 2 * time.Second}
	if errs := p.Publish(ctx, ev); errs[0] != nil || !a.has(ev.ID) || !b.has(ev.ID) {
		t.Fatalf("publish: %v", errs)
	}
	p.Relays = []string{ua, down}
	if errs := p.Publish(ctx, event()); errs[0] == nil || !strings.Contains(errs[0].Error(), "1 of 2 relays took it") {
		t.Fatalf("one relay down must fail the two-relay requirement: %v", errs)
	}
	if errs := (&Publisher{}).Publish(ctx, event()); errs[0] == nil {
		t.Fatal("published to no relay")
	}

	// An event relays refuse does not keep the others from arriving.
	good, bad, last := event(), *event(), event()
	bad.Content += "x"
	p.Relays = []string{ua, ub}
	errs := p.Publish(ctx, good, &bad, last)
	if errs[0] != nil || errs[2] != nil || errs[1] == nil || !strings.Contains(errs[1].Error(), "refused it: invalid") {
		t.Fatalf("a batch with a bad event: %v", errs)
	}

	// Two relays that answer are enough: nobody waits for one that hangs, which still gets the
	// event, and one that hangs is not an acknowledgement.
	ev = event()
	p.Relays = []string{ua, um, ub}
	start := time.Now()
	if errs := p.Publish(ctx, ev); errs[0] != nil || time.Since(start) > time.Second {
		t.Fatalf("published in %s: %v", time.Since(start), errs)
	}
	for i := 0; !mute.has(ev.ID); i++ {
		if i > 100 {
			t.Fatal("the slow relay did not get the event")
		}
		time.Sleep(10 * time.Millisecond)
	}
	p.Relays, p.Timeout = []string{ua, um}, 200*time.Millisecond
	if errs := p.Publish(ctx, event()); errs[0] == nil {
		t.Fatal("a relay that never answered counted")
	}
}
