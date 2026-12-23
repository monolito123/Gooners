package backoffice

import (
	"encoding/base64"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/monolito123/Gooners/payments/platform/internal/console"
	"github.com/monolito123/Gooners/payments/platform/internal/oidc"
	"github.com/monolito123/Gooners/payments/platform/internal/oidc/oidctest"
)

func newServer(t *testing.T) (*Server, *oidctest.IDP) {
	t.Helper()
	idp := oidctest.New()
	t.Cleanup(idp.Close)
	s, err := New(Config{Env: "sandbox", PublicURL: "https://ops.goonerspay.example/", Issuer: idp.URL, ClientID: "ops-web", ClientSecret: "s"}, nil, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return s, idp
}

func TestNewNeedsTheProviderAndAddress(t *testing.T) {
	for _, c := range []Config{{ClientID: "c", PublicURL: "https://x"}, {Issuer: "https://idp", PublicURL: "https://x"}, {Issuer: "https://idp", ClientID: "c"}} {
		if _, err := New(c, nil, nil, nil); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
}

// A sign-in's state, nonce and PKCE verifier come from the browser's secret: fixed for it,
// distinct from each other and from another browser's, and shaped as PKCE asks.
func TestLoginSecrets(t *testing.T) {
	a := []byte(strings.Repeat("a", 32))
	s1, n1, v1 := loginSecrets(a)
	s2, n2, v2 := loginSecrets(a)
	s3, _, v3 := loginSecrets([]byte(strings.Repeat("b", 32)))
	pkce := regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
	switch {
	case s1 != s2 || n1 != n2 || v1 != v2:
		t.Fatal("not deterministic")
	case s1 == n1 || n1 == v1 || s1 == v1:
		t.Fatal("the three values coincide")
	case s1 == s3 || v1 == v3:
		t.Fatal("two browsers share a value")
	case !pkce.MatchString(v1):
		t.Fatalf("not a PKCE verifier: %q", v1)
	}
}

// Signing in starts at the provider, with this browser's state, a nonce and the PKCE
// challenge; the binding cookie is __Host-, Secure, HttpOnly, SameSite=Lax and short-lived.
func TestLoginRedirect(t *testing.T) {
	s, idp := newServer(t)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/ops/login", nil))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	u, _ := url.Parse(rec.Header().Get("Location"))
	resp := http.Response{Header: rec.Header()}
	var c *http.Cookie
	for _, k := range resp.Cookies() {
		if k.Name == loginCookie {
			c = k
		}
	}
	if c == nil || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.MaxAge != 600 || c.Domain != "" {
		t.Fatalf("the login cookie: %+v", c)
	}
	secret, _ := base64.RawURLEncoding.DecodeString(c.Value)
	state, nonce, verifier := loginSecrets(secret)
	q := u.Query()
	if !strings.HasPrefix(u.String(), idp.URL+"/authorize?") || q.Get("state") != state || q.Get("nonce") != nonce || q.Get("code_challenge") != oidc.Challenge(verifier) ||
		q.Get("redirect_uri") != "https://ops.goonerspay.example/ops/callback" || q.Get("client_id") != "ops-web" || q.Get("code_challenge_method") != "S256" {
		t.Fatalf("the authorization request: %s", u)
	}
	if strings.Contains(u.String(), verifier) || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("the verifier left the server, or the redirect may be cached")
	}
}

// What needs no database: the static app under the console's CSP, the console's design files,
// no directory listings, 401 without a session, sign-ins with no browser binding, and
// cross-origin writes refused.
func TestRequestsWithoutASession(t *testing.T) {
	s, _ := newServer(t)
	h := s.Handler()
	get := func(method, path string, headers ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		for i := 0; i+1 < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	if r := get("GET", "/"); r.Code != http.StatusFound || r.Header().Get("Location") != "/ops/" {
		t.Fatalf("the root: %d %v", r.Code, r.Header())
	}
	r := get("GET", "/ops/")
	if r.Code != 200 || !strings.Contains(r.Body.String(), `src="app.js"`) || r.Header().Get("Content-Security-Policy") != console.CSP ||
		r.Header().Get("X-Content-Type-Options") != "nosniff" || r.Header().Get("Referrer-Policy") != "no-referrer" || r.Header().Get("Cross-Origin-Opener-Policy") != "same-origin" ||
		!strings.Contains(r.Header().Get("Strict-Transport-Security"), "max-age=") {
		t.Fatalf("the app: %d %v", r.Code, r.Header())
	}
	for name, ct := range map[string]string{"tokens.css": "text/css", "style.css": "text/css", "icons.js": "javascript", "icon-paths.js": "javascript", "evidence.js": "javascript", "format.js": "javascript", "app.js": "javascript", "ops.css": "text/css"} {
		if r := get("GET", "/ops/"+name); r.Code != 200 || !strings.Contains(r.Header().Get("Content-Type"), ct) {
			t.Errorf("%s: %d %q", name, r.Code, r.Header().Get("Content-Type"))
		}
	}
	if want, _ := fs.ReadFile(console.Files(), "tokens.css"); get("GET", "/ops/tokens.css").Body.String() != string(want) {
		t.Error("the tokens are not the console's")
	}
	for _, p := range []string{"/ops/static/", "/ops/api/", "/ops/api/unknown", "/ops/nothing.js"} {
		if r := get("GET", p); r.Code != 404 {
			t.Errorf("%s: %d", p, r.Code)
		}
	}
	if r := get("GET", "/ops/api/me"); r.Code != 401 || !strings.Contains(r.Header().Get("Content-Type"), "problem+json") || r.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("no session: %d %v", r.Code, r.Header())
	}
	if r := get("GET", "/ops/api/me", "Cookie", sessionCookie+"=not-a-token"); r.Code != 401 {
		t.Fatalf("a malformed session cookie: %d", r.Code)
	}
	if r := get("GET", "/ops/callback?code=c&state=s"); r.Code != http.StatusSeeOther || r.Header().Get("Location") != "/ops/?login=expired" {
		t.Fatalf("a callback without a sign-in: %d %v", r.Code, r.Header())
	}
	if r := get("POST", "/ops/logout", "Sec-Fetch-Site", "cross-site"); r.Code != http.StatusForbidden {
		t.Fatalf("a cross-site sign-out: %d", r.Code)
	}
	if r := get("POST", "/ops/api/tenants/00000000-0000-4000-8000-0000000000aa/merchants/mer_1/status", "Origin", "https://evil.example"); r.Code != http.StatusForbidden {
		t.Fatalf("a cross-origin change: %d", r.Code)
	}
	if r := get("POST", "/ops/logout"); r.Code != http.StatusNoContent || !strings.Contains(r.Header().Get("Set-Cookie"), sessionCookie+"=;") {
		t.Fatalf("signing out without a session: %d %v", r.Code, r.Header())
	}
}
