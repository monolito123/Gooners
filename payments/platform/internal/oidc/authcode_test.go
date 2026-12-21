package oidc

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/oidc/oidctest"
)

// The PKCE challenge of RFC 7636's own example (Appendix B).
func TestChallenge(t *testing.T) {
	if got := Challenge("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"); got != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Fatal(got)
	}
}

// The authorization code grant with PKCE, as the back-office signs operators in: the
// provider's redirect carries a code and the state back; the code is traded once, by the
// client it was issued to, at the same redirect URI and with the verifier behind the
// challenge; the ID token carries the nonce back.
func TestAuthorizationCode(t *testing.T) {
	idp := oidctest.New()
	defer idp.Close()
	idp.RequireSecret("s3cret+/=")
	ctx := context.Background()
	prov := &Provider{Issuer: idp.URL}
	const back = "https://ops.goonerspay.example/ops/callback"
	verifier := strings.Repeat("v", 43)
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	authorize := func(state string) url.Values {
		t.Helper()
		u, err := prov.AuthCodeURL(ctx, "ops-web", back, state, "n-"+state, verifier)
		if err != nil {
			t.Fatal(err)
		}
		q, _ := url.Parse(u)
		for k, v := range map[string]string{"response_type": "code", "client_id": "ops-web", "redirect_uri": back, "scope": "openid email profile", "state": state,
			"nonce": "n-" + state, "code_challenge": Challenge(verifier), "code_challenge_method": "S256"} {
			if got := q.Query().Get(k); got != v {
				t.Fatalf("%s = %q, want %q", k, got, v)
			}
		}
		resp, err := noRedirect.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		loc, err := url.Parse(resp.Header.Get("Location"))
		if err != nil || resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc.String(), back+"?") {
			t.Fatalf("%d %q", resp.StatusCode, resp.Header.Get("Location"))
		}
		return loc.Query()
	}

	q := authorize("s1")
	if q.Get("state") != "s1" || q.Get("code") == "" {
		t.Fatal(q)
	}
	// Another verifier does not get the token, and the code is spent by the try.
	if _, err := prov.Exchange(ctx, "ops-web", "s3cret+/=", q.Get("code"), back, strings.Repeat("w", 43)); err == nil || !strings.Contains(err.Error(), "invalid_grant") {
		t.Fatalf("another verifier: %v", err)
	}
	if _, err := prov.Exchange(ctx, "ops-web", "s3cret+/=", q.Get("code"), back, verifier); err == nil {
		t.Fatal("a code traded twice")
	}
	// The wrong secret, another redirect URI and another client are refused.
	if _, err := prov.Exchange(ctx, "ops-web", "guess", authorize("s2").Get("code"), back, verifier); err == nil || !strings.Contains(err.Error(), "invalid_client") {
		t.Fatalf("a wrong secret: %v", err)
	}
	if _, err := prov.Exchange(ctx, "ops-web", "s3cret+/=", authorize("s3").Get("code"), back+"x", verifier); err == nil {
		t.Fatal("another redirect URI accepted")
	}
	if _, err := prov.Exchange(ctx, "other", "s3cret+/=", authorize("s4").Get("code"), back, verifier); err == nil {
		t.Fatal("another client accepted")
	}
	// The right code, secret (form-encoded into HTTP Basic), redirect URI and verifier.
	idp.SignIn("bia@goonerspay.com.br", map[string]any{"groups": []string{"payments-ops"}})
	raw, err := prov.Exchange(ctx, "ops-web", "s3cret+/=", authorize("s5").Get("code"), back, verifier)
	if err != nil {
		t.Fatal(err)
	}
	c, err := prov.Verify(ctx, raw, "ops-web", time.Now())
	if err != nil || c.Nonce != "n-s5" || c.Email != "bia@goonerspay.com.br" {
		t.Fatalf("%+v %v", c, err)
	}
	if op, err := (Policy{ClientID: "ops-web", Domains: []string{"goonerspay.com.br"}, Group: "payments-ops"}).Authorize(c); err != nil || op.Email != "bia@goonerspay.com.br" {
		t.Fatalf("%+v %v", op, err)
	}
	if idp.Exchanged() != 1 {
		t.Fatalf("exchanged %d", idp.Exchanged())
	}
	// A user who cancels at the provider comes back with an error and no code.
	idp.Deny()
	if q := authorize("s6"); q.Get("error") != "access_denied" || q.Get("code") != "" || q.Get("state") != "s6" {
		t.Fatal(q)
	}
}
