package e2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/mobileauth"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// A shop's phones reach each other with keys their apps make at each start (docs/03 §4.6): the
// platform takes one with a login, once the phone's device key has said whose it is, and shows it
// to the shop's other phones for as long as that holds.
func TestMessageKeysOfAShopsPhones(t *testing.T) {
	ck := &clock{}
	st := newStack(t, func(c *payments.Config) { c.Now = ck.now })
	owner, root := enrolledPhone(t, st)
	merchant := owner.merchant
	maria := newPhone(st)
	if c, out := owner.do("POST", "/v1/merchants/"+merchant+"/devices", map[string]any{"device_npub": npubOf(maria), "platform": "android",
		"authorization_event": deviceList(t, root, merchant, time.Now().Add(time.Second), owner, maria)}); c != 201 {
		t.Fatalf("add a phone: %d %v", c, out)
	}
	login := func(p *phone, key *mobileauth.MessageKey) (int, map[string]any) {
		t.Helper()
		p.dpop, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader) // the same login twice in a second is a replay
		req := map[string]any{"dpop_jwk": mobileauth.PublicJWK(p.dpop)}
		if key != nil {
			req["message_key"] = key
		}
		body, _ := json.Marshal(req)
		auth, err := mobileauth.SignNIP98(p.device, "POST", st.api+"/v1/auth/nostr", body, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		c, out := p.raw("POST", "/v1/auth/nostr", auth, body, "")
		if c == 200 {
			p.token, p.deviceID = out["session_token"].(string), out["device_id"].(string)
		}
		return c, out
	}
	vouched := func(by *phone, until time.Duration) *mobileauth.MessageKey {
		t.Helper()
		m, _ := nostr.GenerateKeys()
		k, err := mobileauth.SignMessageKey(by.device, m.PubHex, ck.now().Add(until), nil)
		if err != nil {
			t.Fatal(err)
		}
		return &k
	}
	// seen is a phone's message key as another one lists it.
	seen := func(by, of *phone) map[string]any {
		t.Helper()
		c, l := by.do("GET", "/v1/merchants/"+merchant+"/devices", nil)
		if c != 200 {
			t.Fatalf("the shop's phones: %d %v", c, l)
		}
		for _, d := range l["data"].([]any) {
			if d := d.(map[string]any); d["id"] == of.deviceID {
				k, _ := d["message_key"].(map[string]any)
				return k
			}
		}
		t.Fatal("the phone is not on the list")
		return nil
	}
	is := func(k map[string]any, want *mobileauth.MessageKey) bool {
		return k["pubkey"] == want.PubKey && k["expires_at"] == want.ExpiresAt && k["sig"] == want.Sig
	}

	first := vouched(owner, 24*time.Hour)
	c, s := login(owner, first)
	if relays, _ := s["relays"].([]any); c != 200 || !slices.Contains(relays, any("wss://relay.goonerspay.example")) {
		t.Fatalf("a login with a message key: %d %v", c, s)
	}
	if c, out := login(maria, nil); c != 200 {
		t.Fatalf("an app that takes no messages: %d %v", c, out)
	}
	if k := seen(maria, owner); !is(k, first) {
		t.Fatalf("the owner's message key, seen from a colleague's phone: %v", k)
	}
	if k := seen(owner, maria); k != nil {
		t.Fatalf("a phone that takes no messages shows %v", k)
	}

	// A key somebody else vouches for, or for longer than a day, opens nothing and changes nothing.
	stolen := *first
	for name, k := range map[string]*mobileauth.MessageKey{"another phone's": vouched(maria, time.Hour), "for a week": vouched(owner, 7*24*time.Hour),
		"over": vouched(owner, -time.Second), "nobody's": {PubKey: stolen.PubKey, ExpiresAt: stolen.ExpiresAt, Sig: stolen.Sig[:126] + "00"}} {
		before := owner.token
		if c, out := login(owner, k); c != http.StatusUnprocessableEntity || out["code"] != "invalid_request" {
			t.Fatalf("%s: %d %v", name, c, out)
		}
		if owner.token != before || !is(seen(maria, owner), first) {
			t.Fatalf("%s: it changed something", name)
		}
	}

	// The next start of the app brings another one.
	second := vouched(owner, 2*time.Hour)
	if c, out := login(owner, second); c != 200 || !is(seen(maria, owner), second) {
		t.Fatalf("the app started again: %d %v", c, out)
	}
	third := vouched(maria, 24*time.Hour)
	if c, _ := login(maria, third); c != 200 || !is(seen(owner, maria), third) {
		t.Fatal("a colleague's message key")
	}
	if c, out := login(owner, nil); c != 200 || seen(owner, owner) != nil {
		t.Fatalf("an app that takes no messages any more: %d %v", c, out)
	}
	if c, _ := login(owner, second); c != 200 || !is(seen(maria, owner), second) {
		t.Fatal("and takes them again")
	}
	ck.advance(2 * time.Hour) // the owner's is over
	for id, d := range st.phones(merchant) {
		if has := d["message_key"] != nil; has != (id == maria.deviceID) {
			t.Fatalf("two hours later: %v", d)
		}
	}
	ck.advance(22 * time.Hour)
	if d := st.phones(merchant)[maria.deviceID]; d["message_key"] != nil {
		t.Fatalf("a day later: %v", d)
	}

	// A phone that was stopped gets no messages.
	if c, _ := login(maria, vouched(maria, time.Hour)); c != 200 || st.phones(merchant)[maria.deviceID]["message_key"] == nil {
		t.Fatal("the next day")
	}
	if _, d := st.call("POST", "/v1/merchants/"+merchant+"/devices/"+maria.deviceID+"/revoke", map[string]any{"reason": "perdido"}, 200); d["message_key"] != nil {
		t.Fatalf("a stopped phone: %v", d)
	}
}

// A card sale made on one phone and taken on another (docs/05 §2.11): the payment is the first
// phone's, the terminal the second's. The platform settles who was first when one gives it up while
// the other reads the card.
func TestACardTakenOnAColleaguesPhone(t *testing.T) {
	st := newStack(t)
	counter, root := enrolledPhone(t, st)
	merchant := counter.merchant
	till := newPhone(st)
	if c, out := counter.do("POST", "/v1/merchants/"+merchant+"/devices", map[string]any{"device_npub": npubOf(till), "platform": "android",
		"authorization_event": deviceList(t, root, merchant, time.Now().Add(time.Second), counter, till)}); c != 201 {
		t.Fatalf("add a phone: %d %v", c, out)
	}
	if c, out := till.login(t); c != 200 || till.terminal == "" || till.terminal == counter.terminal {
		t.Fatalf("login: %d %v", c, out)
	}
	charge := func() string {
		t.Helper()
		c, pi := counter.do("POST", "/v1/payment-intents", map[string]any{"amount": 12_990, "currency": "BRL", "channel": "card_present"})
		if c != 201 {
			t.Fatalf("the counter's payment: %d %v", c, pi)
		}
		return pi["id"].(string)
	}
	tap := func(id string) (int, map[string]any) {
		t.Helper()
		atc++
		return till.do("POST", "/v1/terminal/authorizations", st.tapBody(tapOpts{pi: id, terminal: till.terminal, pan: "4000000000000119", aid: "A0000000031010", app: "credit", atc: atc}))
	}
	id := charge()
	if c, seen := till.do("GET", "/v1/payment-intents/"+id, nil); c != 200 || seen["amount"] != 12_990.0 || seen["status"] != "requires_payment_method" || seen["channel"] != "card_present" {
		t.Fatalf("the till checks what it is asked for: %d %v", c, seen)
	}
	if c, r := tap(id); c != 200 || r["status"] != "approved" {
		t.Fatalf("the card on the till: %d %v", c, r)
	}
	c, sold := counter.do("GET", "/v1/payment-intents/"+id, nil)
	receipt, _ := sold["receipt"].(map[string]any)
	if c != 200 || sold["status"] != "captured" || str(receipt["claim_url"]) == "" {
		t.Fatalf("the sale, seen from the counter: %d %v", c, sold)
	}
	if c, out := counter.do("POST", "/v1/payment-intents/"+id+"/cancel", nil); c != 200 || out["status"] != "canceled" {
		t.Fatalf("the counter cancels the sale: %d %v", c, out)
	}

	// The counter gave up before the card came: the customer is not charged.
	id = charge()
	if c, _ := counter.do("POST", "/v1/payment-intents/"+id+"/cancel", nil); c != 200 {
		t.Fatalf("the counter gives up: %d", c)
	}
	if c, r := tap(id); c != http.StatusConflict {
		t.Fatalf("a card for a payment that was given up: %d %v", c, r)
	}
	var sent int
	if err := st.pool.QueryRow(context.Background(), `SELECT count(*) FROM authorizations WHERE payment_intent_id = $1`, id).Scan(&sent); err != nil || sent != 0 {
		t.Fatalf("%d authorizations of it, %v", sent, err)
	}
	// It came first: giving up undoes the sale.
	id = charge()
	if c, r := tap(id); c != 200 || r["status"] != "approved" {
		t.Fatalf("%d %v", c, r)
	}
	if c, out := counter.do("POST", "/v1/payment-intents/"+id+"/cancel", nil); c != 200 || out["status"] != "canceled" {
		t.Fatalf("giving up after the card: %d %v", c, out)
	}
}
