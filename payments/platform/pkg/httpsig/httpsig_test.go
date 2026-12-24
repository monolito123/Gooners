package httpsig

import (
	"bufio"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The keys of RFC 9421 appendix B.1.3 and B.1.4.
const (
	p256Public = `-----BEGIN PUBLIC KEY-----
MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEqIVYZVLCrPZHGHjP17CTW0/+D9Lf
w0EkjqF7xB4FivAxzic30tMM4GF+hR6Dxh71Z50VGGdldkkDXZCnTNnoXQ==
-----END PUBLIC KEY-----`
	ed25519Public = `-----BEGIN PUBLIC KEY-----
MCowBQYDK2VwAyEAJrQLj5P/89iXES9+vFgrIy29clF9CC/oPPsw3c5D0bs=
-----END PUBLIC KEY-----`
	ed25519Private = `-----BEGIN PRIVATE KEY-----
MC4CAQAwBQYDK2VwBCIEIJ+DYvh6SEqVTm50DFtMDoQikTmiCqirVv9mWG9qfSnF
-----END PRIVATE KEY-----`
)

func public(t *testing.T, text string) crypto.PublicKey {
	t.Helper()
	k, err := ParsePublicKey([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// message reads a request as RFC 9421 prints it, its lines continued with "\" (RFC 8792).
func message(t *testing.T, text string) *http.Request {
	t.Helper()
	lines := strings.Split(strings.ReplaceAll(text, "\n   ", "\n"), "\n")
	joined := ""
	for i, l := range lines {
		l = strings.TrimSpace(l)
		if s, more := strings.CutSuffix(l, `\`); more {
			joined += s
		} else if joined += l; i < len(lines)-1 {
			joined += "\r\n"
		}
	}
	r, err := http.ReadRequest(bufio.NewReader(strings.NewReader(joined + "\r\n\r\n")))
	if err != nil {
		t.Fatalf("%v in\n%s", err, joined)
	}
	r.URL.Scheme, r.URL.Host = "https", r.Host
	return r
}

// holds says whether a request's signature is the key's, whatever it covers and whenever it was made.
func holds(t *testing.T, r *http.Request, key crypto.PublicKey) (string, bool) {
	t.Helper()
	ins, err := parseDictionary(r.Header.Values("Signature-Input"))
	if err != nil {
		t.Fatal(err)
	}
	sigs, err := parseDictionary(r.Header.Values("Signature"))
	if err != nil || len(ins) != 1 || len(sigs) != 1 || ins[0].key != sigs[0].key {
		t.Fatalf("%v %v %v", ins, sigs, err)
	}
	in, err := ins[0].input()
	if err != nil {
		t.Fatal(err)
	}
	base, err := in.base(r, r.URL)
	if err != nil {
		t.Fatal(err)
	}
	return base, check(key, base, sigs[0].bytes)
}

// The test cases of RFC 9421 appendix B that sign requests with these two algorithms.
func TestTheStandardsOwnRequests(t *testing.T) {
	b26 := message(t, `POST /foo?param=Value&Pet=dog HTTP/1.1
   Host: example.com
   Date: Tue, 20 Apr 2021 02:07:55 GMT
   Content-Type: application/json
   Content-Length: 18
   Signature-Input: sig-b26=("date" "@method" "@path" "@authority" \
     "content-type" "content-length");created=1618884473\
     ;keyid="test-key-ed25519"
   Signature: sig-b26=:wqcAqbmYJ2ji2glfAMaRy4gruYYnx2nEFN2HN6jrnDnQCK1\
     u02Gb04v9EDgwUPiu4A0w6vuQv5lIp5WPpBKRCw==:`)
	b26.Header.Set("Content-Length", "18") // net/http keeps it elsewhere
	base, ok := holds(t, b26, public(t, ed25519Public))
	if want := `"date": Tue, 20 Apr 2021 02:07:55 GMT
"@method": POST
"@path": /foo
"@authority": example.com
"content-type": application/json
"content-length": 18
"@signature-params": ("date" "@method" "@path" "@authority" "content-type" "content-length");created=1618884473;keyid="test-key-ed25519"`; base != want {
		t.Errorf("B.2.6: the base is\n%s\nwant\n%s", base, want)
	}
	if !ok {
		t.Error("B.2.6 does not verify")
	}
	if _, ok := holds(t, b26, public(t, p256Public)); ok {
		t.Error("B.2.6 verifies with another key")
	}

	b3 := message(t, `POST /foo?param=Value&Pet=dog HTTP/1.1
   Host: service.internal.example
   Date: Tue, 20 Apr 2021 02:07:55 GMT
   Content-Type: application/json
   Content-Length: 18
   Client-Cert: :MIIBqDCCAU6gAwIBAgIBBzAKBggqhkjOPQQDAjA6MRswGQYDVQQKD\
     BJMZXQncyBBdXRoZW50aWNhdGUxGzAZBgNVBAMMEkxBIEludGVybWVkaWF0ZSBDQT\
     AeFw0yMDAxMTQyMjU1MzNaFw0yMTAxMjMyMjU1MzNaMA0xCzAJBgNVBAMMAkJDMFk\
     wEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE8YnXXfaUgmnMtOXU/IncWalRhebrXmck\
     C8vdgJ1p5Be5F/3YC8OthxM4+k1M6aEAEFcGzkJiNy6J84y7uzo9M6NyMHAwCQYDV\
     R0TBAIwADAfBgNVHSMEGDAWgBRm3WjLa38lbEYCuiCPct0ZaSED2DAOBgNVHQ8BAf\
     8EBAMCBsAwEwYDVR0lBAwwCgYIKwYBBQUHAwIwHQYDVR0RAQH/BBMwEYEPYmRjQGV\
     4YW1wbGUuY29tMAoGCCqGSM49BAMCA0gAMEUCIBHda/r1vaL6G3VliL4/Di6YK0Q6\
     bMjeSkC3dFCOOB8TAiEAx/kHSB4urmiZ0NX5r5XarmPk0wmuydBVoU4hBVZ1yhk=:
   Signature-Input: ttrp=("@path" "@query" "@method" "@authority" \
     "client-cert");created=1618884473;keyid="test-key-ecc-p256"
   Signature: ttrp=:xVMHVpawaAC/0SbHrKRs9i8I3eOs5RtTMGCWXm/9nvZzoHsIg6\
     Mce9315T6xoklyy0yzhD9ah4JHRwMLOgmizw==:`)
	if base, ok := holds(t, b3, public(t, p256Public)); !ok {
		t.Errorf("B.3 does not verify:\n%s", base)
	}

	// B.4: what a proxy may change, and what breaks the signature.
	const signed = `
   Signature-Input: transform=("@method" "@path" "@authority" \
     "accept");created=1618884473;keyid="test-key-ed25519"
   Signature: transform=:ZT1kooQsEHpZ0I1IjCqtQppOmIqlJPeo7DHR3SoMn0s5J\
     Z1eRGS0A+vyYP9t/LXlh5QMFFQ6cpLt2m0pmj3NDA==:`
	for name, c := range map[string]struct {
		head string
		ok   bool
	}{
		"as signed": {`GET /demo?name1=Value1&Name2=value2 HTTP/1.1
   Host: example.org
   Date: Fri, 15 Jul 2022 14:24:55 GMT
   Accept: application/json
   Accept: */*`, true},
		"a header and a parameter more": {`GET /demo?name1=Value1&Name2=value2&param=added HTTP/1.1
   Host: example.org
   Date: Fri, 15 Jul 2022 14:24:55 GMT
   Accept: application/json
   Accept: */*
   Accept-Language: en-US,en;q=0.5`, true},
		"one line for the two": {`GET /demo?name1=Value1&Name2=value2 HTTP/1.1
   Host: example.org
   Referer: https://developer.example.org/demo
   Accept: application/json, */*`, true},
		"another order of the headers": {`GET /demo?name1=Value1&Name2=value2 HTTP/1.1
   Accept: application/json
   Accept: */*
   Date: Fri, 15 Jul 2022 14:24:55 GMT
   Host: example.org`, true},
		"another method and host": {`POST /demo?name1=Value1&Name2=value2 HTTP/1.1
   Host: example.com
   Date: Fri, 15 Jul 2022 14:24:55 GMT
   Accept: application/json
   Accept: */*`, false},
		"another order of the values": {`GET /demo?name1=Value1&Name2=value2 HTTP/1.1
   Host: example.org
   Date: Fri, 15 Jul 2022 14:24:55 GMT
   Accept: */*
   Accept: application/json`, false},
	} {
		if base, ok := holds(t, message(t, c.head+signed), public(t, ed25519Public)); ok != c.ok {
			t.Errorf("B.4, %s: verifies %v, want %v:\n%s", name, ok, c.ok, base)
		}
	}
}

var at = time.Unix(1790000000, 0)

// signed is a payout signed with a new key.
func signed(t *testing.T, key crypto.Signer) (*http.Request, []byte, map[string]crypto.PublicKey) {
	t.Helper()
	body := []byte(`{"quote_id":"pq_01JBK7F6G7H8J9K0M1M2N3P4Q5"}`)
	r, err := http.NewRequest("POST", "https://API.goonerspay.example:443/v1/payouts", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Idempotency-Key", "8f14e45f-ceea-467f-a0e6-0f3a1b2c3d4e")
	if err := Sign(r, body, key, at); err != nil {
		t.Fatal(err)
	}
	id, err := KeyID(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	return r, body, map[string]crypto.PublicKey{id: key.Public()}
}

func newKeys(t *testing.T) map[string]crypto.Signer {
	t.Helper()
	_, ed, err1 := ed25519.GenerateKey(rand.Reader)
	ec, err2 := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err := errors.Join(err1, err2); err != nil {
		t.Fatal(err)
	}
	return map[string]crypto.Signer{"ed25519": ed, "ecdsa-p256-sha256": ec}
}

var published = &url.URL{Scheme: "https", Host: "api.goonerspay.example", Path: "/v1/payouts"}

func TestSignAndVerify(t *testing.T) {
	for alg, key := range newKeys(t) {
		r, body, keys := signed(t, key)
		s, err := Verify(r, published, body, keys, at.Add(4*time.Minute))
		if err != nil {
			t.Fatalf("%s: %v", alg, err)
		}
		if keys[s.KeyID] == nil || len(s.Value) != 64 || !check(key.Public(), s.Base, s.Value) {
			t.Errorf("%s: %+v", alg, s)
		}
		want := "\"@method\": POST\n\"@authority\": api.goonerspay.example\n\"@path\": /v1/payouts\n\"content-digest\": " + Digest(body) +
			"\n\"idempotency-key\": 8f14e45f-ceea-467f-a0e6-0f3a1b2c3d4e\n\"@signature-params\": (\"@method\" \"@authority\" \"@path\" \"content-digest\" \"idempotency-key\");created=1790000000;keyid=\"" + s.KeyID + `"`
		if s.Base != want {
			t.Errorf("%s: the base is\n%s\nwant\n%s", alg, s.Base, want)
		}
		if got, _ := Algorithm(key.Public()); got != alg {
			t.Errorf("algorithm %q, want %q", got, alg)
		}
	}
}

func TestWhatDoesNotVerify(t *testing.T) {
	keys := newKeys(t)
	key := keys["ed25519"]
	otherKey, _ := KeyID(keys["ecdsa-p256-sha256"].Public())
	_, _, known := signed(t, key)
	id, _ := KeyID(key.Public())
	sub := func(name, old, new string) func(*http.Request) {
		return func(r *http.Request) {
			v := r.Header.Get(name)
			if !strings.Contains(v, old) {
				t.Fatalf("%s has no %q: %s", name, old, v)
			}
			r.Header.Set(name, strings.Replace(v, old, new, 1))
		}
	}
	base := new(MismatchError)
	for name, c := range map[string]struct {
		change func(*http.Request)
		body   string // instead of the one signed
		target string // instead of the one signed
		now    time.Time
		want   string // in the error; "mismatch" is a MismatchError
	}{
		"nothing sent":                {change: func(r *http.Request) { r.Header.Del("Signature"); r.Header.Del("Signature-Input") }, want: ErrUnsigned.Error()},
		"no input":                    {change: func(r *http.Request) { r.Header.Del("Signature-Input") }, want: ErrUnsigned.Error()},
		"no value":                    {change: func(r *http.Request) { r.Header.Del("Signature") }, want: "signature sig1: no value with this label in Signature"},
		"another label":               {change: sub("Signature", "sig1", "sig2"), want: "signature sig1: no value with this label in Signature"},
		"another body":                {body: `{"quote_id":"pq_01JBK7F6G7H8J9K0M1M2N3P4Q6"}`, want: "Content-Digest: the sha-256 is not the one of the body received (44 bytes)"},
		"another body and its digest": {body: "{}", change: func(r *http.Request) { r.Header.Set("Content-Digest", Digest([]byte("{}"))) }, want: "mismatch"},
		"no digest":                   {change: func(r *http.Request) { r.Header.Del("Content-Digest") }, want: "Content-Digest: a sha-256 or sha-512 of the body is needed, also of an empty one"},
		"a digest nobody checks":      {change: func(r *http.Request) { r.Header.Set("Content-Digest", "md5=:1B2M2Y8AsgTpgAmY7PhCfg==:") }, want: "Content-Digest: a sha-256 or sha-512 of the body is needed, also of an empty one"},
		"another idempotency key":     {change: func(r *http.Request) { r.Header.Set("Idempotency-Key", "another-one") }, want: "mismatch"},
		"another path":                {target: "https://api.goonerspay.example/v1/crypto/withdrawals", want: "mismatch"},
		"another host":                {target: "https://api.sandbox.goonerspay.example/v1/payouts", want: "mismatch"},
		"another method":              {change: func(r *http.Request) { r.Method = "PUT" }, want: "mismatch"},
		"a query nobody signed":       {target: "https://api.goonerspay.example/v1/payouts?x=1", want: `signature sig1: it does not cover "@query", and the request has one`},
		"too late":                    {now: at.Add(5*time.Minute + time.Second), want: "signature sig1: made at 2026-09-21T14:13:20Z, more than 5m0s from this server's clock (2026-09-21T14:18:21Z)"},
		"too early":                   {now: at.Add(-5*time.Minute - time.Second), want: "signature sig1: made at 2026-09-21T14:13:20Z, more than 5m0s from this server's clock (2026-09-21T14:08:19Z)"},
		"another time":                {change: sub("Signature-Input", "1790000000", "1790000001"), want: "mismatch"},
		"no time":                     {change: sub("Signature-Input", ";created=1790000000", ""), want: "signature sig1: it has no creation time (created)"},
		"expired":                     {change: sub("Signature-Input", ";keyid", ";expires=1790000000;keyid"), want: "signature sig1: it expired at 2026-09-21T14:13:20Z"},
		"an unknown key":              {change: sub("Signature-Input", id, otherKey), want: `signature sig1: no active signing key has the ID "` + otherKey + `"`},
		"no key":                      {change: sub("Signature-Input", `;keyid="`+id+`"`, ""), want: `signature sig1: no active signing key has the ID ""`},
		"another algorithm":           {change: sub("Signature-Input", ";keyid", `;alg="hmac-sha256";keyid`), want: `signature sig1: alg is "hmac-sha256", but the key ` + id + ` is ed25519`},
		"less covered":                {change: sub("Signature-Input", ` "idempotency-key"`, ""), want: `signature sig1: it does not cover "idempotency-key"`},
		"something covered twice":     {change: sub("Signature-Input", `"@path"`, `"@path" "@path"`), want: `signature sig1: it covers "@path" twice`},
		"a header that is missing":    {change: sub("Signature-Input", `"@path"`, `"@path" "date"`), want: `signature sig1: it covers "date", and the request has no such header`},
		"an unknown component":        {change: sub("Signature-Input", `"@path"`, `"@path" "@status"`), want: `signature sig1: this service does not know the component "@status"`},
		"a component's parameter":     {change: sub("Signature-Input", `"content-digest"`, `"content-digest";sf`), want: `Signature-Input: this service takes no parameters on a component ("content-digest")`},
		"an unknown parameter":        {change: sub("Signature-Input", ";keyid", ";critical;keyid"), want: `signature sig1: this service does not know the parameter "critical"`},
		"a time that is a string":     {change: sub("Signature-Input", "=1790000000", `="1790000000"`), want: `signature sig1: the parameter "created" has a value of another kind`},
		"two keys":                    {change: sub("Signature-Input", ";keyid", `;keyid="a";keyid`), want: `signature sig1: the parameter "keyid" comes twice`},
		"the same label twice":        {change: func(r *http.Request) { r.Header.Add("Signature-Input", r.Header.Get("Signature-Input")) }, want: `Signature-Input: "sig1" comes twice`},
		"a short signature":           {change: func(r *http.Request) { r.Header.Set("Signature", "sig1=:AAAA:") }, want: "mismatch"},
	} {
		r, body, _ := signed(t, key)
		if c.change != nil {
			c.change(r)
		}
		if c.body != "" {
			body = []byte(c.body)
		}
		target := published
		if c.target != "" {
			target, _ = url.Parse(c.target)
		}
		if c.now.IsZero() {
			c.now = at
		}
		_, err := Verify(r, target, body, known, c.now)
		switch {
		case err == nil:
			t.Errorf("%s: it verifies", name)
		case c.want == "mismatch":
			if !errors.As(err, &base) || !strings.HasPrefix(base.Base, `"@method": `) || base.KeyID != id {
				t.Errorf("%s: %v", name, err)
			}
		case err.Error() != c.want:
			t.Errorf("%s: %q, want %q", name, err, c.want)
		}
	}

	// A proxy's own signature beside the partner's changes nothing, whichever comes first.
	r, body, _ := signed(t, key)
	r.Header.Set("Signature-Input", `proxy=("@method");created=1790000000;keyid="ours", `+r.Header.Get("Signature-Input"))
	r.Header.Add("Signature", "proxy=:AAAA:")
	if _, err := Verify(r, published, body, known, at); err != nil {
		t.Errorf("with another signature: %v", err)
	}
	// The whole address covers host and path; a query it holds is covered too.
	r, _, _ = signed(t, key)
	r.URL.RawQuery = "a=1"
	in := input{components: []string{"@method", "@target-uri", "content-digest", "idempotency-key"}, params: []param{{"keyid", id}, {"created", at.Unix()}, {"tag", `a "b" \c`}}}
	b, err := in.base(r, r.URL)
	if err != nil || !strings.Contains(b, "\n\"@target-uri\": https://api.goonerspay.example/v1/payouts?a=1\n") || !strings.HasSuffix(b, `;tag="a \"b\" \\c"`) {
		t.Fatalf("%v\n%s", err, b)
	}
	sig, _ := sign(key, b)
	r.Header.Set("Signature-Input", "  whole="+strings.ReplaceAll(in.String(), `" "`, `"   "`))
	r.Header.Set("Signature", "whole=:"+base64.StdEncoding.EncodeToString(sig)+":")
	target := *published
	target.RawQuery = "a=1"
	if _, err := Verify(r, &target, body, known, at); err != nil {
		t.Errorf("with the whole address: %v", err)
	}
}

func TestDictionaries(t *testing.T) {
	for text, want := range map[string]string{
		`sig1=("a" "b");created=1`:      "",
		`sig1=( "a"  "b" );created=1`:   "",
		`a=(), b=:AA==:;x;y=tok;z=?1`:   "",
		`a=:AA==:,	b=:AA==:`:            "",
		`a=:AA==:,`:                     "it ends where a name was expected",
		`a=:AA==: b=:AA==:`:             `, was expected before "b=:AA==:"`,
		`a=:AA==`:                       "a byte sequence does not end: it stands between two colons",
		`a=:A!==:`:                      "a byte sequence is not base64",
		`A=:AA==:`:                      `a name was expected before "A=:AA==:"`,
		`a`:                             "it ends where = was expected",
		`a=1`:                           `a list or a byte sequence was expected before "1"`,
		`a=("a"`:                        `it ends where " was expected`,
		`a=("a""b")`:                    `a space was expected before "\"b\")"`,
		`a=("a`:                         "a string does not end",
		`a=("a\x")`:                     `a \ in a string stands before " or \ only`,
		"a=(\"a\u00e9\")":               "a string holds printable ASCII only",
		`a=();created=1234567890123456`: "a number is a whole one of up to 15 digits",
		`a=();created=1.5`:              "a number is a whole one of up to 15 digits",
		`a=();created=`:                 "it ends where a value was expected",
		`a=();=1`:                       `a name was expected before "=1"`,
		`a=();nonce="x`:                 "a string does not end",
		`a=();nonce=:x:`:                "a byte sequence is not base64",
	} {
		got := ""
		if _, err := parseDictionary([]string{text}); err != nil {
			got = err.Error()
		}
		if got != want {
			t.Errorf("%s: %q, want %q", text, got, want)
		}
	}
	ms, err := parseDictionary([]string{`b=("x\\\"y")`, `a=:/+8=:;created=-7`})
	if err != nil || len(ms) != 2 || ms[0].key != "b" || ms[0].list[0] != `x\"y` || string(ms[1].bytes) != "\xff\xef" || ms[1].params[0].value != int64(-7) {
		t.Errorf("%+v %v", ms, err)
	}
}

func TestKeys(t *testing.T) {
	id, err := KeyID(public(t, ed25519Public))
	if err != nil || id != "sig_34571606cb7a0d71be377e671ddcccae" {
		t.Errorf("KeyID %q %v", id, err)
	}
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKIXPublicKey(&other.PublicKey)
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	der384, _ := x509.MarshalPKIXPublicKey(&p384.PublicKey)
	block := func(kind string, b []byte) string {
		return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: b}))
	}
	for text, want := range map[string]string{
		"sig_abc":                             "no PEM block: the key starts with -----BEGIN PUBLIC KEY-----",
		ed25519Private:                        "this is a private key, which never leaves its owner: have them make a new pair and send the public half",
		block("CERTIFICATE", der):             `the PEM block is "CERTIFICATE", not a PUBLIC KEY`,
		block("PUBLIC KEY", der):              "the key must be Ed25519 or ECDSA P-256",
		block("PUBLIC KEY", der384):           "the key must be Ed25519 or ECDSA P-256",
		block("PUBLIC KEY", der[:len(der)-1]): "asn1: syntax error: data truncated",
	} {
		if _, err := ParsePublicKey([]byte(text)); err == nil || err.Error() != want {
			t.Errorf("%.40s: %v, want %q", text, err, want)
		}
	}
	r, _ := http.NewRequest("POST", "https://api.goonerspay.example/v1/payouts", nil)
	if err := Sign(r, nil, p384, at); err == nil {
		t.Error("signed with a P-384 key")
	}
	if err := Sign(r, nil, newKeys(t)["ed25519"], at); err == nil || !strings.Contains(err.Error(), `"idempotency-key"`) {
		t.Errorf("signed without an Idempotency-Key: %v", err)
	}
}
