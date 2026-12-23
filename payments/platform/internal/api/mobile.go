package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/mobileauth"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
)

// owns reports whether the caller may act for merchantID: partners (API keys) act for every
// merchant of their tenant, an app session only for its own.
func owns(p principal, merchantID string) bool {
	return p.merchantID == "" || p.merchantID == merchantID
}

// notYours answers like an unknown resource, so a session cannot probe other merchants.
func notYours(w http.ResponseWriter, r *http.Request) {
	problem(w, r, http.StatusNotFound, "not-found", "Not found", "")
}

// ownIntent loads a payment intent and checks the caller may act on it.
func (s *Server) ownIntent(w http.ResponseWriter, r *http.Request, id string) bool {
	p := from(r.Context())
	if p.merchantID == "" {
		return true
	}
	pi, err := s.svc.GetIntent(r.Context(), p.tenantID, id)
	if err != nil {
		s.fail(w, r, err)
		return false
	}
	if pi.MerchantID != p.merchantID {
		notYours(w, r)
		return false
	}
	return true
}

func (s *Server) ownAccount(w http.ResponseWriter, r *http.Request, accountID string) bool {
	p := from(r.Context())
	if p.merchantID == "" {
		return true
	}
	m, err := s.svc.AccountMerchant(r.Context(), p.tenantID, accountID)
	if err != nil {
		s.fail(w, r, err)
		return false
	}
	if m != p.merchantID {
		notYours(w, r)
		return false
	}
	return true
}

// countFailure applies the failed-authentication throttle to the open routes; it reports
// whether the caller is now throttled (and has been answered).
func (s *Server) countFailure(w http.ResponseWriter, r *http.Request) bool {
	if ok, wait := s.failures.take(clientIP(r, s.cfg.TrustProxy)); !ok {
		w.Header().Set("Retry-After", retryAfter(wait))
		problem(w, r, http.StatusTooManyRequests, "rate-limited", "Too many failed authentications", "")
		return true
	}
	return false
}

// loginNostr serves POST /v1/auth/nostr (docs/02 §3.2).
func (s *Server) loginNostr(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if tooLarge(err) || len(body) > 32<<10 { // attestation evidence (certificate chains) travels with a first login
		problem(w, r, http.StatusRequestEntityTooLarge, "body-too-large", "Request body too large", "")
		return
	}
	ev, err := mobileauth.VerifyNIP98(r.Header.Get("Authorization"), r.Method, s.requestURL(r), body, time.Now())
	if err != nil {
		if !s.countFailure(w, r) {
			problem(w, r, http.StatusUnauthorized, "unauthorized", "Invalid NIP-98 login", err.Error())
		}
		return
	}
	var in struct {
		DPoPJWK     mobileauth.JWK `json:"dpop_jwk"`
		DeviceID    string         `json:"device_id"`
		Attestation map[string]any `json:"attestation"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		problem(w, r, http.StatusBadRequest, "bad-json", "Malformed JSON", err.Error())
		return
	}
	assertion, _ := base64.StdEncoding.DecodeString(r.Header.Get("App-Attest-Assertion"))
	sess, err := s.svc.Login(r.Context(), payments.LoginInput{Event: ev, DeviceID: in.DeviceID, DPoPJWK: in.DPoPJWK, Evidence: in.Attestation,
		Client: r.Header.Get(appHeader), Body: body, Assertion: assertion})
	if errors.Is(err, mobileauth.ErrUnauthorized) || errors.Is(err, payments.ErrAssertion) {
		var required *payments.AttestationRequired
		var stopped *payments.DeviceStopped
		switch {
		case s.countFailure(w, r):
		case errors.As(err, &required):
			problemWith(w, r, http.StatusUnauthorized, "unauthorized", "Login refused", err.Error(), map[string]any{"attestation_challenge": required.Challenge})
		case errors.As(err, &stopped):
			about := map[string]any{"revoked_at": stopped.At.UTC().Format(time.RFC3339)}
			if stopped.By != "" {
				about["revoked_by"] = stopped.By
			}
			problemWith(w, r, http.StatusUnauthorized, "unauthorized", "Login refused", err.Error(), about)
		case errors.Is(err, payments.ErrAssertion):
			s.fail(w, r, err)
		default:
			problem(w, r, http.StatusUnauthorized, "unauthorized", "Login refused", err.Error())
		}
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

// appHeader is where the merchant apps say what they run: their build, then the card SDK in
// it ("android/142 acme-mpoc/2.3.1"). Operations can stop a version (docs/05 §2.4).
const appHeader = "GoonersPay-App"

// stoppedRoutes are what a stopped version may still do: follow a sale under way to its end,
// cancel it, and hand over the terminal's journal.
var stoppedRoutes = map[string]bool{
	"GET /v1/payment-intents/{id}":         true,
	"POST /v1/payment-intents/{id}/cancel": true,
	"POST /v1/terminal/journal":            true,
	"GET /v1/terminal/journal":             true,
}

func enrollmentCode(r *http.Request) string {
	c, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Enrollment ")
	return c
}

// getEnrollment serves GET /v1/enrollment: what the phone needs to build its device list.
func (s *Server) getEnrollment(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.CheckClient(r.Context(), r.Header.Get(appHeader), false); err != nil {
		s.fail(w, r, err)
		return
	}
	e, err := s.svc.LookupEnrollment(r.Context(), enrollmentCode(r))
	if err != nil {
		if errors.Is(err, mobileauth.ErrUnauthorized) && s.countFailure(w, r) {
			return
		}
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, e)
}

// enroll serves POST /v1/enrollment: the phone registers itself with a single-use code.
func (s *Server) enroll(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.CheckClient(r.Context(), r.Header.Get(appHeader), false); err != nil {
		s.fail(w, r, err)
		return
	}
	if _, err := s.svc.LookupEnrollment(r.Context(), enrollmentCode(r)); err != nil {
		if errors.Is(err, mobileauth.ErrUnauthorized) && s.countFailure(w, r) {
			return
		}
		s.fail(w, r, err)
		return
	}
	var in payments.DeviceInput
	if !decode(w, r, &in) {
		return
	}
	d, err := s.svc.Enroll(r.Context(), enrollmentCode(r), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, d)
}

// registerDevice serves POST /v1/merchants/{id}/devices for partners and for the owner's
// app session (the root-signed device list is the authority).
func (s *Server) registerDevice(w http.ResponseWriter, r *http.Request) {
	p := from(r.Context())
	if !owns(p, r.PathValue("id")) {
		notYours(w, r)
		return
	}
	var in payments.DeviceInput
	if !decode(w, r, &in) {
		return
	}
	d, err := s.svc.RegisterDevice(r.Context(), p.tenantID, r.PathValue("id"), in, p.actor())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, d)
}

// listDevices serves GET /v1/merchants/{id}/devices: a partner or one of the merchant's phones sees
// which phones sell for it.
func (s *Server) listDevices(w http.ResponseWriter, r *http.Request) {
	p := from(r.Context())
	if !owns(p, r.PathValue("id")) {
		notYours(w, r)
		return
	}
	m, err := s.svc.GetMerchant(r.Context(), p.tenantID, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	ds, err := s.svc.MerchantDevices(r.Context(), p.tenantID, m.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": ds, "has_more": false, "next_cursor": nil})
}

// stopDevice serves POST /v1/merchants/{id}/devices/{device}/revoke: a lost or stolen phone stops
// at once. A partner asks for it, another phone of the merchant's with somebody at it (present),
// or the phone itself when it is unpaired.
func (s *Server) stopDevice(w http.ResponseWriter, r *http.Request) {
	p := from(r.Context())
	if !owns(p, r.PathValue("id")) {
		notYours(w, r)
		return
	}
	var in struct {
		Reason string `json:"reason"`
	}
	if !decode(w, r, &in) {
		return
	}
	by := payments.Stop{By: payments.StoppedByPartner, Reason: in.Reason, Actor: p.actor()}
	if p.sessionID != "" {
		by.By, by.Device = payments.StoppedByDevice, p.deviceID
	}
	d, err := s.svc.StopDevice(r.Context(), p.tenantID, r.PathValue("id"), r.PathValue("device"), by)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// presentRoutes are what a phone's session does only with somebody at the phone: sending money out
// of the merchant, and stopping another of its phones. The request carries the device key's
// signature over itself, which the phone makes only behind a finger, a face or the screen lock, so
// a phone taken while it was unlocked does neither. Nor does one whose key may have been copied.
var presentRoutes = map[string]bool{
	"POST /v1/payouts":                                true,
	"POST /v1/crypto/withdrawals":                     true,
	"POST /v1/international/payouts":                  true,
	"POST /v1/merchants/{id}/devices/{device}/revoke": true,
}

// present holds a phone's session to that signature. It runs before the idempotency check: a
// refused proof is no answer to the request.
func (s *Server) present(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := from(r.Context())
		if p.sessionID == "" || r.PathValue("device") == p.deviceID { // a partner's server; a phone that leaves
			next(w, r)
			return
		}
		if p.forked {
			problem(w, r, http.StatusForbidden, "device-in-doubt", "This phone cannot confirm anything", "it signed two different journals, so its key may have been copied; pair it again, or use another phone of the merchant's")
			return
		}
		body, ok := readBody(w, r)
		if !ok {
			return
		}
		if err := mobileauth.VerifyStepUp(r.Header.Get(mobileauth.StepUpHeader), r.Method, s.requestURL(r), body, r.Header.Get("Idempotency-Key"), p.devicePub, time.Now()); err != nil {
			problem(w, r, http.StatusForbidden, "step-up-required", "Somebody has to confirm this on the phone", err.Error())
			return
		}
		next(w, r)
	}
}

func (s *Server) createEnrollmentCode(w http.ResponseWriter, r *http.Request) {
	p := from(r.Context())
	if !owns(p, r.PathValue("id")) {
		notYours(w, r)
		return
	}
	c, err := s.svc.CreateEnrollmentCode(r.Context(), p.tenantID, r.PathValue("id"), p.actor())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}
