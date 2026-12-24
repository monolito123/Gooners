package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/metrics"
	"github.com/monolito123/Gooners/payments/platform/internal/mobileauth"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/pkg/httpsig"
)

// presentRoutes are what a phone's session does only with somebody at the phone: sending money out
// of the merchant, and stopping another of its phones. The request carries the device key's
// signature over itself, which the phone makes only behind a finger, a face or the screen lock, so
// a phone taken while it was unlocked does neither. Nor does one whose key may have been copied.
var presentRoutes = map[string]bool{
	"POST /v1/payouts":                                true,
	"POST /v1/payout-schedules":                       true,
	"POST /v1/crypto/withdrawals":                     true,
	"POST /v1/international/payouts":                  true,
	"POST /v1/merchants/{id}/devices/{device}/revoke": true,
}

// signedRoutes are what a partner's server does only with its signing key, so that an API key that
// leaks moves no money (docs/02 §1.7): what sends it out of a merchant, or to another one, and a
// code that lets in a phone, which can send it too.
var signedRoutes = map[string]bool{
	"POST /v1/payouts":                         true,
	"POST /v1/payout-schedules":                true,
	"POST /v1/crypto/withdrawals":              true,
	"POST /v1/international/payouts":           true,
	"POST /v1/transfers":                       true,
	"POST /v1/merchants/{id}/enrollment-codes": true,
}

var mUnsigned = metrics.Default.Counter("goonerspay_signatures_refused_total", "Requests of partners' servers refused for want of a valid signature.")

// proven asks for that signature, over this very request, and keeps it for the audit trail. It
// comes before the idempotency check: a refused proof is no answer to the request.
func (s *Server) proven(pattern string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := from(r.Context()), true
		switch {
		case p.sessionID != "" && presentRoutes[pattern] && r.PathValue("device") != p.deviceID: // or a phone that leaves
			p.proof, ok = s.stepUp(w, r, p)
		case p.keyID != "" && signedRoutes[pattern]:
			p.proof, ok = s.signature(w, r, p)
		}
		if ok {
			next(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, p)))
		}
	}
}

// stepUp is a phone's: a signed Nostr event (docs/02 §3.2).
func (s *Server) stepUp(w http.ResponseWriter, r *http.Request, p principal) (any, bool) {
	if p.forked {
		problem(w, r, http.StatusForbidden, "device-in-doubt", "This phone cannot confirm anything", "it signed two different journals, so its key may have been copied; pair it again, or use another phone of the merchant's")
		return nil, false
	}
	body, ok := readBody(w, r)
	if !ok {
		return nil, false
	}
	ev, err := mobileauth.VerifyStepUp(r.Header.Get(mobileauth.StepUpHeader), r.Method, s.requestURL(r), body, r.Header.Get("Idempotency-Key"), p.devicePub, time.Now())
	if err != nil {
		problem(w, r, http.StatusForbidden, "step-up-required", "Somebody has to confirm this on the phone", err.Error())
		return nil, false
	}
	return ev, true
}

// signature is a partner's server's: an HTTP Message Signature. A sandbox asks for it as soon as
// the partner has a signing key; production always does.
func (s *Server) signature(w http.ResponseWriter, r *http.Request, p principal) (any, bool) {
	keys, err := s.svc.SigningKeys(r.Context(), p.tenantID)
	if err != nil {
		s.fail(w, r, err)
		return nil, false
	}
	body, ok := readBody(w, r)
	if !ok {
		return nil, false
	}
	target, err := url.Parse(s.publicURL(r))
	if err != nil {
		s.fail(w, r, err)
		return nil, false
	}
	target.RawPath, target.Path = target.EscapedPath()+r.URL.EscapedPath(), target.Path+r.URL.Path
	target.RawQuery = r.URL.RawQuery
	sig, err := httpsig.Verify(r, target, body, keys, time.Now())
	switch {
	case err == nil:
		return sig, true
	case errors.Is(err, httpsig.ErrUnsigned) && len(keys) == 0 && s.cfg.Env != "production":
		return nil, true
	}
	mUnsigned.Inc()
	s.log.Warn("a request without a valid signature was refused", "tenant", p.tenantID, "credential", p.actor(), "path", r.URL.Path, "why", err)
	var extra map[string]any
	if m := (*httpsig.MismatchError)(nil); errors.As(err, &m) {
		extra = map[string]any{"signature_base": m.Base}
	}
	w.Header().Set("Accept-Signature", httpsig.Accept)
	problemWith(w, r, http.StatusForbidden, "signature-required", "This request has to be signed", err.Error(), extra)
	return nil, false
}

func (s *Server) signingKeys(w http.ResponseWriter, r *http.Request) {
	ks, err := s.svc.ListSigningKeys(r.Context(), from(r.Context()).tenantID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	needed := s.cfg.Env == "production"
	for _, k := range ks {
		needed = needed || !k.Revoked
	}
	writeJSON(w, http.StatusOK, struct {
		Data     []payments.SigningKey `json:"data"`
		Required bool                  `json:"signature_required"`
	}{ks, needed})
}
