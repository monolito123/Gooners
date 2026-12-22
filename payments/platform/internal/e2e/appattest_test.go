package e2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/attest"
	"github.com/monolito123/Gooners/payments/platform/internal/attest/attesttest"
	"github.com/monolito123/Gooners/payments/platform/internal/carddata"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/internal/terminalpki"
	"github.com/monolito123/Gooners/payments/platform/internal/testpki"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// An iPhone attested with App Attest signs every login and card authorization with its Secure
// Enclave key: no session and no sale without a fresh assertion over the exact body, none
// replayed, none from a copied device key on another phone. What it attests covers a one-time
// challenge of the platform's, so evidence captured before is worth nothing.
func TestAppAttestAssertions(t *testing.T) {
	const appID = "ABCDE12345.br.com.gooners.pay"
	apple, err := attesttest.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	terminalCA, _ := testpki.NewCA("goonersPAY terminal CA")
	st := newStack(t, func(d *payments.Deps) {
		d.Attestor = payments.VerifyingAttestor{AppAttest: &attest.AppAttestConfig{Roots: apple.Roots, AppID: appID}}
		d.TerminalCA = &terminalpki.CA{Cert: terminalCA.Cert, Signer: terminalCA.Key}
	})
	newKey := func() *ecdsa.PrivateKey { k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader); return k }
	newIPhone := func() *phone { p := newPhone(st); p.platform = "ios"; return p }
	// evidence is what the app sends after DCAppAttestService attested key for p and a challenge.
	evidence := func(p *phone, key *ecdsa.PrivateKey, challenge string) map[string]any {
		data := attest.AppAttestClientData(p.device.PubHex, challenge)
		att, kid, err := apple.AppAttestObject(attesttest.AppAttest{AppID: appID, ClientData: []byte(data), Key: key})
		if err != nil {
			t.Fatal(err)
		}
		return map[string]any{"type": "app_attest", "key_id": base64.StdEncoding.EncodeToString(kid), "attestation": base64.StdEncoding.EncodeToString(att), "client_data": data}
	}
	// signing makes p sign its logins with key and counter; login uses a new DPoP key each time,
	// because the same login twice in one second is a replay.
	signing := func(p *phone, key *ecdsa.PrivateKey, counter uint32) *phone {
		p.assert = func(body []byte) string {
			a, err := attesttest.AppAttestAssertion(key, appID, counter, body)
			if err != nil {
				t.Fatal(err)
			}
			return base64.StdEncoding.EncodeToString(a)
		}
		return p
	}
	login := func(p *phone, att map[string]any) (int, map[string]any) {
		t.Helper()
		p.dpop = newKey()
		return p.loginWith(t, att)
	}

	merchant, _ := st.merchant(st.key)
	root, _ := nostr.GenerateKeys()
	iphone, enclave := newIPhone(), newKey()
	npub, _ := nostr.EncodeNpub(iphone.device.PubHex)
	code := func() (string, string) {
		t.Helper()
		_, ec := st.call("POST", "/v1/merchants/"+merchant+"/enrollment-codes", nil, 201)
		c, e := iphone.raw("GET", "/v1/enrollment", "Enrollment "+str(ec["code"]), nil, "")
		if c != 200 || len(str(e["attestation_challenge"])) != 64 {
			t.Fatalf("the code's challenge: %d %v", c, e)
		}
		return str(ec["code"]), str(e["attestation_challenge"])
	}
	enroll := func(code string, att map[string]any) (int, map[string]any) {
		reg, _ := json.Marshal(map[string]any{"device_npub": npub, "platform": "ios", "model": "iPhone", "attestation": att, "authorization_event": deviceList(t, root, merchant, time.Now(), iphone)})
		return iphone.raw("POST", "/v1/enrollment", "Enrollment "+code, reg, "")
	}
	_, stale := code()
	fresh, challenge := code()
	if c, out := enroll(fresh, evidence(iphone, enclave, stale)); c != http.StatusUnprocessableEntity {
		t.Fatalf("evidence made for an earlier challenge: %d %v", c, out)
	}
	if c, out := enroll(fresh, evidence(iphone, enclave, challenge)); c != 201 {
		t.Fatalf("enrollment: %d %v", c, out)
	}

	if c, out := login(iphone, nil); c != http.StatusForbidden || out["code"] != "assertion_invalid" {
		t.Fatalf("a login without an assertion: %d %v", c, out)
	}
	thief := signing(&phone{st: st, device: iphone.device}, newKey(), 50)
	if c, out := login(thief, nil); c != http.StatusForbidden || out["code"] != "assertion_invalid" {
		t.Fatalf("a copied device key on another phone: %d %v", c, out)
	}
	if c, out := login(signing(iphone, enclave, 1), nil); c != 200 {
		t.Fatalf("a signed login: %d %v", c, out)
	}
	token, dpop := iphone.token, iphone.dpop
	if c, _ := login(iphone, nil); c != http.StatusForbidden {
		t.Fatalf("a login with a counter used before: HTTP %d", c)
	}
	iphone.token, iphone.dpop = token, dpop

	stan := 0
	// tls, when set, sends the sale on the terminal host with the phone's terminal certificate
	// instead of with its session.
	var tlsHost string
	var tlsClient *http.Client
	sale := func(counter uint32, key *ecdsa.PrivateKey, mutate func([]byte) []byte) (int, map[string]any) {
		t.Helper()
		_, pi := iphone.do("POST", "/v1/payment-intents", map[string]any{"amount": 2500, "channel": "card_present"})
		stan++
		ksn := fmt.Sprintf("FFFF9876543210E%05d", 900+stan)
		blob, _ := carddata.DevEncrypt(st.devKey, ksn, carddata.Card{PAN: "4111111111111111", Expiry: "2911", AID: visaAID, EMVHex: "9F2608A1B2C3D4E5F607089F2701809F3704C0FFEE11"})
		body, _ := json.Marshal(map[string]any{"payment_intent_id": pi["id"], "terminal_id": iphone.terminal, "stan": fmt.Sprintf("%06d", stan), "emv_application": "credit",
			"local_time": time.Now().Format(time.RFC3339), "sred": map[string]any{"format": carddata.DevFormat, "ksn": ksn, "ciphertext": base64.StdEncoding.EncodeToString(blob)}})
		headers := map[string]string{"Authorization": "DPoP " + iphone.token, "DPoP": iphone.proof("POST", "/v1/terminal/authorizations")}
		base, client := st.api, http.DefaultClient
		if tlsClient != nil {
			headers, base, client = map[string]string{}, tlsHost, tlsClient
		}
		if key != nil {
			a, err := attesttest.AppAttestAssertion(key, appID, counter, body)
			if err != nil {
				t.Fatal(err)
			}
			headers["App-Attest-Assertion"] = base64.StdEncoding.EncodeToString(a)
		}
		if mutate != nil {
			body = mutate(body) // what reaches the platform differs from what was signed
		}
		req, _ := http.NewRequest("POST", base+"/v1/terminal/authorizations", bytes.NewReader(body))
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	if c, r := sale(0, nil, nil); c != http.StatusForbidden || r["type"] == nil {
		t.Fatalf("a sale without an assertion: %d %v", c, r)
	}
	if c, r := sale(2, enclave, nil); c != 200 || r["status"] != "approved" {
		t.Fatalf("a signed sale: %d %v", c, r)
	}
	if c, _ := sale(2, enclave, nil); c != http.StatusForbidden {
		t.Fatalf("a counter used again: HTTP %d", c)
	}
	if c, _ := sale(5, newKey(), nil); c != http.StatusForbidden {
		t.Fatalf("another phone's key (a copied device key): HTTP %d", c)
	}
	if c, _ := sale(6, enclave, func(b []byte) []byte { return append(b, ' ') }); c != http.StatusForbidden {
		t.Fatalf("a body other than the signed one: HTTP %d", c)
	}
	if c, r := sale(7, enclave, nil); c != 200 || r["status"] != "approved" {
		t.Fatalf("the next counter: %d %v", c, r)
	}

	// In production the iPhone sells on the terminal host with its terminal's certificate (its
	// key in the Secure Enclave; App Attest cannot attest it, so no key attestation is asked).
	// The certificate does not replace the assertion: each sale is still signed. (The same
	// server just took sales by session: certificates must still authenticate, F-23.)
	terminalKey := newKey()
	c, cert := iphone.do("POST", "/v1/terminals/"+iphone.terminal+"/certificate", map[string]any{"csr": csrFor(t, terminalKey)})
	if c != 201 || cert["key_security_level"] != nil {
		t.Fatalf("the iPhone's terminal certificate: %d %v", c, cert)
	}
	tlsHost, tlsClient = terminalHost(t, st, terminalCA), terminalClient(t, terminalCA, cert["certificate"].(string), terminalKey)
	if c, r := sale(8, nil, nil); c != http.StatusForbidden || r["code"] != "assertion_invalid" {
		t.Fatalf("a sale with the terminal certificate but no assertion: %d %v", c, r)
	}
	if c, r := sale(9, enclave, nil); c != 200 || r["status"] != "approved" {
		t.Fatalf("a signed sale with the terminal certificate: %d %v", c, r)
	}

	// A phone the owner adds attests at its first login, over the challenge the refusal brings;
	// each challenge serves one attempt, for five minutes.
	cashier, itsKey := newIPhone(), newKey()
	itsNpub, _ := nostr.EncodeNpub(cashier.device.PubHex)
	add := map[string]any{"device_npub": itsNpub, "platform": "ios", "authorization_event": deviceList(t, root, merchant, time.Now().Add(time.Second), iphone, cashier)}
	add["attestation"] = evidence(cashier, itsKey, challenge)
	st.call("POST", "/v1/merchants/"+merchant+"/devices", add, 422)
	delete(add, "attestation")
	st.call("POST", "/v1/merchants/"+merchant+"/devices", add, 201)
	refused := func() string {
		t.Helper()
		c, out := login(cashier, nil)
		if c != http.StatusUnauthorized || !strings.Contains(str(out["detail"]), "attestation_required") || len(str(out["attestation_challenge"])) != 64 {
			t.Fatalf("its first login without evidence: %d %v", c, out)
		}
		return str(out["attestation_challenge"])
	}
	given := refused()
	if c, _ := login(cashier, evidence(cashier, itsKey, challenge)); c != http.StatusUnauthorized {
		t.Fatalf("evidence over another challenge: HTTP %d", c)
	}
	if c, _ := login(cashier, evidence(cashier, itsKey, given)); c != http.StatusUnauthorized {
		t.Fatalf("a challenge an earlier login spent: HTTP %d", c)
	}
	given = refused()
	if _, err := st.pool.Exec(context.Background(), `UPDATE devices SET attestation_challenge_at = now() - interval '6 minutes' WHERE pubkey = $1`, cashier.device.PubHex); err != nil {
		t.Fatal(err)
	}
	if c, _ := login(cashier, evidence(cashier, itsKey, given)); c != http.StatusUnauthorized {
		t.Fatalf("an expired challenge: HTTP %d", c)
	}
	if c, out := login(cashier, evidence(cashier, itsKey, refused())); c != 200 {
		t.Fatalf("its first login with evidence: %d %v", c, out)
	}
	if c, _ := login(cashier, nil); c != http.StatusForbidden {
		t.Fatalf("its next login, unsigned: HTTP %d", c)
	}
	if c, out := login(signing(cashier, itsKey, 1), nil); c != 200 {
		t.Fatalf("its next login: %d %v", c, out)
	}
}
