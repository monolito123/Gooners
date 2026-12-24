package e2e

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/api"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/pkg/httpsig"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// publicPEM is what a partner sends the operator: the public half of its signing key.
func publicPEM(t *testing.T, key crypto.Signer) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// server is a partner's server: its API key and what it signs with, nil for nothing.
type server struct {
	st     *stack
	url    string // the platform's address, as the server knows it
	key    string
	signer crypto.Signer
}

// request makes a signed request; change, when there is one, tampers with it afterwards.
func (v server) request(method, path string, body any, change func(*http.Request)) *http.Request {
	v.st.t.Helper()
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	r, err := http.NewRequest(method, v.url+path, bytes.NewReader(b))
	if err != nil {
		v.st.t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+v.key)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Idempotency-Key", ids.ULID())
	if v.signer != nil {
		if err := httpsig.Sign(r, b, v.signer, time.Now()); err != nil {
			v.st.t.Fatal(err)
		}
	}
	if change != nil {
		change(r)
	}
	return r
}

func (v server) do(r *http.Request) (int, map[string]any, http.Header) {
	v.st.t.Helper()
	if r.GetBody != nil {
		r.Body, _ = r.GetBody()
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		v.st.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out, resp.Header
}

func (v server) post(path string, body any) (int, map[string]any) {
	v.st.t.Helper()
	c, out, _ := v.do(v.request("POST", path, body, nil))
	return c, out
}

// ordered reads what the audit trail keeps of an order: who gave it and the proof.
func (st *stack) ordered(action, target string) (actor string, proof json.RawMessage) {
	st.t.Helper()
	if err := st.pool.QueryRow(context.Background(), `SELECT actor, detail->'proof' FROM ops_audit WHERE action = $1 AND target = $2`, action, target).Scan(&actor, &proof); err != nil {
		st.t.Fatalf("%s %s: %v", action, target, err)
	}
	return actor, proof
}

// An API key that leaks moves no money (docs/02 §1.7): what sends it out of a merchant is signed
// with a key only the partner has, over that very request, and the audit trail keeps the signature.
func TestAPartnersServerSignsWhatSendsMoneyOut(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	merchant, account := st.merchant(st.key)
	_, otherAccount := st.merchant(st.key)
	_, term := st.call("POST", "/v1/terminals", map[string]any{"merchant_id": merchant, "type": "mpoc_cots"}, 201)
	st.sale(merchant, str(term["terminal_id"]), 50000)
	phone, _ := enrolledPhone(t, st) // of another shop
	st.sale(phone.merchant, phone.terminal, 50000)
	quoteFrom := func(account string) string {
		t.Helper()
		_, q := st.call("POST", "/v1/payouts/quotes", map[string]any{"account_id": account, "amount": 1000, "destination": map[string]any{"type": "pix", "key_type": "email", "key": "loja@example.com"}}, 201)
		return str(q["id"])
	}
	quote := func() string { t.Helper(); return quoteFrom(account) }
	available := func() int64 { return num(st.balance(account)["available"]) }
	refused := func(what string, code int, out map[string]any, detail string) {
		t.Helper()
		if code != http.StatusForbidden || out["code"] != "signature_required" || !strings.Contains(str(out["detail"]), detail) {
			t.Errorf("%s: %d %v", what, code, out)
		}
	}

	// A sandbox without a signing key takes the API key alone, and says so. The trail names it.
	plain := server{st: st, url: st.api, key: st.key}
	_, ks := st.call("GET", "/v1/signing-keys", nil, 200)
	if ks["signature_required"] != false || len(ks["data"].([]any)) != 0 {
		t.Errorf("signing keys before the first: %v", ks)
	}
	c, po := plain.post("/v1/payouts", map[string]any{"quote_id": quote()})
	if c != 201 {
		t.Fatalf("a payout without a signature: %d %v", c, po)
	}
	if actor, proof := st.ordered("payout.order", str(po["id"])); !strings.HasPrefix(actor, "api:ak_") || proof != nil {
		t.Errorf("ordered by %s, %s", actor, proof)
	}

	// Its public key registered, the partner signs, and nothing goes out unsigned any more.
	_, ed, _ := ed25519.GenerateKey(rand.Reader)
	k, err := st.svc.RegisterSigningKey(ctx, tenant, " servidor de repasses ", publicPEM(t, ed), "ligação para o número do cadastro", "ops:alice")
	if id, _ := httpsig.KeyID(ed.Public()); err != nil || k.ID != id || k.Name != "servidor de repasses" || k.Algorithm != "ed25519" {
		t.Fatalf("%+v %v", k, err)
	}
	partner := server{st: st, url: st.api, key: st.key, signer: ed}
	_, ks = st.call("GET", "/v1/signing-keys", nil, 200)
	if d := ks["data"].([]any); ks["signature_required"] != true || len(d) != 1 || d[0].(map[string]any)["id"] != k.ID || d[0].(map[string]any)["revoked"] != false {
		t.Errorf("signing keys: %v", ks)
	}
	before, q := available(), quote()
	c, out, head := plain.do(plain.request("POST", "/v1/payouts", map[string]any{"quote_id": q}, nil))
	refused("a payout without a signature", c, out, "the request is not signed")
	if head.Get("Accept-Signature") != httpsig.Accept {
		t.Errorf("what the platform wants signed: %q", head.Get("Accept-Signature"))
	}
	for path, body := range map[string]any{
		"/v1/crypto/withdrawals":                          map[string]any{"merchant_id": merchant, "asset": "BTC", "network": "bitcoin", "address": "bc1qar0srrr7xfkvy5l643lydnw9re59gtzzwf5mdq", "amount": "0.00001"},
		"/v1/international/payouts":                       map[string]any{"merchant_id": merchant, "currency": "USD", "amount": "1.00", "beneficiary": map[string]any{"name": "Acme Inc", "type": "business", "country": "US", "routing_number": "026009593", "account_number": "12345678"}},
		"/v1/transfers":                                   map[string]any{"from_account": account, "to_account": otherAccount, "amount": 100},
		"/v1/payout-schedules":                            map[string]any{"account_id": account, "frequency": "daily", "time": "18:00", "destination": map[string]any{"type": "pix", "key_type": "email", "key": "loja@example.com"}},
		"/v1/merchants/" + merchant + "/enrollment-codes": nil,
	} {
		c, out := plain.post(path, body)
		refused(path+" without a signature", c, out, "the request is not signed")
		if c, out := partner.post(path, body); c == http.StatusForbidden || c >= 500 {
			t.Errorf("%s signed: %d %v", path, c, out)
		}
	}
	if available() != before-100 { // the signed transfer
		t.Errorf("the balance went from %d to %d", before, available())
	}

	// The signed payout is made once, however often it is sent, and only for who can sign.
	order := partner.request("POST", "/v1/payouts", map[string]any{"quote_id": q}, nil)
	c, po, _ = partner.do(order)
	if c != 201 || po["status"] != "paid" {
		t.Fatalf("a signed payout: %d %v", c, po)
	}
	if c, again, head := partner.do(order); c != 201 || again["id"] != po["id"] || head.Get("Idempotent-Replayed") != "true" {
		t.Errorf("the same request again: %d %v", c, again)
	}
	later := order.Clone(ctx)
	if err := httpsig.Sign(later, []byte(`{"quote_id":"`+q+`"}`), ed, time.Now().Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if c, again, _ := partner.do(later); c != 201 || again["id"] != po["id"] {
		t.Errorf("signed anew with the same Idempotency-Key: %d %v", c, again)
	}
	stolen := order.Clone(ctx)
	stolen.Header.Del("Signature")
	stolen.Header.Del("Signature-Input")
	c, out, _ = partner.do(stolen)
	refused("the answer asked for without a signature", c, out, "the request is not signed")

	// The trail keeps what proves the order without the platform: the key, what it signed, the signature.
	actor, raw := st.ordered("payout.order", str(po["id"]))
	var proof httpsig.Signature
	if err := json.Unmarshal(raw, &proof); err != nil || !strings.HasPrefix(actor, "api:ak_") || proof.KeyID != k.ID ||
		!ed25519.Verify(ed.Public().(ed25519.PublicKey), []byte(proof.Base), proof.Value) || !strings.Contains(proof.Base, order.Header.Get("Idempotency-Key")) {
		t.Errorf("the payout was ordered by %s: %s %v", actor, raw, err)
	}

	// Whatever is not what the partner signed is refused, and what should have been signed is told.
	_, stranger, _ := ed25519.GenerateKey(rand.Reader)
	if err := st.svc.BootstrapTenant(ctx, tenantB, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.svc.RegisterSigningKey(ctx, tenantB, "outro parceiro", publicPEM(t, stranger), "ligação para o número do cadastro", "ops:alice"); err != nil {
		t.Fatal(err)
	}
	q, before = quote(), available()
	body := map[string]any{"quote_id": q}
	c, out, _ = partner.do(partner.request("POST", "/v1/payouts", body, func(r *http.Request) { r.Header.Set("Idempotency-Key", ids.ULID()) }))
	refused("another Idempotency-Key", c, out, "signature sig1 does not verify with the key "+k.ID)
	if base := str(out["signature_base"]); !strings.HasPrefix(base, "\"@method\": POST\n\"@authority\": 127.0.0.1:") {
		t.Errorf("what had to be signed: %q", base)
	}
	quoteElsewhere := partner.request("POST", "/v1/payouts/quotes", body, nil)
	c, out, _ = partner.do(partner.request("POST", "/v1/payouts", body, func(r *http.Request) {
		for _, h := range []string{"Idempotency-Key", "Signature-Input", "Signature"} {
			r.Header.Set(h, quoteElsewhere.Header.Get(h))
		}
	}))
	refused("a signature made for another address", c, out, "does not verify")
	c, out, _ = partner.do(partner.request("POST", "/v1/payouts", body, func(r *http.Request) {
		r.GetBody = nil
		r.Body, r.ContentLength = http.NoBody, 0
	}))
	refused("another body", c, out, "Content-Digest: the sha-256 is not the one of the body received (0 bytes)")
	c, out = server{st: st, url: st.api, key: st.key, signer: stranger}.post("/v1/payouts", body)
	refused("another partner's key", c, out, "no active signing key has the ID")
	if available() != before {
		t.Errorf("the balance went from %d to %d", before, available())
	}

	// A phone still confirms with its own key, and the trail keeps that event.
	c, po = phone.confirmed("POST", "/v1/payouts", map[string]any{"quote_id": quoteFrom(phone.account)})
	if c != 201 {
		t.Fatalf("a phone's payout: %d %v", c, po)
	}
	actor, raw = st.ordered("payout.order", str(po["id"]))
	var ev nostr.Event
	if err := json.Unmarshal(raw, &ev); err != nil || ev.Verify() != nil || actor != "device:"+phone.deviceID || ev.PubKey != phone.device.PubHex {
		t.Errorf("the phone's payout was ordered by %s: %s %v", actor, raw, err)
	}

	// A new key works beside the old one until that is revoked; then the old one is of no use.
	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	k2, err := st.svc.RegisterSigningKey(ctx, tenant, "servidor novo", publicPEM(t, ec), "ligação para o número do cadastro", "ops:alice")
	if err != nil || k2.Algorithm != "ecdsa-p256-sha256" {
		t.Fatalf("%+v %v", k2, err)
	}
	rotated := server{st: st, url: st.api, key: st.key, signer: ec}
	for _, v := range []server{partner, rotated} {
		if c, out := v.post("/v1/payouts", map[string]any{"quote_id": quote()}); c != 201 {
			t.Fatalf("a payout signed with one of two keys: %d %v", c, out)
		}
	}
	if err := st.svc.RevokeSigningKey(ctx, tenant, k.ID, "servidor trocado", "ops:alice"); err != nil {
		t.Fatal(err)
	}
	c, out = partner.post("/v1/payouts", map[string]any{"quote_id": quote()})
	refused("a revoked key", c, out, "no active signing key has the ID")
	for name, f := range map[string]func() error{
		"registering a revoked key": func() error {
			_, err := st.svc.RegisterSigningKey(ctx, tenant, "x", publicPEM(t, ed), "ligação para o número do cadastro", "ops:alice")
			return err
		},
		"revoking it twice":     func() error { return st.svc.RevokeSigningKey(ctx, tenant, k.ID, "de novo", "ops:alice") },
		"another partner's key": func() error { return st.svc.RevokeSigningKey(ctx, tenantB, k2.ID, "não é dele", "ops:alice") },
		"a key without a name": func() error {
			_, err := st.svc.RegisterSigningKey(ctx, tenant, " ", publicPEM(t, stranger), "ligação para o número do cadastro", "ops:alice")
			return err
		},
	} {
		if err := f(); err == nil {
			t.Errorf("%s went through", name)
		}
	}
	told := st.delivered()
	if n, r := told["signing_key.registered"], told["signing_key.revoked"]; len(n) != 2 || n[0]["id"] != k.ID || n[1]["id"] != k2.ID || len(r) != 1 || r[0]["id"] != k.ID || r[0]["name"] != "servidor de repasses" {
		t.Errorf("the partner was told of %v and %v", n, r)
	}

	// Production asks for it from the first request on, at its public address behind a proxy.
	prod := httptest.NewServer(api.New(api.Config{Env: "production", PublicURL: "https://API.goonerspay.example/"}, st.svc, st.pool, nil).Handler())
	defer prod.Close()
	alone := st.partner("00000000-0000-4000-8000-0000000000cc")
	c, out = server{st: st, url: prod.URL, key: alone.key}.post("/v1/transfers", map[string]any{"from_account": account, "to_account": otherAccount, "amount": 100})
	refused("a partner without a signing key in production", c, out, "the request is not signed")
	public := server{st: st, url: "https://api.goonerspay.example", key: st.key, signer: ec}
	r := public.request("POST", "/v1/transfers", map[string]any{"from_account": account, "to_account": otherAccount, "amount": 100}, nil)
	r.URL.Scheme, r.URL.Host, r.Host = "http", strings.TrimPrefix(prod.URL, "http://"), ""
	if c, out, _ := public.do(r); c != 201 {
		t.Errorf("signed for the public address: %d %v", c, out)
	}
}
