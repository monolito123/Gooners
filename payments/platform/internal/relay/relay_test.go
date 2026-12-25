package relay

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/monolito123/Gooners/payments/platform/internal/receipts"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

type client struct {
	t  *testing.T
	ws *websocket.Conn
}

func dial(t *testing.T, url string) (*client, string) {
	t.Helper()
	ws, _, err := websocket.Dial(context.Background(), url, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &client{t: t, ws: ws}
	f := c.next()
	if f[0] != "AUTH" {
		t.Fatalf("no challenge: %v", f)
	}
	return c, f[1].(string)
}

func (c *client) send(v ...any) {
	b, _ := json.Marshal(v)
	if err := c.ws.Write(context.Background(), websocket.MessageText, b); err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) next() []any {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, b, err := c.ws.Read(ctx)
	if err != nil {
		c.t.Fatal(err)
	}
	var f []any
	json.Unmarshal(b, &f)
	return f
}

// The receipt flow: the platform publishes the claim wrap without authenticating; the
// customer's page can read it only as the claim key, and the relay records the claim.
func TestGiftWrapsAreReadOnlyByTheirRecipient(t *testing.T) {
	r := &Relay{}
	srv := httptest.NewServer(r)
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")

	signerKey, _ := nostr.KeysFromHex(strings.Repeat("11", 32))
	merchant, _ := nostr.KeysFromHex(strings.Repeat("33", 32))
	issued, err := (&receipts.Issuer{Author: signerKey, ClaimBase: "https://r.goonerspay.com.br/c"}).Issue(receipts.Receipt{PaymentIntentID: "pi_1", MerchantID: "mer_1",
		MerchantName: "Café", MerchantRootPub: merchant.PubHex, Amount: 1290, Currency: "BRL", Method: map[string]any{"type": "card"}, CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	_, claimWrap, err := nostr.Wrap(issued.Receipt, signerKey, issued.ClaimKey, nostr.WrapOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, merchantWrap, err := nostr.Wrap(issued.Receipt, signerKey, merchant.PubHex, nostr.WrapOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if errs := (&receipts.Publisher{Relays: []string{url}}).Publish(context.Background(), claimWrap, merchantWrap); errs[0] != nil || errs[1] != nil {
		t.Fatalf("publish: %v", errs)
	}
	claimHex := strings.SplitN(issued.ClaimURL, "#k=", 2)[1]
	claim, _ := nostr.KeysFromHex(claimHex)

	c, challenge := dial(t, url)
	filter := map[string]any{"kinds": []int{1059}, "#p": []string{claim.PubHex}}
	c.send("REQ", "r1", filter)
	if f := c.next(); f[0] != "CLOSED" || !strings.HasPrefix(f[2].(string), "auth-required:") {
		t.Fatalf("read without authentication: %v", f)
	}
	// Another key's AUTH does not open the claim wrap; a wrong challenge is refused.
	bad := &nostr.Event{Kind: 22242, CreatedAt: time.Now().Unix(), Tags: [][]string{{"relay", url}, {"challenge", "nope"}}}
	bad.Sign(claim, nil)
	c.send("AUTH", bad)
	if f := c.next(); f[0] != "OK" || f[2] != false {
		t.Fatalf("wrong challenge accepted: %v", f)
	}
	auth := &nostr.Event{Kind: 22242, CreatedAt: time.Now().Unix(), Tags: [][]string{{"relay", url}, {"challenge", challenge}}}
	auth.Sign(claim, nil)
	c.send("AUTH", auth)
	if f := c.next(); f[0] != "OK" || f[2] != true {
		t.Fatalf("auth: %v", f)
	}
	if !r.Claimed(claimWrap.ID).IsZero() {
		t.Fatal("claimed before it was read")
	}
	c.send("REQ", "r2", filter)
	f := c.next()
	if f[0] != "EVENT" {
		t.Fatalf("no wrap: %v", f)
	}
	raw, _ := json.Marshal(f[2])
	var wrap nostr.Event
	json.Unmarshal(raw, &wrap)
	inner, _, err := nostr.Unwrap(&wrap, claim)
	if err != nil || inner.ID != issued.Receipt.ID {
		t.Fatalf("unwrap: %v", err)
	}
	if f := c.next(); f[0] != "EOSE" {
		t.Fatalf("%v", f)
	}
	if r.Claimed(claimWrap.ID).IsZero() {
		t.Fatal("the claim was not recorded")
	}
	// The merchant's copy is not the claim key's to read.
	c.send("REQ", "r3", map[string]any{"kinds": []int{1059}, "#p": []string{merchant.PubHex}})
	if f := c.next(); f[0] != "CLOSED" {
		t.Fatalf("the claim key read the merchant's copy: %v", f)
	}
}

// Of a shop's profile, or of one payment link, the relay keeps the newest version (NIP-01).
func TestNewestVersion(t *testing.T) {
	srv := httptest.NewServer(&Relay{})
	defer srv.Close()
	c, _ := dial(t, "ws"+strings.TrimPrefix(srv.URL, "http"))
	k, _ := nostr.KeysFromHex(strings.Repeat("44", 32))
	now := time.Now().Unix()
	put := func(kind int, at int64, d, content string) (ok bool, why string) {
		t.Helper()
		ev := &nostr.Event{Kind: kind, CreatedAt: at, Tags: [][]string{{"d", d}}, Content: content}
		if err := ev.Sign(k, nil); err != nil {
			t.Fatal(err)
		}
		c.send("EVENT", ev)
		f := c.next()
		return f[2].(bool), f[3].(string)
	}
	holds := func(kind int) (all []string) {
		t.Helper()
		c.send("REQ", "r", map[string]any{"kinds": []int{kind}})
		for {
			f := c.next()
			if f[0] == "EOSE" {
				return all
			}
			all = append(all, f[2].(map[string]any)["content"].(string))
		}
	}
	for _, kind := range []int{37710, 17711, 0} {
		if ok, _ := put(kind, now, "cafe", "new"); !ok {
			t.Fatalf("kind %d refused", kind)
		}
		if ok, why := put(kind, now-60, "cafe", "old"); ok || !strings.HasPrefix(why, "replaced:") {
			t.Fatalf("kind %d: an older version: %v %q", kind, ok, why)
		}
		if ok, _ := put(kind, now+60, "cafe", "newest"); !ok {
			t.Fatalf("kind %d: a newer version refused", kind)
		}
		if ok, why := put(kind, now, "cafe", "new"); ok || !strings.HasPrefix(why, "replaced:") {
			t.Fatalf("kind %d: the first version again: %v %q", kind, ok, why)
		}
		if all := holds(kind); len(all) != 1 || all[0] != "newest" {
			t.Fatalf("kind %d: %q", kind, all)
		}
	}
	// Another link of the same shop is another address; a profile has one address, whatever its tags.
	put(37710, now, "bolo", "other")
	put(17711, now+120, "bolo", "other")
	if a, b := holds(37710), holds(17711); len(a) != 2 || len(b) != 1 || b[0] != "other" {
		t.Fatalf("%q %q", a, b)
	}
	// Other kinds are all kept.
	put(1, now, "cafe", "a")
	put(1, now+1, "cafe", "b")
	if all := holds(1); len(all) != 2 {
		t.Fatalf("%q", all)
	}
}

// A reader waiting before the receipt is published gets it live; expired events are refused.
func TestLiveDeliveryAndExpiration(t *testing.T) {
	r := &Relay{}
	srv := httptest.NewServer(r)
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	k, _ := nostr.KeysFromHex(strings.Repeat("44", 32))

	reader, _ := dial(t, url)
	reader.send("REQ", "live", map[string]any{"kinds": []int{1}, "authors": []string{k.PubHex}})
	if f := reader.next(); f[0] != "EOSE" {
		t.Fatalf("%v", f)
	}
	writer, _ := dial(t, url)
	note := &nostr.Event{Kind: 1, CreatedAt: time.Now().Unix(), Tags: [][]string{}, Content: "olá"}
	note.Sign(k, nil)
	writer.send("EVENT", note)
	if f := writer.next(); f[0] != "OK" || f[2] != true {
		t.Fatalf("publish: %v", f)
	}
	if f := reader.next(); f[0] != "EVENT" || f[1] != "live" {
		t.Fatalf("not delivered live: %v", f)
	}
	old := &nostr.Event{Kind: 1, CreatedAt: time.Now().Unix(), Tags: [][]string{{"expiration", strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10)}}, Content: "x"}
	old.Sign(k, nil)
	writer.send("EVENT", old)
	if f := writer.next(); f[0] != "OK" || f[2] != false {
		t.Fatalf("an expired event stored: %v", f)
	}
	forged := *note
	forged.Content = "changed"
	writer.send("EVENT", &forged)
	if f := writer.next(); f[0] != "OK" || f[2] != false {
		t.Fatalf("a forged event stored: %v", f)
	}
}

// login authenticates the connection as a key (NIP-42).
func (c *client) login(url, challenge string, k nostr.Keys) {
	c.t.Helper()
	auth := &nostr.Event{Kind: 22242, CreatedAt: time.Now().Unix(), Tags: [][]string{{"relay", url}, {"challenge", challenge}}}
	auth.Sign(k, nil)
	c.send("AUTH", auth)
	if f := c.next(); f[0] != "OK" || f[2] != true {
		c.t.Fatalf("auth: %v", f)
	}
}

// Two phones of a shop talk through the relay (docs/03 §4.6): it takes a message from whoever said
// who they are, hands it to its recipient alone, says when nobody waits for it, and keeps nothing.
func TestEphemeralWrapsPassThrough(t *testing.T) {
	r := &Relay{}
	srv := httptest.NewServer(r)
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	counter, _ := nostr.KeysFromHex(strings.Repeat("55", 32))
	till, _ := nostr.KeysFromHex(strings.Repeat("66", 32))
	stranger, _ := nostr.KeysFromHex(strings.Repeat("77", 32))
	message := func() *nostr.Event {
		t.Helper()
		inner := &nostr.Event{Kind: 27710, CreatedAt: time.Now().Unix(), Tags: [][]string{{"p", till.PubHex}}, Content: `{"v":1}`}
		if err := inner.Sign(counter, nil); err != nil {
			t.Fatal(err)
		}
		_, wrap, err := nostr.Wrap(inner, counter, till.PubHex, nostr.WrapOptions{WrapKind: 21059})
		if err != nil {
			t.Fatal(err)
		}
		return wrap
	}
	a, challenge := dial(t, url)
	answer := func(want bool, why string) {
		t.Helper()
		a.send("EVENT", message())
		if f := a.next(); f[0] != "OK" || f[2] != want || !strings.HasPrefix(f[3].(string), why) {
			t.Fatalf("published: %v, want %v %q", f, want, why)
		}
	}
	answer(false, "auth-required:") // whoever writes says who they are
	a.login(url, challenge, counter)
	answer(false, "mute:") // and hears that the other phone is not there

	filter := map[string]any{"kinds": []int{21059}, "#p": []string{till.PubHex}}
	s, sc := dial(t, url)
	s.send("REQ", "x", filter)
	if f := s.next(); f[0] != "CLOSED" || !strings.HasPrefix(f[2].(string), "auth-required:") {
		t.Fatalf("a stranger's subscription: %v", f)
	}
	s.login(url, sc, stranger)
	s.send("REQ", "x", filter)
	if f := s.next(); f[0] != "CLOSED" {
		t.Fatalf("a stranger who said who they are: %v", f)
	}
	s.send("REQ", "all", map[string]any{}) // everything there is to read
	if f := s.next(); f[0] != "EOSE" {
		t.Fatalf("the relay kept a message: %v", f)
	}
	answer(false, "mute:") // the stranger's subscription is none of its recipient's

	b, bc := dial(t, url)
	b.login(url, bc, till)
	b.send("REQ", "in", filter)
	if f := b.next(); f[0] != "EOSE" {
		t.Fatalf("a message from before was kept: %v", f)
	}
	answer(true, "")
	f := b.next()
	if f[0] != "EVENT" || f[1] != "in" {
		t.Fatalf("the till got %v", f)
	}
	raw, _ := json.Marshal(f[2])
	var wrap nostr.Event
	json.Unmarshal(raw, &wrap)
	if inner, _, err := nostr.Unwrap(&wrap, till); err != nil || inner.Kind != 27710 || inner.PubKey != counter.PubHex {
		t.Fatalf("the message: %v %v", inner, err)
	}
	b.send("REQ", "again", filter)
	if f := b.next(); f[0] != "EOSE" {
		t.Fatalf("the relay kept a message it had handed over: %v", f)
	}
	// Whoever wrote leaves while it is on its way: that takes nobody else off the line.
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if n := r.deliver(gone, message()); n != 2 { // the till asked for it twice
		t.Fatalf("handed over %d times", n)
	}
	for range 2 {
		if f := b.next(); f[0] != "EVENT" {
			t.Fatalf("the last message of a phone that left: %v", f)
		}
	}
	a.ws.CloseNow()
	c, cc := dial(t, url)
	c.login(url, cc, counter)
	c.send("EVENT", message())
	if f := b.next(); f[0] != "EVENT" {
		t.Fatalf("the next message: %v", f)
	}
}
