// Command conformance writes the vectors the Android and iOS apps test against
// (payments/mobile/conformance/vectors.json): everything both apps must compute exactly as
// the platform does. CI regenerates the file and fails if it changed without being committed.
//
//	go run ./cmd/conformance -out ../mobile/conformance/vectors.json
package main

import (
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcec/v2/schnorr"

	"github.com/monolito123/Gooners/payments/platform/internal/attest"
	"github.com/monolito123/Gooners/payments/platform/internal/carddata"
	"github.com/monolito123/Gooners/payments/platform/internal/mobileauth"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/internal/risk"
	"github.com/monolito123/Gooners/payments/platform/pkg/brcode"
	"github.com/monolito123/Gooners/payments/platform/pkg/httpsig"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// rfc9421Key is test-key-ed25519, which RFC 9421 publishes for tests (B.1.4).
const rfc9421Key = `-----BEGIN PRIVATE KEY-----
MC4CAQAwBQYDK2VwBCIEIJ+DYvh6SEqVTm50DFtMDoQikTmiCqirVv9mWG9qfSnF
-----END PRIVATE KEY-----
`

func det(label string) []byte {
	h := sha256.Sum256([]byte("goonerspay-spec/det/" + label))
	return h[:]
}

func testKey(role string) nostr.Keys {
	h := sha256.Sum256([]byte("goonerspay-spec/test-key/" + role))
	k, err := nostr.KeysFromSecret(h[:])
	must(err)
	return k
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "conformance:", err)
		os.Exit(1)
	}
}

func main() {
	out := flag.String("out", "../mobile/conformance/vectors.json", "output file")
	flag.Parse()
	v := map[string]any{
		"warning":      "PUBLIC TEST VECTORS. Every secret here is derived from a public label or printed in a standard. Never use any of them for anything real.",
		"generated_by": "payments/platform/cmd/conformance",
	}

	// BIP-340: signatures with explicit auxiliary randomness.
	var sigs []map[string]string
	for _, label := range []string{"bip340/0", "bip340/1", "bip340/2"} {
		k := testKey(label)
		msg, aux := det(label+"/message"), det(label+"/aux")
		var a [32]byte
		copy(a[:], aux)
		sig, err := schnorr.Sign(k.Secret, msg, schnorr.CustomNonce(a))
		must(err)
		sigs = append(sigs, map[string]string{"secret": k.SecretHex(), "pubkey": k.PubHex, "aux": hex.EncodeToString(aux),
			"message": hex.EncodeToString(msg), "signature": hex.EncodeToString(sig.Serialize())})
	}
	v["bip340"] = sigs

	// Test keys: secret = SHA-256("goonerspay-spec/test-key/" + role), with npub and nsec.
	var keys []map[string]string
	for _, role := range []string{"merchant-root", "merchant-device-android", "merchant-device-ios"} {
		k := testKey(role)
		npub, _ := nostr.EncodeNpub(k.PubHex)
		nsec, _ := nostr.EncodeNsec(k.Secret.Serialize())
		keys = append(keys, map[string]string{"role": role, "secret": k.SecretHex(), "pubkey": k.PubHex, "npub": npub, "nsec": nsec})
	}
	v["test_keys"] = keys

	// NIP-01 serialization, including every escaping edge case.
	device := testKey("merchant-device-android")
	var events []map[string]any
	for _, c := range []struct{ name, content string }{
		{"plain", "Pagamento aprovado"},
		{"escapes", "quote \" backslash \\ newline \n return \r tab \t backspace \b formfeed \f bell \x07 unit \x1f"},
		{"unicode", "Café • R$ 129,90 • 😀 • line separator   • paragraph   • ﷽"},
		{"empty", ""},
	} {
		ev := &nostr.Event{CreatedAt: 1793275930, Kind: 7714, Tags: [][]string{{"merchant", "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P"}, {"t", c.name}}, Content: c.content}
		var a [32]byte
		copy(a[:], det("event/"+c.name))
		must(ev.Sign(device, &a))
		ser, _ := ev.Serialize()
		events = append(events, map[string]any{"name": c.name, "aux": hex.EncodeToString(a[:]), "event": ev, "serialization": string(ser)})
	}
	v["events"] = events

	// NIP-98: a login event for an exact URL, method and body.
	body := `{"dpop_jwk":{"kty":"EC","crv":"P-256","x":"f83OJ3D2xF1Bg8vub9tLe1gHMzV76e8Tus9uPHvRVEU","y":"x_FEzRu9m36HLN_tue659LNpXW6pCyStikYjKIWI5a0"}}`
	sum := sha256.Sum256([]byte(body))
	login := &nostr.Event{CreatedAt: 1793295130, Kind: mobileauth.KindHTTPAuth, Content: "",
		Tags: [][]string{{"u", "https://api.goonerspay.example/v1/auth/nostr"}, {"method", "POST"}, {"payload", hex.EncodeToString(sum[:])}}}
	var la [32]byte
	copy(la[:], det("nip98/login"))
	must(login.Sign(device, &la))
	lb, _ := json.Marshal(login)
	v["nip98"] = map[string]any{"url": "https://api.goonerspay.example/v1/auth/nostr", "method": "POST", "body": body, "aux": hex.EncodeToString(la[:]),
		"event": login, "authorization_header": "Nostr " + base64.StdEncoding.EncodeToString(lb)}

	// Step-Up: the device key signs a request of its session, and names its Idempotency-Key.
	payout := `{"quote_id":"pq_01JBK7F6G7H8J9K0M1M2N3P4Q5"}`
	psum := sha256.Sum256([]byte(payout))
	stepUp := &nostr.Event{CreatedAt: 1793295968, Kind: mobileauth.KindHTTPAuth, Content: "", Tags: [][]string{{"u", "https://api.goonerspay.example/v1/payouts"},
		{"method", "POST"}, {"payload", hex.EncodeToString(psum[:])}, {"idempotency-key", "5e1c9b0a-7f42-4d3e-9a86-2b7d1f0c4e58"}}}
	var sa [32]byte
	copy(sa[:], det("nip98/step-up"))
	must(stepUp.Sign(device, &sa))
	sb, _ := json.Marshal(stepUp)
	stepUpHeader := "Nostr " + base64.StdEncoding.EncodeToString(sb)
	_, err := mobileauth.VerifyStepUp(stepUpHeader, "POST", "https://api.goonerspay.example/v1/payouts", []byte(payout), "5e1c9b0a-7f42-4d3e-9a86-2b7d1f0c4e58", device.PubHex, time.Unix(1793295968, 0))
	must(err)
	v["step_up"] = map[string]any{"url": "https://api.goonerspay.example/v1/payouts", "method": "POST", "body": payout, "idempotency_key": "5e1c9b0a-7f42-4d3e-9a86-2b7d1f0c4e58",
		"aux": hex.EncodeToString(sa[:]), "event": stepUp, "header": stepUpHeader}

	// Standing payouts: the sentence that says what one does (docs/02 §7.3).
	to := func(keyType, key string) payments.Destination {
		return payments.Destination{Type: "pix", KeyType: keyType, Key: key}
	}
	standing := []payments.PayoutSchedule{
		{Frequency: "daily", Time: "18:00", Minimum: 100, Destination: to("email", "loja@example.com")},
		{Frequency: "monthly", Day: 5, Time: "07:30", Keep: 123_456_789, Minimum: 100, Destination: to("cpf", "52998224725")},
		{Frequency: "monthly", Day: 28, Time: "00:00", Keep: 1, Minimum: 1, Destination: to("phone", "+5511987654321")},
		{Frequency: "monthly", Day: 31, Time: "23:59", Minimum: 5_000, Destination: to("evp", "123e4567-e89b-42d3-a456-426614174000")},
	}
	for d := 1; d <= 7; d++ {
		standing = append(standing, payments.PayoutSchedule{Frequency: "weekly", Weekday: d, Time: "12:15", Keep: 20_000, Minimum: 10_000, Destination: to("cnpj", "00000000E08G12")})
	}
	var schedules []map[string]any
	for _, p := range standing {
		x := map[string]any{"frequency": p.Frequency, "time": p.Time, "keep": p.Keep, "minimum": p.Minimum, "destination": p.Destination}
		if p.Weekday > 0 {
			x["weekday"] = p.Weekday
		}
		if p.Day > 0 {
			x["day"] = p.Day
		}
		schedules = append(schedules, map[string]any{"schedule": x, "words": p.Words()})
	}
	v["payout_schedules"] = schedules

	// A partner's server signs the same payout (RFC 9421). Ed25519 has one signature for each text and
	// key, so every implementation makes these headers.
	block, _ := pem.Decode([]byte(rfc9421Key))
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	must(err)
	signer := parsed.(crypto.Signer)
	request, err := http.NewRequest("POST", "https://api.goonerspay.example/v1/payouts", strings.NewReader(payout))
	must(err)
	request.Header.Set("Idempotency-Key", "0b9f6f0e-3a51-4c7e-8d24-91f5b6a7c3d2")
	made := time.Unix(1793295968, 0)
	must(httpsig.Sign(request, []byte(payout), signer, made))
	keyID, err := httpsig.KeyID(signer.Public())
	must(err)
	proof, err := httpsig.Verify(request, request.URL, []byte(payout), map[string]crypto.PublicKey{keyID: signer.Public()}, made)
	must(err)
	v["http_signature"] = map[string]any{"private_key": rfc9421Key, "key_id": keyID, "url": request.URL.String(), "method": "POST", "body": payout,
		"idempotency_key": request.Header.Get("Idempotency-Key"), "created": made.Unix(), "base": proof.Base, "headers": map[string]string{
			"Content-Digest": request.Header.Get("Content-Digest"), "Signature-Input": request.Header.Get("Signature-Input"), "Signature": request.Header.Get("Signature")}}

	// JWK thumbprint (RFC 7638).
	jwk := mobileauth.JWK{Kty: "EC", Crv: "P-256", X: "f83OJ3D2xF1Bg8vub9tLe1gHMzV76e8Tus9uPHvRVEU", Y: "x_FEzRu9m36HLN_tue659LNpXW6pCyStikYjKIWI5a0"}
	v["jwk_thumbprint"] = map[string]any{"jwk": jwk, "thumbprint": jwk.Thumbprint()}

	// Device list (kind 17710) signed by the test root key.
	root := testKey("merchant-root")
	ios := testKey("merchant-device-ios")
	list := &nostr.Event{CreatedAt: 1793275930, Kind: mobileauth.KindDeviceAuthorization, Content: "", Tags: [][]string{
		{"v", "1"}, {"merchant", "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P"},
		{"device", device.PubHex, "android", "Caixa 1", "1793275930"}, {"device", ios.PubHex, "ios", "iPad balcão", "1793275930"}}}
	var da [32]byte
	copy(da[:], det("17710/list"))
	must(list.Sign(root, &da))
	v["device_list"] = map[string]any{"aux": hex.EncodeToString(da[:]), "event": list}

	// Canonical JSON (docs/03 §2.2): sorted keys, no whitespace, integers only, the escaping
	// of NIP-01. Values arrive in any key order; the canonical string is the same.
	var canon []map[string]any
	for _, raw := range []string{
		`{"v":1,"b":[3,1,2],"a":{"z":null,"y":true,"x":false}}`,
		`{"seq":-7,"text":"aspas \" barra \\ nova\nlinha \t tab \u0001 ctl","ação":"São Paulo – R$ 1.299,90"}`,
		`{"nested":{"k2":{"b":2,"a":1},"k1":[{"d":4,"c":3}]},"empty_obj":{},"empty_arr":[]}`,
	} {
		var val any
		must(json.Unmarshal([]byte(raw), &val))
		c, err := nostr.CanonicalJSON(val)
		must(err)
		canon = append(canon, map[string]any{"json": raw, "canonical": c})
	}
	v["canonical_json"] = canon

	// A terminal journal (kind 7714): hash-chained entries signed by the device key. After the
	// tap come three written without a connection (a Pix code of the phone's own, a cash sale, and
	// the same sale undone), then what the phone finds once it is back: the payment of that code.
	var chain []map[string]any
	prev := any(nil)
	brl := func(centavos int64) map[string]any {
		return map[string]any{"value": centavos, "currency": "BRL", "exponent": 2}
	}
	for i, f := range []map[string]any{
		{"type": "session_start", "local_time": "2026-10-29T14:30:00-03:00"},
		{"type": "tap_started", "payment_intent_id": "pi_01JBK3Z9Y8X7W6V5T4S3R2Q1P0", "terminal_id": "TP000418", "amount": brl(12990), "local_time": "2026-10-29T14:42:09-03:00"},
		{"type": "pix_static_shown", "txid": "GPA43WG9TM7C7K3M9QZ2AB", "amount": brl(4500), "local_time": "2026-10-29T14:51:30-03:00"},
		{"type": "cash_sale", "amount": brl(1250), "local_time": "2026-10-29T14:53:02-03:00"},
		{"type": "cash_sale_voided", "local_time": "2026-10-29T14:53:09-03:00"},
		{"type": "auth_result", "payment_intent_id": "pi_01JBK4QF2M9V7T3X5R8N0C6HDA", "amount": brl(4500), "result": "approved", "txid": "GPA43WG9TM7C7K3M9QZ2AB", "local_time": "2026-10-29T14:58:40-03:00"},
	} {
		f["v"], f["seq"], f["prev"], f["app"] = 1, i+1, prev, map[string]any{"version": "0.1.0"}
		if f["type"] == "cash_sale_voided" {
			f["voids"] = prev
		}
		content, err := nostr.CanonicalJSON(f)
		must(err)
		at, err := time.Parse(time.RFC3339, f["local_time"].(string))
		must(err)
		ev := &nostr.Event{CreatedAt: at.Unix(), Kind: 7714, Tags: [][]string{{"merchant", root.PubHex}}, Content: content}
		var a [32]byte
		copy(a[:], det(fmt.Sprintf("journal/%d", i+1)))
		must(ev.Sign(device, &a))
		chain = append(chain, map[string]any{"fields": f, "aux": hex.EncodeToString(a[:]), "event": ev})
		prev = ev.ID
	}
	// Certificate pins: SHA-256 of the SubjectPublicKeyInfo, from the key as Apple's Security
	// framework exports it (X9.63 point for EC, PKCS#1 for RSA).
	var pins []map[string]any
	for _, k := range []struct {
		typ  string
		bits int
		seed string
	}{{"ec", 256, "pin/p256"}, {"ec", 384, "pin/p384"}, {"rsa", 2048, "pin/rsa2048"}} {
		var pub any
		var external []byte
		switch k.typ {
		case "ec":
			// A fixed scalar: ecdsa.GenerateKey is deliberately not reproducible.
			curve, scalar := ecdh.P256(), det(k.seed)
			if k.bits == 384 {
				curve, scalar = ecdh.P384(), append(det(k.seed), det(k.seed + "/2")[:16]...)
			}
			key, err := curve.NewPrivateKey(scalar)
			must(err)
			pub = key.PublicKey()
			external = key.PublicKey().Bytes()
		case "rsa":
			// A fixed modulus: RSA generation is not reproducible from a seed in Go.
			n := new(big.Int).SetBytes(append([]byte{0xc0}, det(k.seed + "/modulus")[1:]...))
			for i := 1; i < 8; i++ {
				n = n.Lsh(n, 256).Or(n, new(big.Int).SetBytes(det(fmt.Sprintf("%s/modulus/%d", k.seed, i))))
			}
			rpub := &rsa.PublicKey{N: n, E: 65537}
			pub = rpub
			external = x509.MarshalPKCS1PublicKey(rpub)
		}
		spki, err := x509.MarshalPKIXPublicKey(pub)
		must(err)
		sum := sha256.Sum256(spki)
		pins = append(pins, map[string]any{"type": k.typ, "bits": k.bits, "external": hex.EncodeToString(external), "pin": "sha256/" + base64.StdEncoding.EncodeToString(sum[:])})
	}
	v["spki_pins"] = pins

	// The challenge an Android app passes to setAttestationChallenge for its DPoP key.
	v["key_attestation_challenge"] = map[string]any{"device_pubkey": device.PubHex, "challenge": hex.EncodeToString(attest.Challenge(device.PubHex))}

	// What an iPhone attests with App Attest: its device key and the platform's one-time challenge.
	challenge := strings.Repeat("0123456789abcdef", 4)
	v["app_attest_client_data"] = map[string]any{"device_pubkey": device.PubHex, "challenge": challenge, "client_data": attest.AppAttestClientData(device.PubHex, challenge)}

	v["journal"] = map[string]any{"device_role": "merchant-device-android", "root_role": "merchant-root", "entries": chain}

	// What a shop signs for everybody (docs/03 §4.5), made of what the API says: a phone signs its payment
	// links, the root key its profile.
	platform := testKey("platform-receipts")
	var links, profiles []map[string]any
	for i, l := range []payments.PaymentLink{
		{ID: "plink_01JBK9V2X4Z6B8D0F2H4K6M8P0", Title: "Cappuccino", Amount: 990, URL: "cappuccino"},
		{ID: "plink_01JBK9W4Y6A8C0E2G4J6M8P0R2", Title: "Encomenda: bolo de aniversário", Amount: 12990, URL: "k7m2q9x4tz", SingleUse: true, ExpiresAt: "2026-11-05T17:42:10Z"},
		{ID: "plink_01JBK9X5Z7B9D1F3H5K7M9P1R3", Title: `Festa "junina" \ 2ª edição`, Amount: 123456789, URL: "festa-junina-2-edicao-2", ExpiresAt: "2027-07-01T02:59:59Z"},
		{ID: "plink_01JBK9Y6A8C0E2G4J6M8P0R2T4", Title: "Bala", Amount: 5, URL: "bala"},
	} {
		l.Object, l.MerchantID, l.Status, l.Currency = "payment_link", "mer_01JB8Z2K5D6F7G8H9J0K1M2N3P", "open", "BRL"
		l.URL, l.CreatedBy, l.CreatedAt = "https://pay.goonerspay.example/l/cafe-aurora/"+l.URL, "device:dev_01JB8ZC3E4F5G6H7J8K9M0N1P2", "2026-10-29T12:12:20Z"
		ev, err := l.Unsigned(root.PubHex)
		must(err)
		ev.CreatedAt = 1793275940
		var a [32]byte
		copy(a[:], det(fmt.Sprintf("payment-link/%d", i)))
		must(ev.Sign(device, &a))
		links = append(links, map[string]any{"link": l, "aux": hex.EncodeToString(a[:]), "event": ev})
	}
	for i, p := range []payments.ProfileContent{
		{DisplayName: "Café Aurora", NIP05: "cafe-aurora@api.goonerspay.example", CNPJ: "12.345.678/0001-95", City: "São Paulo", Methods: []string{"card_present", "pix", "payment_link"},
			Receipts: payments.ProfileReceipts{Relays: []string{"wss://relay.goonerspay.example", "wss://relay2.goonerspay.example"}}},
		{DisplayName: `Zé "do" Pão`, NIP05: "loja-x7k2@api.goonerspay.example", Methods: []string{}, Receipts: payments.ProfileReceipts{Relays: []string{}}},
	} {
		p.V, p.Receipts.Signer = 1, platform.PubHex
		ev, err := p.Unsigned()
		must(err)
		ev.CreatedAt = 1793275940
		var a [32]byte
		copy(a[:], det(fmt.Sprintf("profile/%d", i)))
		must(ev.Sign(root, &a))
		profiles = append(profiles, map[string]any{"profile": p, "aux": hex.EncodeToString(a[:]), "event": ev})
	}
	v["public_events"] = map[string]any{"device_role": "merchant-device-android", "root_role": "merchant-root", "links": links, "profiles": profiles}

	// The on-device fraud model (docs/07 §3): its weights and scores, which the platform
	// recomputes from the signal codes.
	all := make([]string, 0, len(risk.DeviceWeights))
	for k := range risk.DeviceWeights {
		all = append(all, k)
	}
	sort.Strings(all)
	var riskCases []map[string]any
	for _, sigs := range [][]string{
		{}, {"not_a_signal"}, {"debugger", "debugger"}, {"debugger", "root_indicators"}, {"just_under_limit", "repeated_amount"},
		{"developer_options", "adb_enabled", "repeated_amount", "just_under_limit"}, {"fast_amount_to_tap", "tap_burst", "decline_streak"},
		{"accessibility_service", "overlay_active", "screen_captured", "unknown"}, all,
	} {
		m, top := risk.DeviceScore(sigs)
		riskCases = append(riskCases, map[string]any{"signals": nonNil(sigs), "score_milli": m, "sent": nonNil(top)})
	}
	v["device_risk"] = map[string]any{"model": risk.DeviceModel, "max_signals": risk.MaxDeviceSignals, "weights": risk.DeviceWeights, "cases": riskCases}

	// The sandbox card format (carddata.DevFormat) with a fixed nonce.
	key, nonce := det("dev-card/key"), det("dev-card/nonce")[:12]
	card := carddata.Card{PAN: "4111111111111111", Expiry: "2911", AID: "A0000000031010", EMVHex: "9F2608A1B2C3D4E5F607089F2701809F3704C0FFEE11"}
	pt, _ := json.Marshal(card)
	blk, _ := aes.NewCipher(key)
	g, _ := cipher.NewGCM(blk)
	ksn := "FFFF9876543210E00001"
	blob := g.Seal(append([]byte{}, nonce...), nonce, pt, []byte(ksn))
	v["dev_card"] = map[string]any{"format": carddata.DevFormat, "key": hex.EncodeToString(key), "ksn": ksn, "nonce": hex.EncodeToString(nonce),
		"plaintext": string(pt), "ciphertext_base64": base64.StdEncoding.EncodeToString(blob)}

	// BR Codes (Pix): the apps decode and check what the platform returns.
	var codes []map[string]any
	for _, p := range []brcode.Payload{
		{Dynamic: true, URL: "pix.goonerspay.example/qr/v2/9d36b84fc70b478fb95c12729b90ca25", Amount: "129.90", MerchantName: "CAFE AURORA", MerchantCity: "SAO PAULO"},
		{Key: "12345678000195", Amount: "23.90", MerchantName: "CAFE AURORA", MerchantCity: "SAO PAULO", TxID: "MESA4"},
	} {
		c, err := brcode.Encode(p)
		must(err)
		codes = append(codes, map[string]any{"code": c, "dynamic": p.Dynamic, "url": p.URL, "key": p.Key, "amount": p.Amount,
			"merchant_name": p.MerchantName, "merchant_city": p.MerchantCity})
	}
	v["brcode"] = codes

	// Static codes the phones make themselves, from GET /v1/merchants/{id}/pix-code. The first is
	// the example of the Banco Central's manual (Manual de Padrões para Iniciação do Pix, 2.11.0).
	const shopKey = "5f84a4c5-c5cb-4599-9f13-7eb4d419dacc"
	var static []map[string]any
	for _, c := range []struct {
		key, description, name, city, txid string
		centavos                           int64 // 0: the customer types it
	}{
		{"123e4567-e12b-12d1-a456-426655440000", "", "Fulano de Tal", "BRASILIA", "***", 0},
		{shopKey, "Cafe Aurora", "Cafe Aurora", "Sao Paulo", "GPA43WG9TM7C", 0},
		{shopKey, "Cafe Aurora", "Cafe Aurora", "Sao Paulo", "GPA43WG9TM7C7K3M9QZ2AB", 4500},
		{shopKey, "Mercearia e Padaria Sao Judas Tadeu L", "Mercearia e Padaria Sao J", "Pindamonhangaba", "GPQ7Z2M0C1XKABCDEFGHJKMNP", 123456789},
		{"12345678000195", "", "LOJA", "BRASIL", "GPQ7Z2M0C1XK0", 5},
	} {
		p := brcode.Payload{Key: c.key, Description: c.description, MerchantName: c.name, MerchantCity: c.city, TxID: c.txid}
		if c.centavos > 0 {
			p.Amount = fmt.Sprintf("%d.%02d", c.centavos/100, c.centavos%100)
		}
		code, err := brcode.Encode(p)
		must(err)
		static = append(static, map[string]any{"key": c.key, "description": c.description, "merchant_name": c.name, "merchant_city": c.city,
			"txid": c.txid, "centavos": c.centavos, "code": code})
	}
	v["static_codes"] = static

	// Money: centavos to the display form both apps use (no locale data: NBSP after R$,
	// "." for thousands, "," for cents, a minus sign before R$).
	var money []map[string]any
	for _, c := range []int64{0, 5, 99, 100, 12990, 100000, 184220, 123456789, -12990, 999999999999} {
		money = append(money, map[string]any{"centavos": c, "display": formatBRL(c)})
	}
	v["money"] = money

	b, err := json.MarshalIndent(v, "", "  ")
	must(err)
	must(os.WriteFile(*out, append(b, '\n'), 0o644)) // #nosec G306 -- public test vectors
}

// formatBRL is the reference display format for amounts.
func formatBRL(c int64) string {
	neg := c < 0
	if neg {
		c = -c
	}
	reais := fmt.Sprint(c / 100)
	var grouped []byte
	for i, d := range []byte(reais) {
		if i > 0 && (len(reais)-i)%3 == 0 {
			grouped = append(grouped, '.')
		}
		grouped = append(grouped, d)
	}
	s := fmt.Sprintf("R$ %s,%02d", grouped, c%100)
	if neg {
		s = "-" + s
	}
	return s
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
