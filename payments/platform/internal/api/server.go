// Package api is the platform's HTTP API (docs/02-api-reference.md, api/openapi.yaml):
// API-key and certificate authentication, idempotency keys, Problem Details errors.
package api

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/monolito123/Gooners/payments/platform/internal/attest"
	"github.com/monolito123/Gooners/payments/platform/internal/console"
	"github.com/monolito123/Gooners/payments/platform/internal/db"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/metrics"
	"github.com/monolito123/Gooners/payments/platform/internal/mobileauth"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/internal/trace"
	"github.com/monolito123/Gooners/payments/platform/pkg/apipix"
)

// Config of the API server.
type Config struct {
	Env string // sandbox or production
	// Per-credential rate limit (requests per second and burst) on this replica. The edge
	// enforces the global limits; this one stops a single key from starving the others.
	RatePerSecond, RateBurst float64
	// Failed authentications allowed per client IP and minute before 429.
	AuthFailuresPerMinute float64
	// TrustProxy takes the client IP from the last X-Forwarded-For entry (behind the edge).
	TrustProxy bool
	// PublicURL is the API's external base URL (https://api.goonerspay.example). NIP-98 events
	// and DPoP proofs sign the exact URL, so it must be what clients call. Empty in the
	// sandbox: derived from the request.
	PublicURL string
	// TravelRuleSecret ("whsec_…") verifies the messages the travel-rule adapter posts to
	// POST /v1/travel-rule/inbound. Empty: the route answers 503.
	TravelRuleSecret string
	// Nostr is what /.well-known/nostr.json publishes (NIP-05) and the receipt claim page
	// reads: the keys that sign receipts and roots, and the relays that carry receipts.
	Nostr NostrIdentity
	// ClientCertHeader names the header a trusted TLS-terminating proxy puts the client's
	// certificate in (URL-encoded PEM), for certificate-bound partner tokens behind the edge.
	ClientCertHeader string
	// DisputeAlertsSecret ("whsec_…") verifies the pre-dispute alerts the alerts provider's
	// adapter posts to POST /v1/dispute-alerts/inbound. Empty: the route answers 503.
	DisputeAlertsSecret string
}

// NostrIdentity names the platform's Nostr keys (receipts, transparency, inbox) and relays.
type NostrIdentity struct {
	Names  map[string]string // name → public key, hex
	Relays []string
}

// MaxBody is the largest request body accepted.
const MaxBody = 1 << 20

// Server serves the API.
type Server struct {
	cfg      Config
	svc      *payments.Service
	pool     *pgxpool.Pool
	log      *slog.Logger
	perKey   *limiter
	failures *limiter
	// Per address of the internet, for who does not sign in: receipts opened, payment pages read,
	// payments begun on them.
	opened, pages, paying *limiter
}

// New returns a server.
func New(cfg Config, svc *payments.Service, pool *pgxpool.Pool, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	if cfg.RatePerSecond == 0 {
		cfg.RatePerSecond, cfg.RateBurst = 50, 100
	}
	if cfg.RateBurst == 0 {
		cfg.RateBurst = 2 * cfg.RatePerSecond
	}
	if cfg.AuthFailuresPerMinute == 0 {
		cfg.AuthFailuresPerMinute = 30
	}
	return &Server{cfg: cfg, svc: svc, pool: pool, log: log,
		perKey: newLimiter(cfg.RatePerSecond, cfg.RateBurst), failures: newLimiter(cfg.AuthFailuresPerMinute/60, cfg.AuthFailuresPerMinute), opened: newLimiter(5, 60),
		pages: newLimiter(50, 200), paying: newLimiter(0.1, 60)}
}

type principal struct {
	tenantID string
	scopes   map[string]bool
	terminal string // set when authenticated by a terminal certificate
	keyID    string // set when authenticated by an API key
	// A merchant app session: limited to this merchant, this device and its terminal. A phone's
	// terminal authenticated by its certificate carries its deviceID too.
	sessionID, merchantID, deviceID, deviceTerminal string
	devicePub                                       string // the session's device key, hex
	forked                                          bool   // that key may have been copied
	proof                                           any    // the signature over this very request, on routes that need one (proof.go)
}

// limitKey identifies the credential for rate limiting.
func (p principal) limitKey() string {
	switch {
	case p.terminal != "":
		return "terminal:" + p.tenantID + ":" + p.terminal
	case p.sessionID != "":
		return "device:" + p.deviceID
	}
	return "key:" + p.keyID
}

// actor names the caller in the audit trail.
func (p principal) actor() string {
	switch {
	case p.terminal != "":
		return "terminal:" + p.terminal
	case p.sessionID != "":
		return "device:" + p.deviceID
	}
	return "api:" + p.keyID
}

// order names the caller, with its proof, as whoever has money leave a merchant.
func (p principal) order() payments.Order { return payments.Order{Actor: p.actor(), Proof: p.proof} }

type ctxKey struct{}

func from(ctx context.Context) principal { p, _ := ctx.Value(ctxKey{}).(principal); return p }

// Handler returns the routed API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", s.ready)
	// The web console (internal/console): static files on this origin, under their own CSP.
	mux.Handle("GET /console/", console.Handler())
	mux.Handle("GET /console", http.RedirectHandler("/console/", http.StatusMovedPermanently))
	// The receipt claim page and the NIP-05 file it checks the receipts' signer against.
	claim := console.ClaimHandler(s.cfg.Nostr.Relays)
	mux.Handle("GET /c", claim)
	mux.Handle("GET /c/", claim)
	mux.HandleFunc("POST /c/opened", s.receiptOpened)
	// The page behind a payment link: /l/{the shop's name}/{the link}.
	mux.Handle("GET /l/{asset}", console.PayAssets())
	mux.Handle("GET /l/{shop}/{link}", s.instrument("GET /l", http.HandlerFunc(s.payPage)))
	mux.Handle("GET /l/{shop}/{link}/event", s.instrument("GET /l/event", http.HandlerFunc(s.linkEvent)))
	mux.Handle("POST /l/{shop}/{link}/payments", s.instrument("POST /l/payments", detached(http.HandlerFunc(s.payLink))))
	mux.Handle("GET /l/{shop}/{link}/payments/{id}", s.instrument("GET /l/payments", http.HandlerFunc(s.linkPayment)))

	handle := func(pattern string, h http.Handler) {
		if !strings.HasPrefix(pattern, "GET ") {
			h = detached(h)
		}
		mux.Handle(pattern, s.instrument(pattern, h))
	}
	route := func(pattern, scope string, idem bool, h http.HandlerFunc) {
		if idem {
			h = s.idempotent(h, secretRoutes[pattern])
		}
		if presentRoutes[pattern] || signedRoutes[pattern] {
			h = s.proven(pattern, h)
		}
		handle(pattern, s.authenticate(scope, sessionRoutes[pattern], stoppedRoutes[pattern], h))
	}
	open := func(pattern string, h http.HandlerFunc) { handle(pattern, h) }
	open("GET /.well-known/nostr.json", s.nip05)
	open("POST /oauth2/token", s.token)
	open("POST /v1/dispute-alerts/inbound", s.disputeAlertInbound)
	open("POST /v1/auth/nostr", s.loginNostr)
	open("GET /v1/enrollment", s.getEnrollment)
	open("POST /v1/enrollment", s.enroll)
	route("POST /v1/merchants/{id}/devices", "merchants:write", true, s.registerDevice)
	route("GET /v1/merchants/{id}/devices", "merchants:write", false, s.listDevices)
	route("POST /v1/merchants/{id}/devices/{device}/revoke", "merchants:write", true, s.stopDevice)
	route("POST /v1/merchants/{id}/enrollment-codes", "merchants:write", true, s.createEnrollmentCode)
	route("POST /v1/merchants", "merchants:write", true, s.createMerchant)
	route("GET /v1/merchants", "merchants:write", false, s.listMerchants)
	route("GET /v1/merchants/{id}", "merchants:write", false, s.getMerchant)
	route("PUT /v1/merchants/{id}/nostr-notices", "merchants:write", false, s.setNostrNotices) // the same again changes nothing
	route("DELETE /v1/merchants/{id}/nostr-notices", "merchants:write", false, s.stopNostrNotices)
	route("GET /v1/merchants/{id}/public-profile", "merchants:write", false, s.publicProfile)
	route("PUT /v1/merchants/{id}/public-profile", "merchants:write", false, s.publicProfile) // the same again changes nothing
	route("DELETE /v1/merchants/{id}/public-profile", "merchants:write", false, s.publicProfile)
	route("GET /v1/merchants/{id}/summary", "payments:read", false, s.merchantSummary)
	route("GET /v1/merchants/{id}/summary/period", "payments:read", false, s.periodSummary)
	route("GET /v1/merchants/{id}/pix-code", "payments:read", false, s.pixCode)
	route("POST /v1/terminals", "merchants:write", true, s.registerTerminal)
	route("POST /v1/terminals/{id}/revoke", "merchants:write", true, s.revokeTerminal)
	route("POST /v1/terminals/{id}/certificate", scopeTerminalCertificate, true, s.certifyTerminal)
	route("POST /v1/payment-intents", "payments:write", true, s.createIntent)
	route("GET /v1/payment-intents", "payments:read", false, s.listIntents)
	route("GET /v1/payment-intents/{id}", "payments:read", false, s.getIntent)
	route("GET /v1/payment-intents/{id}/receipt", "payments:read", false, s.signedReceipt)
	route("POST /v1/payment-intents/{id}/confirm", "payments:write", true, s.confirmIntent)
	route("POST /v1/payment-intents/{id}/capture", "payments:write", true, s.captureIntent)
	route("POST /v1/payment-intents/{id}/cancel", "payments:write", true, s.cancelIntent)
	route("POST /v1/payment-links", "payments:write", true, s.createPaymentLink)
	route("GET /v1/payment-links", "payments:read", false, s.listPaymentLinks)
	route("GET /v1/payment-links/{id}", "payments:read", false, s.getPaymentLink)
	route("POST /v1/payment-links/{id}/close", "payments:write", true, s.closePaymentLink)
	route("PUT /v1/payment-links/{id}/event", "payments:write", false, s.signPaymentLink) // the same again changes nothing
	route("POST /v1/terminal/authorizations", "terminal", false, s.terminalAuthorization)
	route("POST /v1/terminal/journal", "payments:write", false, s.postJournal)
	route("GET /v1/terminal/journal", "payments:read", false, s.journalState)
	route("GET /v1/payment-intents/{id}/journal", "payments:read", false, s.intentJournal)
	route("POST /v1/refunds", "refunds:write", true, s.createRefund)
	route("GET /v1/refunds/{id}", "payments:read", false, s.getRefund)
	route("GET /v1/accounts/{id}/balance", "accounts:read", false, s.balance)
	route("GET /v1/accounts/{id}/entries", "accounts:read", false, s.entries)
	route("POST /v1/transfers", "accounts:write", true, s.createTransfer)
	route("GET /v1/transfers/{id}", "accounts:read", false, s.getTransfer)
	route("POST /v1/payouts/quotes", "payouts:write", true, s.quote)
	route("POST /v1/payouts", "payouts:write", true, s.payout)
	route("GET /v1/payouts/{id}", "accounts:read", false, s.getPayout)
	route("POST /v1/payout-schedules", "payouts:write", true, s.schedulePayouts)
	route("GET /v1/payout-schedules", "accounts:read", false, s.listPayoutSchedules)
	route("POST /v1/payout-schedules/{id}/cancel", "payouts:write", true, s.cancelPayoutSchedule)
	route("GET /v1/signing-keys", "", false, s.signingKeys) // whatever the key may do: public halves only
	route("GET /v1/disputes", "disputes:write", false, s.listDisputes)
	route("GET /v1/dispute-alerts", "disputes:write", false, s.listDisputeAlerts)
	route("GET /v1/disputes/{id}", "disputes:write", false, s.getDispute)
	route(uploadRoute, "disputes:write", true, s.addDisputeFile)
	route("GET /v1/disputes/{id}/files/{file}", "disputes:write", false, s.readDisputeFile)
	route("DELETE /v1/disputes/{id}/files/{file}", "disputes:write", false, s.deleteDisputeFile)
	route("POST /v1/disputes/{id}/evidence", "disputes:write", true, s.disputeEvidence)
	route("POST /v1/disputes/{id}/accept", "disputes:write", true, s.acceptDispute)
	route("GET /v1/crypto/markets", "assets:read", false, s.cryptoMarkets)
	route("POST /v1/crypto/withdrawals", "payouts:write", true, s.cryptoWithdrawal)
	route("GET /v1/crypto/withdrawals/{id}", "assets:read", false, s.getCryptoWithdrawal)
	route("GET /v1/holdings", "assets:read", false, s.holdings)
	route("POST /v1/conversions", "assets:write", true, s.quoteConversion)
	route("GET /v1/conversions/{id}", "assets:read", false, s.getConversion)
	route("POST /v1/conversions/{id}/execute", "assets:write", true, s.executeConversion)
	route("GET /v1/international/accounts", "assets:read", false, s.internationalAccounts)
	route("POST /v1/international/payouts", "payouts:write", true, s.internationalPayout)
	route("GET /v1/international/payouts/{id}", "assets:read", false, s.getInternationalPayout)
	route("GET /v1/investments/quotes/{ticker}", "assets:read", false, s.investmentQuote)
	route("GET /v1/investments/profile", "assets:read", false, s.investorProfile)
	route("PUT /v1/investments/profile", "assets:write", false, s.investorProfile) // PUT is idempotent by itself
	route("POST /v1/investments/orders", "assets:write", true, s.investmentOrder)
	route("GET /v1/investments/positions", "assets:read", false, s.investmentPositions)
	if s.cfg.Env != "production" {
		route("POST /v1/sandbox/crypto/payments/{id}", "payments:write", false, s.sandboxCryptoPayment)
		route("POST /v1/sandbox/pix/payments/{id}", "payments:write", false, s.sandboxPixPayment)
		route("POST /v1/sandbox/pix/payments", "payments:write", false, s.sandboxPixToCode)
		route("POST /v1/sandbox/international/credits", "payments:write", false, s.sandboxInternationalCredit)
	}
	route("GET /v1/compliance/cases", "compliance:read", false, s.listCases)
	route("GET /v1/compliance/cases/{id}", "compliance:read", false, s.getCase)
	route("POST /v1/compliance/cases/{id}/decision", "compliance:write", true, s.decideCase)
	route("GET /v1/compliance/screenings", "compliance:read", false, s.listScreenings)
	route("GET /v1/travel-rule/messages", "compliance:read", false, s.listTravelRule)
	route("GET /v1/travel-rule/messages/{id}", "travel_rule:read", false, s.getTravelRule) // the payload: names and documents
	open("POST /v1/travel-rule/inbound", s.travelRuleInbound)                              // signed by the travel-rule adapter
	route("GET /v1/risk/reviews", "risk:read", false, s.listRiskReviews)
	route("GET /v1/risk/reviews/{id}", "risk:read", false, s.getRiskReview)
	route("POST /v1/risk/reviews/{id}/resolve", "risk:write", true, s.resolveRiskReview)
	route("GET /v1/settlements", "settlements:read", false, s.listSettlements)
	route("GET /v1/settlements/{id}", "settlements:read", false, s.getSettlement)
	route("GET /v1/settlements/{id}/statement", "settlements:read", false, s.settlementStatement)
	route("GET /v1/settlements/{id}/proofs/{receipt_event_id}", "settlements:read", false, s.settlementProof)
	open("GET /v1/transparency/{date}", s.transparencyRoot)
	route("POST /v1/webhook-endpoints", "webhooks:write", true, s.createWebhook)
	route("GET /v1/webhook-endpoints", "webhooks:write", false, s.listWebhooks)
	route("GET /v1/webhook-endpoints/{id}", "webhooks:write", false, s.getWebhook)
	route("DELETE /v1/webhook-endpoints/{id}", "webhooks:write", false, s.deleteWebhook)
	route("POST /v1/webhook-endpoints/{id}/replay", "webhooks:write", true, s.replayWebhooks)
	route("POST /v1/webhook-endpoints/{id}/rotate-secret", "webhooks:write", true, s.rotateWebhookSecret)
	return s.recover(s.requestID(secureHeaders(limitBody(cleanInput(versioned(mux))))))
}

// requestBudget is how long a request that changes something may run. What a stopped process
// leaves open is taken up after twice as long (payments.FinishInterruptedPayments, idempotent).
const requestBudget = time.Minute

type clientKey struct{}

// detached lets a request that changes something run to its end when its client leaves halfway:
// a bank already asked still answers, and somebody has to act on it. clientGone tells the
// handlers for which it matters.
func detached(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), requestBudget)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, clientKey{}, r.Context())))
	})
}

// clientGone reports whether the client of a detached request is no longer connected.
func clientGone(ctx context.Context) bool {
	client, ok := ctx.Value(clientKey{}).(context.Context)
	return ok && client.Err() != nil
}

// APIVersion is the contract version this platform answers (02 §1.3).
const APIVersion = "2026-10-01"

// versioned holds API calls to a version the platform answers: a client names the version it
// was written against in Api-Version (the current one when absent) and every response says
// which version answered it.
func versioned(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1/") {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Api-Version", APIVersion) // on the refusal too: it names the version to use
		if v := r.Header.Get("Api-Version"); v != "" && v != APIVersion {
			detail := "this platform answers Api-Version " + APIVersion
			if len(v) <= 32 {
				detail = fmt.Sprintf("Api-Version %q is not supported; ", v) + detail
			}
			problem(w, r, http.StatusBadRequest, "unsupported-api-version", "Unsupported API version", detail)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// secretRoutes answer with a secret that is shown only once. The answer kept for replays is
// sealed, like the secret itself.
var secretRoutes = map[string]bool{
	"POST /v1/webhook-endpoints":                    true,
	"POST /v1/webhook-endpoints/{id}/rotate-secret": true,
	"POST /v1/merchants/{id}/enrollment-codes":      true,
}

// scopeTerminalCertificate marks the route that issues a terminal's certificate: open to the
// terminal itself (mutual TLS) and to its phone's app session, never to API keys.
const scopeTerminalCertificate = "terminal:certificate"

// explicitOnly are the scopes "*" does not include: deciding on held funds, and reading the
// names and documents travel-rule messages carry.
var explicitOnly = map[string]bool{"compliance:write": true, "travel_rule:read": true}

// sessionRoutes are the only routes a merchant app session may call. Each handler also
// holds the session to its own merchant (ownership checks in handlers.go).
var sessionRoutes = map[string]bool{
	"GET /v1/merchants/{id}":                             true,
	"GET /v1/merchants/{id}/summary":                     true, // the apps' home screen
	"GET /v1/merchants/{id}/summary/period":              true, // its 7- and 30-day charts
	"GET /v1/merchants/{id}/pix-code":                    true, // static Pix codes, for when there is no connection
	"GET /v1/payment-intents":                            true, // the merchant's own payments
	"GET /v1/merchants/{id}/public-profile":              true, // its name on the internet, and the profile its root key signs
	"PUT /v1/merchants/{id}/public-profile":              true,
	"DELETE /v1/merchants/{id}/public-profile":           true,
	"POST /v1/payment-links":                             true,
	"GET /v1/payment-links":                              true,
	"GET /v1/payment-links/{id}":                         true,
	"POST /v1/payment-links/{id}/close":                  true,
	"PUT /v1/payment-links/{id}/event":                   true, // signed by the phone's own key
	"POST /v1/merchants/{id}/devices":                    true,
	"GET /v1/merchants/{id}/devices":                     true,
	"POST /v1/merchants/{id}/devices/{device}/revoke":    true, // a lost phone, or itself
	"POST /v1/merchants/{id}/enrollment-codes":           true,
	"POST /v1/payment-intents":                           true,
	"GET /v1/payment-intents/{id}":                       true,
	"POST /v1/payment-intents/{id}/confirm":              true,
	"POST /v1/payment-intents/{id}/cancel":               true,
	"POST /v1/refunds":                                   true, // "Cancelar venda" of a Pix sale (docs/06 §5)
	"POST /v1/terminal/authorizations":                   true,
	"POST /v1/terminals/{id}/certificate":                true, // the phone's terminal's first certificate
	"GET /v1/accounts/{id}/balance":                      true,
	"GET /v1/accounts/{id}/entries":                      true,
	"POST /v1/payouts/quotes":                            true,
	"POST /v1/payouts":                                   true,
	"GET /v1/payouts/{id}":                               true,
	"POST /v1/payout-schedules":                          true,
	"GET /v1/payout-schedules":                           true,
	"POST /v1/payout-schedules/{id}/cancel":              true,
	"GET /v1/settlements":                                true,
	"GET /v1/settlements/{id}":                           true,
	"GET /v1/settlements/{id}/statement":                 true,
	"GET /v1/settlements/{id}/proofs/{receipt_event_id}": true,
	"POST /v1/terminal/journal":                          true,
	"GET /v1/terminal/journal":                           true,
	"GET /v1/payment-intents/{id}/journal":               true,
	"GET /v1/crypto/markets":                             true,
	"POST /v1/crypto/withdrawals":                        true,
	"GET /v1/crypto/withdrawals/{id}":                    true,
	"GET /v1/holdings":                                   true,
	"POST /v1/conversions":                               true,
	"GET /v1/conversions/{id}":                           true,
	"POST /v1/conversions/{id}/execute":                  true,
	"GET /v1/international/accounts":                     true,
	"POST /v1/international/payouts":                     true,
	"GET /v1/international/payouts/{id}":                 true,
	"GET /v1/investments/quotes/{ticker}":                true,
	"GET /v1/investments/profile":                        true,
	"PUT /v1/investments/profile":                        true,
	"POST /v1/investments/orders":                        true,
	"GET /v1/investments/positions":                      true,
	"POST /v1/sandbox/crypto/payments/{id}":              true,
	"POST /v1/sandbox/pix/payments/{id}":                 true,
	"POST /v1/sandbox/pix/payments":                      true,
}

// PixWebhookHandler serves the PSP's notifications at {webhookUrl}/pix. Mount it on a
// listener that requires the PSP's client certificate.
func (s *Server) PixWebhookHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("POST /pix", s.instrument("POST /pix", detached(apipix.WebhookHandler(s.svc.OnPix, s.log))))
	return mux
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.pool.Ping(ctx); err != nil {
		s.log.Error("readiness", "err", err) // the cause stays in the logs: this endpoint is unauthenticated
		problem(w, r, http.StatusServiceUnavailable, "not-ready", "Not ready", "")
		return
	}
	w.WriteHeader(http.StatusOK)
}

// ---------------------------------------------------------------- middleware

var (
	mRequests = metrics.Default.Counter("goonerspay_http_requests_total", "API requests by route and status code.", "route", "code")
	mSeconds  = metrics.Default.Counter("goonerspay_http_request_seconds_total", "Time spent serving API requests, by route.", "route")
	mOwnTime  = metrics.Default.Histogram("goonerspay_card_sale_own_seconds", "Time the platform itself took over a card sale: all of it but the wait for the card host.",
		[]float64{0.01, 0.025, 0.05, 0.08, 0.12, 0.2, 0.35, 0.6, 1, 2, 5})
)

// startKey is when a request began, before anything was done about it.
type startKey struct{}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// instrument counts and traces requests per route pattern (never per raw path, which holds IDs). A
// handler that breaks counts as the 500 its caller gets.
func (s *Server) instrument(pattern string, next http.Handler) http.Handler {
	next = trace.Handler(pattern, false, s.recover(next))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r.WithContext(context.WithValue(r.Context(), startKey{}, start)))
		mRequests.Inc(pattern, strconv.Itoa(cmp.Or(sw.code, http.StatusOK)))
		mSeconds.Add(time.Since(start).Seconds(), pattern)
	})
}

func (s *Server) requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := ids.New("req")
		w.Header().Set("Request-Id", id)
		next.ServeHTTP(w, r)
	})
}

// nip05 serves the NIP-05 names of this host: the platform's own (receipts@, transparency@, inbox@),
// and one that is asked for by name when it is a shop's with a public profile. Shops are not listed.
// With each name go the relays that carry what it signs. Any page may read it (NIP-05 asks for CORS).
func (s *Server) nip05(w http.ResponseWriter, r *http.Request) {
	names, relays := map[string]string{}, map[string][]string{}
	want := r.URL.Query().Get("name")
	for name, pub := range s.cfg.Nostr.Names {
		if want == "" || want == name {
			names[name] = pub
		}
	}
	if want != "" && len(names) == 0 {
		pub, err := s.svc.NostrName(r.Context(), want)
		if err != nil && !errors.Is(err, payments.ErrNotFound) {
			s.fail(w, r, err)
			return
		}
		if err == nil {
			names[want] = pub
		}
	}
	if len(s.cfg.Nostr.Relays) > 0 {
		for _, pub := range names {
			relays[pub] = s.cfg.Nostr.Relays
		}
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cache-Control", "max-age=300")
	writeJSON(w, http.StatusOK, map[string]any{"names": names, "relays": relays})
}

// secureHeaders marks every response as non-cacheable, non-sniffable JSON that no page may
// frame or load resources for. HSTS is set when the request arrived over TLS.
func secureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		h.Set("Referrer-Policy", "no-referrer")
		if r.TLS != nil {
			h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}

// uploadRoute takes a document as it is, and so more than MaxBody.
const uploadRoute = "POST /v1/disputes/{id}/files"

// limitBody caps request bodies; handlers answer 413 when the cap is hit.
func limitBody(next http.Handler) http.Handler {
	uploads := http.NewServeMux()
	uploads.HandleFunc(uploadRoute, func(http.ResponseWriter, *http.Request) {})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := int64(MaxBody)
		if _, pattern := uploads.Handler(r); pattern == uploadRoute {
			limit = payments.MaxDisputeFile
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		next.ServeHTTP(w, r)
	})
}

// cleanInput refuses paths and query strings that are not valid UTF-8 or contain NUL:
// PostgreSQL rejects those bytes, and they have no business in an identifier or a filter.
func cleanInput(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, v := range []string{r.URL.Path, r.URL.RawQuery} {
			if u, err := url.PathUnescape(v); err != nil || !utf8.ValidString(u) || strings.ContainsRune(u, 0) {
				problem(w, r, http.StatusBadRequest, "bad-request", "Invalid characters in the URL", "")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func tooLarge(err error) bool {
	var mbe *http.MaxBytesError
	return errors.As(err, &mbe)
}

func (s *Server) recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				s.broken(w, r, "panic", fmt.Sprint(v))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// NewAPIKey creates an API key for a tenant and returns it (only its hash is stored).
func NewAPIKey(ctx context.Context, pool *pgxpool.Pool, tenantID, name string, scopes []string, live bool) (string, error) {
	return NewAPIKeyUntil(ctx, pool, tenantID, name, scopes, live, time.Time{})
}

// NewAPIKeyUntil creates an API key that stops authenticating at expires (never when zero).
func NewAPIKeyUntil(ctx context.Context, pool *pgxpool.Pool, tenantID, name string, scopes []string, live bool, expires time.Time) (string, error) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	var sb strings.Builder
	if live {
		sb.WriteString("sk_live_")
	} else {
		sb.WriteString("sk_test_")
	}
	for i := 0; i < 32; i++ {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		sb.WriteByte(alphabet[n.Int64()])
	}
	key := sb.String()
	var until *time.Time
	if !expires.IsZero() {
		until = &expires
	}
	_, err := pool.Exec(ctx, `INSERT INTO api_clients (key_hash, tenant_id, name, scopes, expires_at) VALUES ($1, $2, $3, $4, $5)`, hashKey(key), tenantID, name, scopes, until)
	return key, err
}

func hashKey(k string) string { h := sha256.Sum256([]byte(k)); return hex.EncodeToString(h[:]) }

// CertFingerprint is the SHA-256 of a DER certificate, hex.
func CertFingerprint(der []byte) string { h := sha256.Sum256(der); return hex.EncodeToString(h[:]) }

// authenticate finds who calls and whether they may. sessionOK opens the route to merchant app
// sessions, stoppedOK also to phones whose version operations stopped.
func (s *Server) authenticate(scope string, sessionOK, stoppedOK bool, next http.HandlerFunc) http.Handler {
	authenticated := func(w http.ResponseWriter, r *http.Request, p principal) {
		trace.From(r.Context()).Set("goonerspay.partner", p.tenantID)
		ok, wait := s.perKey.take(p.limitKey())
		s.perKey.headers(w.Header(), p.limitKey())
		if !ok {
			w.Header().Set("Retry-After", retryAfter(wait))
			problem(w, r, http.StatusTooManyRequests, "rate-limited", "Too many requests", "slow down and retry after the Retry-After delay")
			return
		}
		if p.deviceID != "" && !stoppedOK { // a merchant's phone, by its session or its terminal's certificate
			if err := s.svc.CheckClient(r.Context(), r.Header.Get(appHeader), false); err != nil {
				s.fail(w, r, err)
				return
			}
		}
		next(w, r.WithContext(db.WithTenant(context.WithValue(r.Context(), ctxKey{}, p), p.tenantID)))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// This request's own copy: the sandbox maps a terminal route to payments:write for a
		// session or an API key, and must not do it for every later request on the route.
		scope := scope
		// Only failed attempts count against the client's IP, so a client sharing an address
		// (carrier-grade NAT) with an attacker is never locked out with a valid credential.
		unauthorized := func(code, title, detail string) {
			if ok, wait := s.failures.take(clientIP(r, s.cfg.TrustProxy)); !ok {
				w.Header().Set("Retry-After", retryAfter(wait))
				problem(w, r, http.StatusTooManyRequests, "rate-limited", "Too many failed authentications", "")
				return
			}
			problem(w, r, http.StatusUnauthorized, code, title, detail)
		}
		// Terminals authenticate with their mutual-TLS certificate.
		if (scope == "terminal" || scope == scopeTerminalCertificate) && r.TLS != nil && len(r.TLS.VerifiedChains) > 0 {
			tenant, terminal, device, err := s.svc.TerminalByFingerprint(r.Context(), CertFingerprint(r.TLS.PeerCertificates[0].Raw))
			if err != nil {
				unauthorized("unknown-terminal", "Unknown terminal certificate", "")
				return
			}
			authenticated(w, r, principal{tenantID: tenant, terminal: terminal, deviceID: device})
			return
		}
		// Merchant apps: a session token bound to a DPoP key (docs/02 §3.2).
		if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "DPoP "); ok {
			p, err := s.sessionPrincipal(r, token)
			if err != nil {
				unauthorized("unauthorized", "Invalid session", err.Error())
				return
			}
			if !sessionOK {
				problem(w, r, http.StatusForbidden, "forbidden", "Not available to app sessions", "")
				return
			}
			if scope == "terminal" {
				if s.cfg.Env == "production" {
					problem(w, r, http.StatusUnauthorized, "terminal-certificate-required", "Terminal certificate required", "card-present authorizations need the terminal's mutual-TLS certificate")
					return
				}
				scope = "payments:write"
			}
			// merchants:write routes check ownership instead, and a terminal certificate is
			// only ever for the session's own device's terminal (certifyTerminal).
			if scope != "merchants:write" && scope != scopeTerminalCertificate && !p.scopes[scope] {
				problem(w, r, http.StatusForbidden, "forbidden", "Missing scope", scope)
				return
			}
			authenticated(w, r, p)
			return
		}
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if key == "" || key == r.Header.Get("Authorization") {
			unauthorized("unauthorized", "Missing API key", "send Authorization: Bearer <key>")
			return
		}
		var p principal
		if strings.HasPrefix(key, "at_") {
			// A partner's certificate-bound access token (POST /oauth2/token).
			tp, code, err := s.tokenPrincipal(r, key)
			if err != nil {
				unauthorized(code, "Invalid access token", err.Error())
				return
			}
			p = tp
		} else {
			var tenant string
			var scopes []string
			var expired bool
			err := s.pool.QueryRow(r.Context(), `SELECT tenant_id::text, scopes, COALESCE(expires_at <= now(), false) FROM api_clients WHERE key_hash = $1 AND revoked_at IS NULL`,
				hashKey(key)).Scan(&tenant, &scopes, &expired)
			if err != nil {
				unauthorized("unauthorized", "Invalid API key", "")
				return
			}
			if expired {
				unauthorized("key-expired", "The API key expired", "issue a new key and retire this one")
				return
			}
			p = principal{tenantID: tenant, scopes: map[string]bool{}, keyID: payments.APIKeyID(hashKey(key))}
			for _, sc := range scopes {
				p.scopes[sc] = true
			}
		}
		if scope == scopeTerminalCertificate {
			problem(w, r, http.StatusForbidden, "forbidden", "Not available to API keys",
				"a terminal renews its certificate over its mutual-TLS connection; a phone's app asks for its terminal's first one")
			return
		}
		if scope == "terminal" {
			// Without a certificate, terminals may use an API key only in the sandbox.
			if s.cfg.Env == "production" {
				problem(w, r, http.StatusUnauthorized, "terminal-certificate-required", "Terminal certificate required", "card-present authorizations need the terminal's mutual-TLS certificate")
				return
			}
			scope = "payments:write"
		}
		// "*" grants every scope but compliance:write: releasing or blocking funds a sanctions
		// screening held is the platform's compliance officers' decision, on keys granted it by name.
		if scope != "" && !p.scopes[scope] && !(p.scopes["*"] && !explicitOnly[scope]) {
			problem(w, r, http.StatusForbidden, "forbidden", "Missing scope", scope)
			return
		}
		authenticated(w, r, p)
	})
}

// requestURL is the URL a NIP-98 event or DPoP proof must name: the public base URL and the
// path, without query or fragment.
func (s *Server) requestURL(r *http.Request) string { return s.publicURL(r) + r.URL.Path }

// publicURL is the address the platform is reached at, without a slash at its end.
func (s *Server) publicURL(r *http.Request) string {
	if s.cfg.PublicURL != "" {
		return strings.TrimSuffix(s.cfg.PublicURL, "/")
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if s.cfg.TrustProxy && r.Header.Get("X-Forwarded-Proto") != "" {
		scheme = r.Header.Get("X-Forwarded-Proto")
	}
	return scheme + "://" + r.Host
}

// sessionPrincipal authenticates "Authorization: DPoP <token>" with its "DPoP" proof: the
// proof must be signed by the key the session is bound to, for this method and URL, and its
// jti must be new.
func (s *Server) sessionPrincipal(r *http.Request, token string) (principal, error) {
	si, err := s.svc.SessionByToken(r.Context(), token)
	if err != nil {
		return principal{}, err
	}
	proof, err := mobileauth.VerifyDPoP(r.Header.Get("DPoP"), r.Method, s.requestURL(r), token, time.Now())
	if err != nil {
		return principal{}, err
	}
	if proof.JKT != si.JKT {
		return principal{}, fmt.Errorf("%w: the DPoP key is not the session's key", mobileauth.ErrUnauthorized)
	}
	if ok, err := s.svc.ConsumeNonce(r.Context(), "dpop:"+si.JKT+":"+proof.JTI, 2*mobileauth.MaxSkew); err != nil || !ok {
		if err != nil {
			return principal{}, err
		}
		return principal{}, fmt.Errorf("%w: the DPoP proof was already used", mobileauth.ErrUnauthorized)
	}
	p := principal{tenantID: si.TenantID, scopes: map[string]bool{}, sessionID: si.ID, merchantID: si.MerchantID, deviceID: si.DeviceID, deviceTerminal: si.TerminalID, devicePub: si.DevicePub, forked: si.Forked}
	for _, sc := range si.Scopes {
		p.scopes[sc] = true
	}
	return p, nil
}

type recorder struct {
	http.ResponseWriter
	status int
	buf    bytes.Buffer
}

func (r *recorder) WriteHeader(code int) { r.status = code; r.ResponseWriter.WriteHeader(code) }
func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	r.buf.Write(b)
	return r.ResponseWriter.Write(b)
}

// readBody reads a request's body whole and puts it back for the next reader. It reports whether
// the body could be read, and answers when not.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(r.Body)
	if mbe := (*http.MaxBytesError)(nil); errors.As(err, &mbe) {
		problem(w, r, http.StatusRequestEntityTooLarge, "body-too-large", "Request body too large", fmt.Sprintf("the limit is %d MiB", mbe.Limit>>20))
		return nil, false
	}
	if err != nil {
		problem(w, r, http.StatusBadRequest, "bad-body", "Unreadable body", "")
		return nil, false
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, true
}

// idempotent implements docs/02 §1.4: replay the stored response for a repeated key with the
// same body, 409 while the first request runs, 422 when the key is reused with another body.
// A key lives for payments.IdempotencyTTL; one whose first request never ended, because its
// process stopped, is taken over by the next attempt. The stored response of a request that
// answers with a secret is sealed.
func (s *Server) idempotent(next http.HandlerFunc, secret bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Idempotency-Key")
		if len(key) < 8 || len(key) > 64 {
			problem(w, r, http.StatusBadRequest, "idempotency-key-required", "Idempotency-Key header required", "8 to 64 characters")
			return
		}
		body, ok := readBody(w, r)
		if !ok {
			return
		}
		h := sha256.Sum256(append([]byte(r.Method+" "+r.URL.Path+"\n"), body...))
		hash := hex.EncodeToString(h[:])
		tenant := from(r.Context()).tenantID
		tag, err := s.pool.Exec(r.Context(), `INSERT INTO idempotency_keys AS k (tenant_id, key, request_hash) VALUES ($1, $2, $3)
			ON CONFLICT (tenant_id, key) DO UPDATE SET request_hash = EXCLUDED.request_hash, status_code = NULL, response_body = NULL, created_at = now()
			WHERE k.created_at < now() - make_interval(secs => $4)
				OR k.status_code IS NULL AND k.request_hash = EXCLUDED.request_hash AND k.created_at < now() - make_interval(secs => $5)`,
			tenant, key, hash, payments.IdempotencyTTL.Seconds(), 2*requestBudget.Seconds())
		if err != nil {
			s.broken(w, r, "idempotency key", err)
			return
		}
		if tag.RowsAffected() == 0 {
			var stored string
			var code *int
			var resp []byte
			if err := s.pool.QueryRow(r.Context(), `SELECT request_hash, status_code, response_body FROM idempotency_keys WHERE tenant_id = $1 AND key = $2`, tenant, key).Scan(&stored, &code, &resp); err != nil {
				s.broken(w, r, "idempotency key", err)
				return
			}
			switch {
			case stored != hash:
				problem(w, r, http.StatusUnprocessableEntity, "idempotency-key-reused", "Idempotency key reused with a different request", "")
			case code == nil:
				w.Header().Set("Retry-After", "1")
				problem(w, r, http.StatusConflict, "idempotency-in-progress", "A request with this key is still in progress", "")
			default:
				if resp, err = s.svc.OpenAnswer(r.Context(), resp, tenant+":"+key); err != nil {
					s.fail(w, r, err)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if *code >= 400 {
					w.Header().Set("Content-Type", "application/problem+json")
				}
				w.Header().Set("Idempotent-Replayed", "true")
				w.WriteHeader(*code)
				_, _ = w.Write(resp) // #nosec G705 -- the platform's own JSON answer, served as application/json with nosniff
			}
			return
		}
		rec := &recorder{ResponseWriter: w}
		next(rec, r)
		answer := rec.buf.Bytes()
		if secret && rec.status < 300 {
			if answer, err = s.svc.SealAnswer(r.Context(), tenant, answer, tenant+":"+key); err != nil {
				s.log.Error("seal an answer kept for replays", "path", r.URL.Path, "err", err)
			}
		}
		if rec.status >= 500 || err != nil {
			// Server errors are not stored, so the client can retry with the same key.
			_, _ = s.pool.Exec(context.WithoutCancel(r.Context()), `DELETE FROM idempotency_keys WHERE tenant_id = $1 AND key = $2`, tenant, key)
			return
		}
		_, _ = s.pool.Exec(context.WithoutCancel(r.Context()), `UPDATE idempotency_keys SET status_code = $3, response_body = $4 WHERE tenant_id = $1 AND key = $2`, tenant, key, rec.status, answer)
	}
}

// ---------------------------------------------------------------- responses

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func problem(w http.ResponseWriter, r *http.Request, status int, code, title, detail string) {
	problemWith(w, r, status, code, title, detail, nil)
}

// problemWith answers a problem with members of its own (RFC 9457 §3.2).
func problemWith(w http.ResponseWriter, r *http.Request, status int, code, title, detail string, extra map[string]any) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	p := map[string]any{
		"type": "https://docs.goonerspay.example/errors/" + code, "title": title, "status": status, "code": strings.ReplaceAll(code, "-", "_"),
		"detail": detail, "instance": r.URL.Path, "request_id": w.Header().Get("Request-Id"),
	}
	for k, v := range extra {
		p[k] = v
	}
	_ = json.NewEncoder(w).Encode(p)
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	var pe *apipix.Error
	switch {
	case errors.Is(err, payments.ErrNotFound), errors.Is(err, pgx.ErrNoRows):
		problem(w, r, http.StatusNotFound, "not-found", "Not found", err.Error())
	case errors.Is(err, payments.ErrSplitMismatch):
		problem(w, r, http.StatusUnprocessableEntity, "split-mismatch", "The splits do not add up to the amount", err.Error())
	case errors.Is(err, payments.ErrInvalid):
		problem(w, r, http.StatusUnprocessableEntity, "invalid-request", "Invalid request", err.Error())
	case errors.Is(err, mobileauth.ErrUnauthorized):
		problem(w, r, http.StatusUnauthorized, "unauthorized", "Unauthorized", err.Error())
	case errors.Is(err, attest.ErrIntegrity):
		problem(w, r, http.StatusForbidden, "integrity-refused", "The Play Integrity verdict refuses this sale", err.Error())
	case errors.Is(err, payments.ErrAssertion):
		problem(w, r, http.StatusForbidden, "assertion-invalid", "The request needs a valid App Attest assertion", err.Error())
	case errors.Is(err, payments.ErrMerchantInactive):
		problem(w, r, http.StatusConflict, "merchant-not-active", "The merchant is not active", err.Error())
	case errors.Is(err, payments.ErrUpdateRequired):
		problem(w, r, http.StatusForbidden, "app-update-required", "Update the app", err.Error())
	case errors.Is(err, payments.ErrCardVersionBlocked):
		problem(w, r, http.StatusForbidden, "card-version-blocked", "Card sales are off in this version of the app", err.Error())
	case errors.Is(err, payments.ErrPayoutsFrozen):
		problem(w, r, http.StatusConflict, "payouts-frozen", "Payouts are frozen", err.Error())
	case errors.Is(err, payments.ErrCancelWindow):
		problem(w, r, http.StatusConflict, "cancel-window-closed", "The sale can no longer be canceled", err.Error())
	case errors.Is(err, payments.ErrAlreadyPaid):
		problem(w, r, http.StatusConflict, "already-paid", "The customer had already paid", err.Error())
	case errors.Is(err, payments.ErrUnlisted):
		problem(w, r, http.StatusUnprocessableEntity, "unlisted-instrument", "B3 does not list this ticker", err.Error())
	case errors.Is(err, payments.ErrMarketClosed):
		problem(w, r, http.StatusConflict, "market-closed", "B3 is closed", err.Error())
	case errors.Is(err, payments.ErrNoProfile):
		problem(w, r, http.StatusNotFound, "investor-profile-missing", "The merchant has no investor profile", err.Error())
	case errors.Is(err, payments.ErrProfile):
		problem(w, r, http.StatusConflict, "investor-profile-unsuitable", "The purchase does not fit the investor profile", err.Error())
	case errors.Is(err, payments.ErrConflict):
		problem(w, r, http.StatusConflict, "conflict", "Conflict", err.Error())
	case errors.Is(err, payments.ErrRefundFailed):
		problem(w, r, http.StatusUnprocessableEntity, "refund-failed", "The refund was refused", err.Error())
	case errors.Is(err, payments.ErrFunds):
		problem(w, r, http.StatusUnprocessableEntity, "insufficient-funds", "Insufficient funds", err.Error())
	case errors.Is(err, payments.ErrDeclined):
		problem(w, r, http.StatusPaymentRequired, "card-declined", "The card was declined", err.Error())
	case errors.Is(err, payments.ErrExpired):
		problem(w, r, http.StatusGone, "expired", "Expired", err.Error())
	case errors.Is(err, payments.ErrScreened):
		problem(w, r, http.StatusForbidden, "address-refused", "The destination was refused by sanctions screening", err.Error())
	case errors.Is(err, payments.ErrTravelRuleRejected):
		problem(w, r, http.StatusUnprocessableEntity, "travel-rule-rejected", "The receiving provider refused the transfer", err.Error())
	case errors.Is(err, payments.ErrUnavailable):
		problem(w, r, http.StatusServiceUnavailable, "upstream-unavailable", "A required upstream is unavailable; retry later", err.Error())
	case errors.Is(err, payments.ErrDisabled):
		problem(w, r, http.StatusServiceUnavailable, "not-configured", "Feature not configured", err.Error())
	case errors.As(err, &pe):
		problem(w, r, http.StatusBadGateway, "psp-error", "The Pix PSP refused the request", pe.Error())
	default:
		s.broken(w, r, "request failed", err)
	}
}

// broken answers 500. The cause stays in the log, under the request_id the caller sees.
func (s *Server) broken(w http.ResponseWriter, r *http.Request, what string, cause any) {
	s.log.Error(what, "path", r.URL.Path, "request_id", w.Header().Get("Request-Id"), "err", cause, trace.Attr(r.Context()))
	problem(w, r, http.StatusInternalServerError, "internal", "Internal error", "")
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	body, err := io.ReadAll(r.Body)
	if tooLarge(err) {
		problem(w, r, http.StatusRequestEntityTooLarge, "body-too-large", "Request body too large", "the limit is 1 MiB")
		return false
	}
	if err != nil {
		problem(w, r, http.StatusBadRequest, "bad-body", "Unreadable body", "")
		return false
	}
	// Raw NUL is invalid JSON already; the escaped form would decode and then be refused by
	// PostgreSQL. Invalid UTF-8 is replaced silently by encoding/json, so refuse it here.
	if bytes.Contains(bytes.ToLower(body), []byte(`\u0000`)) || !utf8.Valid(body) {
		problem(w, r, http.StatusBadRequest, "bad-json", "Malformed JSON", "NUL characters and invalid UTF-8 are not accepted")
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		problem(w, r, http.StatusBadRequest, "bad-json", "Malformed JSON", err.Error())
		return false
	}
	if dec.More() {
		problem(w, r, http.StatusBadRequest, "bad-json", "Malformed JSON", "one JSON object per request")
		return false
	}
	return true
}
