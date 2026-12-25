// Package oidctest is a fake OpenID Connect provider for tests: discovery, a JWKS with one
// RS256 key, ID tokens signed with it, and the authorization code grant with PKCE: its
// authorization endpoint signs in User at once (the browser is redirected back with a code)
// and its token endpoint trades the code for an ID token, as a real provider would.
package oidctest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"time"
)

// IDP is a running fake provider; its issuer is URL.
type IDP struct {
	URL string
	srv *httptest.Server
	key *rsa.PrivateKey

	mu sync.Mutex
	// user is who the authorization endpoint signs in (SignIn; ana@goonerspay.example by
	// default), with extra claims; deny makes it answer error=access_denied (Deny).
	user  string
	extra map[string]any
	deny  bool
	// clientSecret, when set, must authenticate the token request (HTTP Basic or the form).
	clientSecret string
	codes        map[string]grant
	exchanged    int
}

type grant struct {
	clientID, redirectURI, nonce, challenge, user string
	extra                                         map[string]any
	issued                                        time.Time
}

// New starts a provider; Close stops it.
func New() *IDP {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	p := &IDP{key: key, user: "ana@goonerspay.example", codes: map[string]grant{}}
	mux := http.NewServeMux()
	p.srv = httptest.NewServer(mux)
	p.URL = p.srv.URL
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": p.URL, "jwks_uri": p.URL + "/keys", "token_endpoint": p.URL + "/token",
			"authorization_endpoint": p.URL + "/authorize"})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "k1", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": "AQAB"}}})
	})
	mux.HandleFunc("GET /authorize", p.authorize)
	mux.HandleFunc("POST /token", p.token)
	return p
}

// Close stops the provider.
func (p *IDP) Close() { p.srv.Close() }

// SignIn sets who the authorization endpoint signs in next, with extra claims.
func (p *IDP) SignIn(email string, extra map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.user, p.extra, p.deny = email, extra, false
}

// Deny makes the authorization endpoint refuse, as when the user cancels at the provider.
func (p *IDP) Deny() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deny = true
}

// RequireSecret makes the token endpoint require this client secret.
func (p *IDP) RequireSecret(secret string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clientSecret = secret
}

// Exchanged is how many codes were traded for tokens.
func (p *IDP) Exchanged() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exchanged
}

// authorize signs the configured user in at once and sends the browser back with a code.
func (p *IDP) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	back, err := url.Parse(q.Get("redirect_uri"))
	if err != nil || back.Scheme == "" || q.Get("client_id") == "" {
		http.Error(w, "invalid redirect_uri or client_id", http.StatusBadRequest) // never redirect to an unknown place
		return
	}
	answer := url.Values{"state": {q.Get("state")}}
	p.mu.Lock()
	switch {
	case p.deny:
		answer.Set("error", "access_denied")
	case q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "":
		answer.Set("error", "invalid_request")
	default:
		code := base64.RawURLEncoding.EncodeToString(random(24))
		p.codes[code] = grant{clientID: q.Get("client_id"), redirectURI: q.Get("redirect_uri"), nonce: q.Get("nonce"), challenge: q.Get("code_challenge"),
			user: p.user, extra: p.extra, issued: time.Now()}
		answer.Set("code", code)
	}
	p.mu.Unlock()
	back.RawQuery = answer.Encode()
	http.Redirect(w, r, back.String(), http.StatusFound)
}

// token trades a code for an ID token: once, for the client and redirect URI it was issued
// to, within a minute, and only with the verifier whose challenge came with it.
func (p *IDP) token(w http.ResponseWriter, r *http.Request) {
	fail := func(code string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
	}
	if r.ParseForm() != nil || r.PostForm.Get("grant_type") != "authorization_code" {
		fail("unsupported_grant_type")
		return
	}
	clientID, secret, basic := r.BasicAuth()
	if basic {
		clientID, _ = url.QueryUnescape(clientID)
		secret, _ = url.QueryUnescape(secret)
	} else {
		clientID, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	p.mu.Lock()
	g, ok := p.codes[r.PostForm.Get("code")]
	delete(p.codes, r.PostForm.Get("code")) // a code is good for one try
	wantSecret := p.clientSecret
	p.mu.Unlock()
	switch {
	case wantSecret != "" && subtle.ConstantTimeCompare([]byte(secret), []byte(wantSecret)) != 1:
		fail("invalid_client")
		return
	case !ok || g.clientID != clientID || g.redirectURI != r.PostForm.Get("redirect_uri") || time.Since(g.issued) > time.Minute:
		fail("invalid_grant")
		return
	}
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
		fail("invalid_grant")
		return
	}
	extra := map[string]any{}
	for k, v := range g.extra {
		extra[k] = v
	}
	if g.nonce != "" {
		extra["nonce"] = g.nonce
	}
	p.mu.Lock()
	p.exchanged++
	p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"id_token": p.Token(g.clientID, g.user, extra), "access_token": "at-" + base64.RawURLEncoding.EncodeToString(random(16)),
		"token_type": "Bearer", "expires_in": 3600})
}

func random(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// Token is an ID token for email issued to clientID, valid for an hour; extra claims are
// added or replace the defaults.
func (p *IDP) Token(clientID, email string, extra map[string]any) string {
	now := time.Now()
	claims := map[string]any{"iss": p.URL, "sub": "sub-" + email, "aud": clientID, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
		"email": email, "email_verified": true}
	for k, v := range extra {
		claims[k] = v
	}
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"})
	c, _ := json.Marshal(claims)
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(c)
	d := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, d[:])
	if err != nil {
		panic(err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}
