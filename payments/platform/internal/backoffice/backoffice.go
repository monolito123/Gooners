// Package backoffice is the operators' web back-office: the operator commands of the platform
// binary (cmd/platform/ops.go) in a browser, served by the platform itself on a listener of
// its own (OPS_ADDR), so operators no longer need database credentials to work the queue.
//
// Operators sign in at the company's identity provider with the OpenID Connect authorization
// code grant, PKCE (S256) and a nonce, all held by this server (the browser never sees a
// token). The verified e-mail must meet the same policy as the commands' (domains and group).
// The browser then holds only a random session token in a __Host- cookie (HttpOnly, Secure,
// SameSite=Strict); its SHA-256 names the session in PostgreSQL, which ends after a fixed
// lifetime, after a spell of inactivity, or when the operator signs out. Every action calls the
// same service method as the command, with the verified e-mail as its actor, so the audit
// trail reads the same either way. Cross-origin writes are refused (net/http's
// CrossOriginProtection) and the static app runs under the console's strict CSP.
package backoffice

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/monolito123/Gooners/payments/platform/internal/console"
	"github.com/monolito123/Gooners/payments/platform/internal/oidc"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/internal/trace"
)

//go:embed static
var files embed.FS

const (
	// sessionCookie holds the session token. SameSite=Strict: no other site's page can make
	// the browser send it; the app's own fetches carry it.
	sessionCookie = "__Host-gpops"
	// loginCookie binds a sign-in to the browser that started it: the state, nonce and PKCE
	// verifier are derived from it. SameSite=Lax, so the provider's redirect back (a
	// top-level navigation from another site) carries it.
	loginCookie = "__Host-gpops-login"
	loginTTL    = 10 * time.Minute
)

// Config is the back-office's sign-in and session settings.
type Config struct {
	Env string
	// PublicURL is the back-office's address as operators' browsers reach it
	// (https://ops.goonerspay.example): the redirect URI registered at the identity provider
	// is PublicURL + "/ops/callback".
	PublicURL string
	// Issuer, Domains and Group are the operators' identity provider and policy, as for the
	// commands; ClientID and ClientSecret are the back-office's own web client there (the
	// authorization code grant).
	Issuer, ClientID, ClientSecret string
	Domains                        []string
	Group                          string
	// SessionTTL is a session's absolute lifetime (default 8 hours, a working day);
	// IdleTimeout ends it sooner without requests (default 30 minutes).
	SessionTTL, IdleTimeout time.Duration
	// HTTP reaches the identity provider (default: a client with a 15-second timeout).
	HTTP *http.Client
}

// Server is the back-office.
type Server struct {
	cfg  Config
	svc  *payments.Service
	pool *pgxpool.Pool
	log  *slog.Logger
	prov *oidc.Provider
	pol  oidc.Policy
}

// New builds the back-office. It needs the identity provider and the web client.
func New(cfg Config, svc *payments.Service, pool *pgxpool.Pool, log *slog.Logger) (*Server, error) {
	if cfg.Issuer == "" || cfg.ClientID == "" || cfg.PublicURL == "" {
		return nil, errors.New("backoffice: the identity provider (OPERATOR_OIDC_ISSUER), its web client (OPS_OIDC_CLIENT_ID) and OPS_PUBLIC_URL are required")
	}
	cfg.PublicURL = strings.TrimSuffix(cfg.PublicURL, "/")
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 8 * time.Hour
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = 30 * time.Minute
	}
	if log == nil {
		log = slog.Default()
	}
	return &Server{cfg: cfg, svc: svc, pool: pool, log: log, prov: &oidc.Provider{Issuer: cfg.Issuer, HTTP: cfg.HTTP},
		pol: oidc.Policy{ClientID: cfg.ClientID, Domains: cfg.Domains, Group: cfg.Group}}, nil
}

func (s *Server) redirectURI() string { return s.cfg.PublicURL + "/ops/callback" }

// Handler routes the back-office: the static app, the sign-in, and the operators' API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", http.RedirectHandler("/ops/", http.StatusFound))
	mux.Handle("GET /ops", http.RedirectHandler("/ops/", http.StatusFound))
	mux.Handle("GET /ops/", staticFiles())
	mux.HandleFunc("GET /ops/login", s.login)
	mux.HandleFunc("GET /ops/callback", s.callback)
	mux.HandleFunc("POST /ops/logout", s.logout)
	s.routes(mux)
	cop := http.NewCrossOriginProtection()
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		problem(w, r, http.StatusForbidden, "cross-origin", "Cross-origin request refused", "the back-office accepts changes from its own pages only")
	}))
	return s.headers(cop.Handler(mux))
}

// headers sets the security headers of every response.
func (s *Server) headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", console.CSP)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer") // the callback's URL carries the code
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		if strings.HasPrefix(s.cfg.PublicURL, "https://") {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		if strings.HasPrefix(r.URL.Path, "/ops/api/") || r.URL.Path == "/ops/callback" || r.URL.Path == "/ops/login" {
			h.Set("Cache-Control", "no-store")
		} else {
			h.Set("Cache-Control", "no-cache")
		}
		next.ServeHTTP(w, r)
	})
}

// shared are the console's files the back-office serves as its own: the design, and the words for
// a dispute's evidence and a phone's state.
var shared = map[string]bool{"tokens.css": true, "style.css": true, "icons.js": true, "icon-paths.js": true, "evidence.js": true, "format.js": true}

// designFiles is the console's tree reduced to those files: nothing else in it can be opened.
type designFiles struct{ fs.FS }

func (d designFiles) Open(name string) (fs.File, error) {
	if !shared[name] {
		return nil, fs.ErrNotExist
	}
	return d.FS.Open(name)
}

func staticFiles() http.Handler {
	sub, err := fs.Sub(files, "static")
	if err != nil {
		panic(err) // the embedded tree is fixed at build time
	}
	own := http.StripPrefix("/ops/", http.FileServer(http.FS(sub)))
	design := http.StripPrefix("/ops/", http.FileServer(http.FS(designFiles{console.Files()})))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/ops/")
		if shared[name] {
			design.ServeHTTP(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/") && r.URL.Path != "/ops/" || strings.HasPrefix(name, "api/") {
			http.NotFound(w, r) // no directory listings; unknown API paths are not the app
			return
		}
		own.ServeHTTP(w, r)
	})
}

// ---------------------------------------------------------------- sign-in

// loginSecrets derives a sign-in's state, nonce and PKCE verifier from the random value in the
// browser's login cookie (HMAC-SHA256 under distinct labels). Only the browser that started the
// sign-in holds it; the state and nonce, which travel through the provider, reveal nothing
// of it or of the verifier.
func loginSecrets(secret []byte) (state, nonce, verifier string) {
	derive := func(label string) string {
		m := hmac.New(sha256.New, secret)
		m.Write([]byte("goonerspay back-office sign-in: " + label))
		return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
	}
	return derive("state"), derive("nonce"), derive("pkce verifier") // 43 characters each, as PKCE asks
}

func randomToken() (string, []byte) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand does not fail on supported platforms
	}
	return base64.RawURLEncoding.EncodeToString(b), b
}

// signInCookie carries a sign-in's secret. It is Lax: the provider's redirect back is a
// top-level GET from another site, and must bring it.
func signInCookie(value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: loginCookie, Value: value, Path: "/", MaxAge: maxAge, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode}
}

// sessionCookieOf carries the session. It is Strict: no request another site starts brings it,
// and the app's own requests are same-site.
func sessionCookieOf(value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: sessionCookie, Value: value, Path: "/", MaxAge: maxAge, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode}
}

// login sends the browser to the identity provider.
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	value, secret := randomToken()
	state, nonce, verifier := loginSecrets(secret)
	u, err := s.prov.AuthCodeURL(r.Context(), s.cfg.ClientID, s.redirectURI(), state, nonce, verifier)
	if err != nil {
		s.log.Error("back-office sign-in: the identity provider", "err", err)
		http.Redirect(w, r, "/ops/?login=provider", http.StatusSeeOther)
		return
	}
	http.SetCookie(w, signInCookie(value, int(loginTTL/time.Second)))
	http.Redirect(w, r, u, http.StatusSeeOther)
}

// callback finishes a sign-in: the browser is back from the provider with a code.
func (s *Server) callback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	fail := func(code string, err error) {
		s.log.Warn("back-office sign-in refused", "reason", code, "err", err)
		http.Redirect(w, r, "/ops/?login="+code, http.StatusSeeOther)
	}
	c, err := r.Cookie(loginCookie)
	http.SetCookie(w, signInCookie("", -1)) // one sign-in per cookie
	if err != nil {
		fail("expired", errors.New("no sign-in under way in this browser"))
		return
	}
	secret, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil || len(secret) != 32 {
		fail("expired", errors.New("a malformed sign-in cookie"))
		return
	}
	state, nonce, verifier := loginSecrets(secret)
	q := r.URL.Query()
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
		fail("state", errors.New("the state does not match this browser's sign-in"))
		return
	}
	if e := q.Get("error"); e != "" {
		fail("denied", fmt.Errorf("the provider answered %s: %s", e, q.Get("error_description")))
		return
	}
	raw, err := s.prov.Exchange(ctx, s.cfg.ClientID, s.cfg.ClientSecret, q.Get("code"), s.redirectURI(), verifier)
	if err != nil {
		fail("token", err)
		return
	}
	claims, err := s.prov.Verify(ctx, raw, s.cfg.ClientID, time.Now())
	if err != nil {
		fail("token", err)
		return
	}
	if subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(nonce)) != 1 {
		fail("token", errors.New("the ID token does not carry this sign-in's nonce"))
		return
	}
	op, err := s.pol.Authorize(claims)
	if err != nil {
		fail("policy", err)
		return
	}
	token, raw32 := randomToken()
	sum := sha256.Sum256(raw32)
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if old, err := r.Cookie(sessionCookie); err == nil {
			if b, err := base64.RawURLEncoding.DecodeString(old.Value); err == nil {
				prev := sha256.Sum256(b)
				if _, err := tx.Exec(ctx, `DELETE FROM operator_sessions WHERE token_hash = $1`, prev[:]); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM operator_sessions WHERE expires_at < now() OR seen_at < now() - make_interval(secs => $1)`, s.cfg.IdleTimeout.Seconds()); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO operator_sessions (token_hash, email, subject, issuer, expires_at) VALUES ($1, $2, $3, $4, now() + make_interval(secs => $5))`,
			sum[:], op.Email, op.Subject, op.Issuer, s.cfg.SessionTTL.Seconds())
		return err
	})
	if err == nil {
		err = s.svc.AuditOperator(ctx, op.Email, "operator.sign_in", "backoffice", map[string]string{"subject": op.Subject, "issuer": op.Issuer})
	}
	if err != nil {
		s.log.Error("back-office sign-in: storing the session", "err", err)
		http.Redirect(w, r, "/ops/?login=unavailable", http.StatusSeeOther)
		return
	}
	s.log.Info("operator signed in to the back-office", "operator", op.Email)
	http.SetCookie(w, sessionCookieOf(token, 0))
	http.Redirect(w, r, "/ops/", http.StatusSeeOther)
}

// logout ends the session.
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		if b, err := base64.RawURLEncoding.DecodeString(c.Value); err == nil {
			sum := sha256.Sum256(b)
			if _, err := s.pool.Exec(r.Context(), `DELETE FROM operator_sessions WHERE token_hash = $1`, sum[:]); err != nil {
				s.log.Error("back-office sign-out", "err", err)
			}
		}
	}
	http.SetCookie(w, sessionCookieOf("", -1))
	w.WriteHeader(http.StatusNoContent)
}

// operator is who a request's session belongs to.
type operator struct {
	Email, Subject, Issuer string
	Expires                time.Time
}

// session resolves the request's session, refreshing its idle clock; nil without one.
func (s *Server) session(ctx context.Context, r *http.Request) (*operator, error) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil || len(b) != 32 {
		return nil, nil
	}
	sum := sha256.Sum256(b)
	op := &operator{}
	err = s.pool.QueryRow(ctx, `UPDATE operator_sessions SET seen_at = now() WHERE token_hash = $1 AND expires_at > now() AND seen_at > now() - make_interval(secs => $2)
		RETURNING email, subject, issuer, expires_at`, sum[:], s.cfg.IdleTimeout.Seconds()).Scan(&op.Email, &op.Subject, &op.Issuer, &op.Expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return op, nil
}

// ---------------------------------------------------------------- responses

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// problem writes an RFC 9457 problem, as the API does.
func problem(w http.ResponseWriter, r *http.Request, status int, code, title, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "https://docs.goonerspay.example/errors/" + code, "title": title, "status": status,
		"code": strings.ReplaceAll(code, "-", "_"), "detail": detail, "instance": r.URL.Path})
}

// fail maps a service error to its problem.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, payments.ErrNotFound), errors.Is(err, pgx.ErrNoRows):
		problem(w, r, http.StatusNotFound, "not-found", "Not found", err.Error())
	case errors.Is(err, payments.ErrInvalid):
		problem(w, r, http.StatusUnprocessableEntity, "invalid-request", "Invalid request", err.Error())
	case errors.Is(err, payments.ErrConflict), errors.Is(err, payments.ErrMerchantInactive):
		problem(w, r, http.StatusConflict, "conflict", "Conflict", err.Error())
	case errors.Is(err, payments.ErrFunds):
		problem(w, r, http.StatusUnprocessableEntity, "insufficient-funds", "Insufficient funds", err.Error())
	case errors.Is(err, payments.ErrUnavailable), errors.Is(err, payments.ErrDisabled):
		problem(w, r, http.StatusServiceUnavailable, "upstream-unavailable", "A required upstream is unavailable or not configured", err.Error())
	default:
		s.log.Error("back-office request failed", "path", r.URL.Path, "err", err, trace.Attr(r.Context()))
		problem(w, r, http.StatusInternalServerError, "internal", "Internal error", "")
	}
}
