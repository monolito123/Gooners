// Package httpsig signs and checks the requests of a partner's server that send money out of a
// merchant (docs/02 §1.7): HTTP Message Signatures (RFC 9421) with Ed25519 or ECDSA P-256 keys, over
// a Content-Digest of the body (RFC 9530). A partner's Go server imports it and calls Sign.
//
// It covers what such a request needs and refuses the rest: components with parameters, signature
// parameters it does not know, other algorithms.
package httpsig

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Accept asks a client for the signature that Sign makes, as the value of Accept-Signature
// (RFC 9421 §5.1).
const Accept = `sig1=("@method" "@authority" "@path" "content-digest" "idempotency-key");created`

// Skew is how far a signature's creation time may be from the clock of whoever checks it.
const Skew = 5 * time.Minute

// covered is what Sign covers. A signature that Verify accepts covers at least as much:
// @target-uri also stands for @authority and @path.
var covered = []string{"@method", "@authority", "@path", "content-digest", "idempotency-key"}

// Algorithm names a key's algorithm as RFC 9421 §3.3 does, or fails for a key of another kind.
func Algorithm(pub crypto.PublicKey) (string, error) {
	switch k := pub.(type) {
	case ed25519.PublicKey:
		return "ed25519", nil
	case *ecdsa.PublicKey:
		if k.Curve == elliptic.P256() {
			return "ecdsa-p256-sha256", nil
		}
	}
	return "", errors.New("the key must be Ed25519 or ECDSA P-256")
}

// KeyID names a public key by its fingerprint: "sig_" and the first 32 hex digits of the SHA-256 of
// its SubjectPublicKeyInfo. Whoever has the key can compute it, so it needs no telling:
//
//	openssl pkey -pubin -in public.pem -outform DER | sha256sum | cut -c1-32
func KeyID(pub crypto.PublicKey) (string, error) {
	if _, err := Algorithm(pub); err != nil {
		return "", err
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(der)
	return "sig_" + hex.EncodeToString(h[:16]), nil
}

// ParsePublicKey reads a PEM public key.
func ParsePublicKey(text []byte) (crypto.PublicKey, error) {
	b, _ := pem.Decode(text)
	switch {
	case b == nil:
		return nil, errors.New("no PEM block: the key starts with -----BEGIN PUBLIC KEY-----")
	case strings.Contains(b.Type, "PRIVATE KEY"):
		return nil, errors.New("this is a private key, which never leaves its owner: have them make a new pair and send the public half")
	case b.Type != "PUBLIC KEY":
		return nil, fmt.Errorf("the PEM block is %q, not a PUBLIC KEY", b.Type)
	}
	pub, err := x509.ParsePKIXPublicKey(b.Bytes)
	if err != nil {
		return nil, err
	}
	_, err = Algorithm(pub)
	return pub, err
}

// Digest is the Content-Digest of a body.
func Digest(body []byte) string {
	h := sha256.Sum256(body)
	return "sha-256=:" + base64.StdEncoding.EncodeToString(h[:]) + ":"
}

// Sign adds Content-Digest, Signature-Input and Signature to a client's request, whose URL and
// Idempotency-Key are set. body is what it sends, nil for nothing.
func Sign(r *http.Request, body []byte, key crypto.Signer, now time.Time) error {
	id, err := KeyID(key.Public())
	if err != nil {
		return err
	}
	target := *r.URL
	if r.Host != "" {
		target.Host = r.Host
	}
	r.Header.Set("Content-Digest", Digest(body))
	in := input{components: covered, params: []param{{"created", now.Unix()}, {"keyid", id}}}
	base, err := in.base(r, &target)
	if err != nil {
		return err
	}
	sig, err := sign(key, base)
	if err != nil {
		return err
	}
	r.Header.Set("Signature-Input", "sig1="+in.String())
	r.Header.Set("Signature", "sig1=:"+base64.StdEncoding.EncodeToString(sig)+":")
	return nil
}

// Signature is one that Verify accepted, with all it takes to check it again.
type Signature struct {
	KeyID string `json:"key"`
	Base  string `json:"signed"` // what was signed
	Value []byte `json:"signature"`
}

// MismatchError says that a signature does not verify. Base is what it had to sign, byte for byte.
type MismatchError struct{ Label, KeyID, Base string }

func (e *MismatchError) Error() string {
	return fmt.Sprintf("signature %s does not verify with the key %s", e.Label, e.KeyID)
}

// ErrUnsigned says that a request carries no signature.
var ErrUnsigned = errors.New("the request is not signed: send Content-Digest, Signature-Input and Signature, covering what Accept-Signature names")

// Verify checks a request a server received at target, its public address, with body as it was
// sent: one signature, made now by one of keys, by their ID, over at least what Sign covers.
func Verify(r *http.Request, target *url.URL, body []byte, keys map[string]crypto.PublicKey, now time.Time) (*Signature, error) {
	inputs, sigs := r.Header.Values("Signature-Input"), r.Header.Values("Signature")
	if len(inputs) == 0 && len(sigs) == 0 {
		return nil, ErrUnsigned
	}
	ins, err := parseDictionary(inputs)
	if err != nil {
		return nil, fmt.Errorf("Signature-Input: %w", err)
	}
	values, err := parseDictionary(sigs)
	if err != nil {
		return nil, fmt.Errorf("Signature: %w", err)
	}
	if err := checkDigest(r.Header.Values("Content-Digest"), body); err != nil {
		return nil, err
	}
	var first error
	for _, in := range ins {
		s, err := verify(r, target, in, values, keys, now)
		if err == nil {
			return s, nil
		}
		if first == nil {
			first = err
		}
	}
	if first == nil {
		first = ErrUnsigned
	}
	return nil, first
}

func verify(r *http.Request, target *url.URL, m member, values []member, keys map[string]crypto.PublicKey, now time.Time) (*Signature, error) {
	fail := func(format string, args ...any) error {
		return fmt.Errorf("signature "+m.key+": "+format, args...)
	}
	in, err := m.input()
	if err != nil {
		return nil, fail("%w", err)
	}
	i := slices.IndexFunc(values, func(v member) bool { return v.key == m.key })
	if i < 0 || values[i].bytes == nil {
		return nil, fail("no value with this label in Signature")
	}
	for _, c := range covered {
		whole := (c == "@authority" || c == "@path") && slices.Contains(in.components, "@target-uri")
		if !whole && !slices.Contains(in.components, c) {
			return nil, fail("it does not cover %q", c)
		}
	}
	if target.RawQuery != "" && !slices.Contains(in.components, "@query") && !slices.Contains(in.components, "@target-uri") {
		return nil, fail(`it does not cover "@query", and the request has one`)
	}
	created, ok := in.param("created").(int64)
	if !ok {
		return nil, fail("it has no creation time (created)")
	}
	if at := time.Unix(created, 0); at.Before(now.Add(-Skew)) || at.After(now.Add(Skew)) {
		return nil, fail("made at %s, more than %s from this server's clock (%s)", at.UTC().Format(time.RFC3339), Skew, now.UTC().Format(time.RFC3339))
	}
	if expires, ok := in.param("expires").(int64); ok && now.Unix() >= expires {
		return nil, fail("it expired at %s", time.Unix(expires, 0).UTC().Format(time.RFC3339))
	}
	id, _ := in.param("keyid").(string)
	pub := keys[id]
	if pub == nil {
		return nil, fail("no active signing key has the ID %q", id)
	}
	alg, err := Algorithm(pub)
	if err != nil {
		return nil, fail("%w", err)
	}
	if named := in.param("alg"); named != nil && named != alg {
		return nil, fail("alg is %q, but the key %s is %s", named, id, alg)
	}
	base, err := in.base(r, target)
	if err != nil {
		return nil, fail("%w", err)
	}
	if !check(pub, base, values[i].bytes) {
		return nil, &MismatchError{Label: m.key, KeyID: id, Base: base}
	}
	return &Signature{KeyID: id, Base: base, Value: values[i].bytes}, nil
}

// checkDigest compares every digest the platform knows with the body, as received.
func checkDigest(header []string, body []byte) error {
	ds, err := parseDictionary(header)
	if err != nil {
		return fmt.Errorf("Content-Digest: %w", err)
	}
	known := false
	for _, d := range ds {
		var sum []byte
		switch d.key {
		case "sha-256":
			h := sha256.Sum256(body)
			sum = h[:]
		case "sha-512":
			h := sha512.Sum512(body)
			sum = h[:]
		default:
			continue
		}
		if string(sum) != string(d.bytes) {
			return fmt.Errorf("Content-Digest: the %s is not the one of the body received (%d bytes)", d.key, len(body))
		}
		known = true
	}
	if !known {
		return errors.New("Content-Digest: a sha-256 or sha-512 of the body is needed, also of an empty one")
	}
	return nil
}

// ---------------------------------------------------------------- what is signed

// input says what a signature covers, and how: a member of Signature-Input.
type input struct {
	components []string
	params     []param
}

func (in input) param(key string) any {
	for _, p := range in.params {
		if p.key == key {
			return p.value
		}
	}
	return nil
}

// String is @signature-params: the same input, serialized strictly.
func (in input) String() string {
	var b strings.Builder
	b.WriteByte('(')
	for i, c := range in.components {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(quote(c))
	}
	b.WriteByte(')')
	for _, p := range in.params {
		b.WriteString(";" + p.key + "=")
		switch v := p.value.(type) {
		case int64:
			fmt.Fprint(&b, v)
		case string:
			b.WriteString(quote(v))
		}
	}
	return b.String()
}

// base is the signature base (RFC 9421 §2.5).
func (in input) base(r *http.Request, target *url.URL) (string, error) {
	var b strings.Builder
	for i, c := range in.components {
		if slices.Contains(in.components[:i], c) {
			return "", fmt.Errorf("it covers %q twice", c)
		}
		v, err := component(c, r, target)
		if err != nil {
			return "", err
		}
		b.WriteString(quote(c) + ": " + v + "\n")
	}
	b.WriteString(`"@signature-params": ` + in.String())
	s := b.String()
	for i := range len(s) {
		if s[i] >= 0x80 {
			return "", errors.New("what it covers is not ASCII")
		}
	}
	return s, nil
}

// component is the value of a covered component (RFC 9421 §2.1 and §2.2).
func component(name string, r *http.Request, target *url.URL) (string, error) {
	path := target.EscapedPath()
	if path == "" {
		path = "/"
	}
	query := "?" + target.RawQuery
	switch name {
	case "@method":
		return r.Method, nil
	case "@scheme":
		return strings.ToLower(target.Scheme), nil
	case "@authority":
		return authority(target), nil
	case "@path":
		return path, nil
	case "@query":
		return query, nil
	case "@target-uri":
		uri := strings.ToLower(target.Scheme) + "://" + authority(target) + path
		if target.RawQuery != "" || target.ForceQuery {
			uri += query
		}
		return uri, nil
	}
	if strings.HasPrefix(name, "@") || name != strings.ToLower(name) {
		return "", fmt.Errorf("this service does not know the component %q", name)
	}
	values := r.Header.Values(name)
	if len(values) == 0 {
		return "", fmt.Errorf("it covers %q, and the request has no such header", name)
	}
	trimmed := make([]string, len(values))
	for i, v := range values {
		trimmed[i] = strings.Trim(v, " \t")
	}
	return strings.Join(trimmed, ", "), nil
}

// authority is a URL's host in lowercase, without its scheme's own port.
func authority(u *url.URL) string {
	host := strings.ToLower(u.Host)
	switch strings.ToLower(u.Scheme) {
	case "https":
		host = strings.TrimSuffix(host, ":443")
	case "http":
		host = strings.TrimSuffix(host, ":80")
	}
	return host
}

// ---------------------------------------------------------------- signatures

type ecdsaValue struct{ R, S *big.Int }

// sign makes the signature value of RFC 9421 §3.3: for ECDSA, r and s of 32 bytes each.
func sign(key crypto.Signer, base string) ([]byte, error) {
	if _, ok := key.Public().(ed25519.PublicKey); ok {
		return key.Sign(rand.Reader, []byte(base), crypto.Hash(0))
	}
	h := sha256.Sum256([]byte(base))
	der, err := key.Sign(rand.Reader, h[:], crypto.SHA256)
	if err != nil {
		return nil, err
	}
	var v ecdsaValue
	if _, err := asn1.Unmarshal(der, &v); err != nil {
		return nil, err
	}
	return append(v.R.FillBytes(make([]byte, 32)), v.S.FillBytes(make([]byte, 32))...), nil
}

func check(pub crypto.PublicKey, base string, sig []byte) bool {
	if len(sig) != 64 {
		return false
	}
	switch k := pub.(type) {
	case ed25519.PublicKey:
		return ed25519.Verify(k, []byte(base), sig)
	case *ecdsa.PublicKey:
		h := sha256.Sum256([]byte(base))
		return ecdsa.Verify(k, h[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))
	}
	return false
}
