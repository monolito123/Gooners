package backoffice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/internal/trace"
)

// The operators' API under /ops/api/: what the operator commands do, for the app's screens.
// Every route needs a session; every change needs a reason (or a note), and its actor is the
// signed-in operator's verified e-mail, exactly as the command records it.

type handler func(w http.ResponseWriter, r *http.Request, op *operator)

func (s *Server) routes(mux *http.ServeMux) {
	api := func(pattern string, h handler) {
		mux.Handle(pattern, trace.Handler(pattern, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				// A decision under way ends even if the operator's browser leaves halfway.
				ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Minute)
				defer cancel()
				r = r.WithContext(ctx)
			}
			op, err := s.session(r.Context(), r)
			if err != nil {
				s.fail(w, r, err)
				return
			}
			if op == nil {
				problem(w, r, http.StatusUnauthorized, "unauthorized", "Sign in", "no session, or it ended: sign in again")
				return
			}
			if t := r.PathValue("tenant"); t != "" && !payments.ValidUUID(t) {
				problem(w, r, http.StatusNotFound, "not-found", "Not found", "a tenant is a UUID")
				return
			}
			h(w, r, op)
		})))
	}
	api("GET /ops/api/me", s.me)
	api("GET /ops/api/queue", s.queue)
	api("GET /ops/api/audit", s.audit)
	api("GET /ops/api/audit/verify", s.auditVerify)
	api("GET /ops/api/app-versions", s.appVersions)
	api("POST /ops/api/version-blocks", s.blockVersion)
	api("POST /ops/api/version-blocks/{id}/lift", s.liftVersionBlock)
	api("GET /ops/api/tenants/{tenant}/merchants", s.merchants)
	api("GET /ops/api/tenants/{tenant}/merchants/{id}", s.merchant)
	api("POST /ops/api/tenants/{tenant}/merchants/{id}/status", s.merchantStatus)
	api("POST /ops/api/tenants/{tenant}/merchants/{id}/kyb-recheck", s.kybRecheck)
	api("POST /ops/api/tenants/{tenant}/merchants/{id}/tier", s.merchantTier)
	api("POST /ops/api/tenants/{tenant}/merchants/{id}/downgrades/{reason}/clear", s.clearDowngrade)
	api("GET /ops/api/tenants/{tenant}/downgrades", s.downgrades)
	api("GET /ops/api/tenants/{tenant}/root-rebinds", s.rootRebinds)
	api("POST /ops/api/tenants/{tenant}/merchants/{id}/root-rebinds", s.requestRootRebind)
	api("POST /ops/api/tenants/{tenant}/root-rebinds/{id}/decision", s.decideRootRebind)
	api("POST /ops/api/tenants/{tenant}/root-rebinds/{id}/code", s.rootRebindCode)
	api("GET /ops/api/tenants/{tenant}/cases", s.cases)
	api("POST /ops/api/tenants/{tenant}/cases/{id}/decision", s.decideCase)
	api("GET /ops/api/tenants/{tenant}/disputes", s.disputes)
	api("GET /ops/api/tenants/{tenant}/disputes/{id}", s.dispute)
	api("GET /ops/api/tenants/{tenant}/disputes/{id}/files/{file}", s.disputeFile)
	api("POST /ops/api/tenants/{tenant}/disputes/{id}/filed", s.disputeFiled)
	api("GET /ops/api/tenants/{tenant}/risk-reviews", s.riskReviews)
	api("POST /ops/api/tenants/{tenant}/risk-reviews/{id}/resolve", s.resolveRiskReview)
	api("GET /ops/api/tenants/{tenant}/recon-exceptions", s.reconExceptions)
	api("POST /ops/api/tenants/{tenant}/recon-exceptions/{id}/resolve", s.resolveReconException)
	api("GET /ops/api/tenants/{tenant}/api-keys", s.apiKeys)
	api("POST /ops/api/tenants/{tenant}/api-keys/{id}/revoke", s.revokeAPIKey)
	api("GET /ops/api/tenants/{tenant}/signing-keys", s.signingKeys)
	api("POST /ops/api/tenants/{tenant}/signing-keys", s.registerSigningKey)
	api("POST /ops/api/tenants/{tenant}/signing-keys/{id}/revoke", s.revokeSigningKey)
	api("POST /ops/api/tenants/{tenant}/terminals/{id}/revoke", s.revokeTerminal)
	api("POST /ops/api/tenants/{tenant}/devices/{id}/revoke", s.revokeDevice)
	api("POST /ops/api/tenants/{tenant}/payout-schedules/{id}/cancel", s.cancelPayoutSchedule)
	api("GET /ops/api/public-names/{name}", s.publicName)
	api("POST /ops/api/public-names/{name}/withdraw", s.withdrawPublicName)
}

// decode reads a JSON body of at most 64 KiB. Only application/json is taken: a form another
// site could post is never read as an action.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct != "application/json" {
		problem(w, r, http.StatusUnsupportedMediaType, "unsupported-media-type", "JSON only", "send Content-Type: application/json")
		return false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		problem(w, r, http.StatusRequestEntityTooLarge, "body-too-large", "Request body too large", "the limit is 64 KiB")
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		problem(w, r, http.StatusBadRequest, "bad-json", "Malformed JSON", err.Error())
		return false
	}
	return true
}

// reason reads a required free-text field (a reason, note or resolution), trimmed.
func reason(w http.ResponseWriter, r *http.Request, name, v string) (string, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		problem(w, r, http.StatusUnprocessableEntity, "invalid-request", "Invalid request", name+" is required: it is kept in the audit trail")
		return "", false
	}
	if len(v) > 2000 {
		problem(w, r, http.StatusUnprocessableEntity, "invalid-request", "Invalid request", name+" is limited to 2000 characters")
		return "", false
	}
	return v, true
}

type page[T any] struct {
	Data    []T  `json:"data"`
	HasMore bool `json:"has_more"`
}

func (s *Server) me(w http.ResponseWriter, _ *http.Request, op *operator) {
	writeJSON(w, http.StatusOK, map[string]any{"email": op.Email, "issuer": op.Issuer, "expires_at": op.Expires, "env": s.cfg.Env,
		"idle_minutes": int(s.cfg.IdleTimeout.Minutes()), "platform_tenant": payments.PlatformTenant})
}

func (s *Server) queue(w http.ResponseWriter, r *http.Request, _ *operator) {
	q, err := s.svc.OperatorQueue(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": q})
}

func (s *Server) audit(w http.ResponseWriter, r *http.Request, _ *operator) {
	q := r.URL.Query()
	before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	rows, more, err := s.svc.ListAudit(r.Context(), q.Get("tenant"), q.Get("target"), q.Get("actor"), before, 50)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page[payments.AuditRow]{rows, more})
}

func (s *Server) auditVerify(w http.ResponseWriter, r *http.Request, _ *operator) {
	c, err := s.svc.VerifyAuditChain(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": c.OK(), "rows": c.Rows, "head": c.Head, "anchors": c.Anchors, "relays": c.Relays, "accepted": c.Accepted, "problems": c.Problems})
}

// appVersions is what the merchants' phones run, and the versions stopped (runbook §4.16).
func (s *Server) appVersions(w http.ResponseWriter, r *http.Request, _ *operator) {
	versions, err := s.svc.AppVersions(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	blocks, err := s.svc.VersionBlocks(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"versions": versions, "blocks": blocks})
}

// blockVersion is the kill switch. With dry_run it answers how many phones it would stop.
func (s *Server) blockVersion(w http.ResponseWriter, r *http.Request, op *operator) {
	var in struct {
		Component, From, To, Effect, Reason string
		DryRun                              bool `json:"dry_run"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !in.DryRun {
		var ok bool
		if in.Reason, ok = reason(w, r, "reason", in.Reason); !ok {
			return
		}
	}
	b, err := s.svc.BlockVersion(r.Context(), payments.VersionBlock{Component: in.Component, From: in.From, To: in.To, Effect: in.Effect, Reason: in.Reason}, in.DryRun, op.Email)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	status := http.StatusCreated
	if in.DryRun {
		status = http.StatusOK
	}
	writeJSON(w, status, b)
}

func (s *Server) liftVersionBlock(w http.ResponseWriter, r *http.Request, op *operator) {
	var in struct{ Note string }
	if !decode(w, r, &in) {
		return
	}
	note, ok := reason(w, r, "note", in.Note)
	if !ok {
		return
	}
	b, err := s.svc.LiftVersionBlock(r.Context(), r.PathValue("id"), note, op.Email)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, b)
}

func (s *Server) merchants(w http.ResponseWriter, r *http.Request, _ *operator) {
	q := r.URL.Query()
	l, more, err := s.svc.ListMerchants(r.Context(), r.PathValue("tenant"), q.Get("status"), q.Get("starting_after"), 50)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page[*payments.Merchant]{l, more})
}

// merchant is a merchant with its full KYB result (the registry's data, every finding and the
// screening: for operators only), what is advanced to it and why, its newest standing payout, its
// public names, its root key and phones, and the statuses it may move to.
func (s *Server) merchant(w http.ResponseWriter, r *http.Request, _ *operator) {
	ctx, tenant, id := r.Context(), r.PathValue("tenant"), r.PathValue("id")
	m, err := s.svc.GetMerchant(ctx, tenant, id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := map[string]any{"merchant": m, "kyb": nil, "next_statuses": payments.NextMerchantStatuses(m.Status)}
	switch k, err := s.svc.KYBDetail(ctx, tenant, id); {
	case err == nil:
		out["kyb"] = k
	case !errors.Is(err, payments.ErrNotFound): // no result yet is not an error
		s.fail(w, r, err)
		return
	}
	if out["risk"], err = s.svc.MerchantRisk(ctx, tenant, id); err != nil {
		s.fail(w, r, err)
		return
	}
	if out["root"], err = s.svc.MerchantRootKey(ctx, tenant, id); err != nil {
		s.fail(w, r, err)
		return
	}
	switch l, _, err := s.svc.PayoutSchedules(ctx, tenant, id, "", "", 1); {
	case err != nil:
		s.fail(w, r, err)
		return
	case len(l) == 1:
		out["payout_schedule"] = l[0]
	}
	if out["public_names"], err = s.svc.PublicNames(ctx, tenant, id); err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) downgrades(w http.ResponseWriter, r *http.Request, _ *operator) {
	l, err := s.svc.Downgrades(r.Context(), r.PathValue("tenant"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page[payments.Downgrade]{l, false})
}

// rootRebinds are the root key replacements waiting for someone (runbook §4.15).
func (s *Server) rootRebinds(w http.ResponseWriter, r *http.Request, _ *operator) {
	l, err := s.svc.RootRebinds(r.Context(), r.PathValue("tenant"), "")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page[payments.RootRebind]{l, false})
}

func (s *Server) requestRootRebind(w http.ResponseWriter, r *http.Request, op *operator) {
	var in struct{ Cause, Verification string }
	if !decode(w, r, &in) {
		return
	}
	how, ok := reason(w, r, "verification", in.Verification)
	if !ok {
		return
	}
	rb, err := s.svc.RequestRootRebind(r.Context(), r.PathValue("tenant"), r.PathValue("id"), in.Cause, how, op.Email)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, rb)
}

// decideRootRebind approves or rejects: the service refuses an approval by the operator who
// asked.
func (s *Server) decideRootRebind(w http.ResponseWriter, r *http.Request, op *operator) {
	var in struct{ Decision, Note string }
	if !decode(w, r, &in) {
		return
	}
	if in.Decision != "approve" && in.Decision != "reject" {
		problem(w, r, http.StatusUnprocessableEntity, "invalid-request", "Invalid request", "decision is approve or reject")
		return
	}
	note, ok := reason(w, r, "note", in.Note)
	if !ok {
		return
	}
	rb, err := s.svc.DecideRootRebind(r.Context(), r.PathValue("tenant"), r.PathValue("id"), in.Decision == "approve", note, op.Email)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, rb)
}

func (s *Server) rootRebindCode(w http.ResponseWriter, r *http.Request, op *operator) {
	if !decode(w, r, &struct{}{}) {
		return
	}
	c, err := s.svc.RootRebindCode(r.Context(), r.PathValue("tenant"), r.PathValue("id"), op.Email)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (s *Server) merchantTier(w http.ResponseWriter, r *http.Request, op *operator) {
	var in struct{ Tier, Reason string }
	if !decode(w, r, &in) {
		return
	}
	why, ok := reason(w, r, "reason", in.Reason)
	if !ok {
		return
	}
	m, err := s.svc.SetMerchantTier(r.Context(), r.PathValue("tenant"), r.PathValue("id"), in.Tier, why, op.Email)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) clearDowngrade(w http.ResponseWriter, r *http.Request, op *operator) {
	var in struct{ Note string }
	if !decode(w, r, &in) {
		return
	}
	note, ok := reason(w, r, "note", in.Note)
	if !ok {
		return
	}
	m, err := s.svc.ClearDowngrade(r.Context(), r.PathValue("tenant"), r.PathValue("id"), r.PathValue("reason"), note, op.Email)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) merchantStatus(w http.ResponseWriter, r *http.Request, op *operator) {
	var in struct{ Status, Reason string }
	if !decode(w, r, &in) {
		return
	}
	why, ok := reason(w, r, "reason", in.Reason)
	if !ok {
		return
	}
	m, err := s.svc.SetMerchantStatus(r.Context(), r.PathValue("tenant"), r.PathValue("id"), in.Status, why, op.Email)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) kybRecheck(w http.ResponseWriter, r *http.Request, op *operator) {
	var in struct{ Reason string }
	if !decode(w, r, &in) {
		return
	}
	why, ok := reason(w, r, "reason", in.Reason)
	if !ok {
		return
	}
	if err := s.svc.RequestKYBRecheck(r.Context(), r.PathValue("tenant"), r.PathValue("id"), why, op.Email); err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"requested": true})
}

func (s *Server) cases(w http.ResponseWriter, r *http.Request, _ *operator) {
	q := r.URL.Query()
	l, more, err := s.svc.ListCases(r.Context(), r.PathValue("tenant"), q.Get("status"), q.Get("starting_after"), 50)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page[*payments.ComplianceCase]{l, more})
}

// decideCase records the decision as compliance-decide does: the actor is "ops:" and the
// operator's e-mail, which tells operations' decisions from a partner's compliance team's.
func (s *Server) decideCase(w http.ResponseWriter, r *http.Request, op *operator) {
	var in struct{ Action, Note string }
	if !decode(w, r, &in) {
		return
	}
	note, ok := reason(w, r, "note", in.Note)
	if !ok {
		return
	}
	c, err := s.svc.DecideCase(r.Context(), r.PathValue("tenant"), r.PathValue("id"), in.Action, note, "ops:"+op.Email)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// disputes are the chargebacks in one of payments.DisputeViews (runbook §4.6).
func (s *Server) disputes(w http.ResponseWriter, r *http.Request, _ *operator) {
	q := r.URL.Query()
	l, more, err := s.svc.DisputeQueue(r.Context(), r.PathValue("tenant"), q.Get("view"), q.Get("starting_after"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page[payments.DisputeRow]{l, more})
}

func (s *Server) dispute(w http.ResponseWriter, r *http.Request, _ *operator) {
	c, err := s.svc.GetDisputeCase(r.Context(), r.PathValue("tenant"), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// disputeFile downloads a document the shop sent.
func (s *Server) disputeFile(w http.ResponseWriter, r *http.Request, _ *operator) {
	f, content, err := s.svc.ReadDisputeFile(r.Context(), r.PathValue("tenant"), r.PathValue("id"), r.PathValue("file"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", f.ContentType)
	w.Header().Set("Content-Disposition", `attachment; filename="`+f.Name()+`"`)
	_, _ = w.Write(content) // #nosec G705 -- a PDF, JPEG or PNG, served as a download with nosniff
}

func (s *Server) disputeFiled(w http.ResponseWriter, r *http.Request, op *operator) {
	var in struct{ Reference string }
	if !decode(w, r, &in) {
		return
	}
	reference, ok := reason(w, r, "reference", in.Reference)
	if !ok {
		return
	}
	if _, err := s.svc.FileDispute(r.Context(), r.PathValue("tenant"), r.PathValue("id"), reference, op.Email); err != nil {
		s.fail(w, r, err)
		return
	}
	s.dispute(w, r, op)
}

func (s *Server) riskReviews(w http.ResponseWriter, r *http.Request, _ *operator) {
	q := r.URL.Query()
	l, more, err := s.svc.ListRiskReviews(r.Context(), r.PathValue("tenant"), q.Get("status"), q.Get("starting_after"), 50)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page[*payments.RiskReview]{l, more})
}

func (s *Server) resolveRiskReview(w http.ResponseWriter, r *http.Request, op *operator) {
	var in struct{ Resolution, Note string }
	if !decode(w, r, &in) {
		return
	}
	note, ok := reason(w, r, "note", in.Note)
	if !ok {
		return
	}
	rv, err := s.svc.ResolveRiskReview(r.Context(), r.PathValue("tenant"), r.PathValue("id"), in.Resolution, note, op.Email)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, rv)
}

func (s *Server) reconExceptions(w http.ResponseWriter, r *http.Request, _ *operator) {
	l, err := s.svc.OpenExceptions(r.Context(), r.PathValue("tenant"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if l == nil {
		l = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, page[map[string]any]{l, false})
}

func (s *Server) resolveReconException(w http.ResponseWriter, r *http.Request, op *operator) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		problem(w, r, http.StatusNotFound, "not-found", "Not found", "an exception is a number")
		return
	}
	var in struct{ Resolution string }
	if !decode(w, r, &in) {
		return
	}
	res, ok := reason(w, r, "resolution", in.Resolution)
	if !ok {
		return
	}
	if err := s.svc.ResolveException(r.Context(), r.PathValue("tenant"), id, res, op.Email); err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "resolved": true})
}

func (s *Server) apiKeys(w http.ResponseWriter, r *http.Request, _ *operator) {
	l, err := s.svc.ListAPIKeys(r.Context(), r.PathValue("tenant"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if l == nil {
		l = []payments.APIKey{}
	}
	writeJSON(w, http.StatusOK, page[payments.APIKey]{l, false})
}

func (s *Server) revokeAPIKey(w http.ResponseWriter, r *http.Request, op *operator) {
	var in struct{ Reason string }
	if !decode(w, r, &in) {
		return
	}
	why, ok := reason(w, r, "reason", in.Reason)
	if !ok {
		return
	}
	if err := s.svc.RevokeAPIKey(r.Context(), r.PathValue("tenant"), r.PathValue("id"), why, op.Email); err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": r.PathValue("id"), "revoked": true})
}

func (s *Server) signingKeys(w http.ResponseWriter, r *http.Request, _ *operator) {
	l, err := s.svc.ListSigningKeys(r.Context(), r.PathValue("tenant"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page[payments.SigningKey]{l, false})
}

// registerSigningKey takes a partner's public key, once the partner confirmed the ID that a
// dry run shows.
func (s *Server) registerSigningKey(w http.ResponseWriter, r *http.Request, op *operator) {
	var in struct {
		Name         string
		PublicKey    string `json:"public_key"`
		Verification string
		DryRun       bool `json:"dry_run"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.DryRun {
		k, err := payments.ReadSigningKey(in.PublicKey)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, k)
		return
	}
	how, ok := reason(w, r, "verification", in.Verification)
	if !ok {
		return
	}
	k, err := s.svc.RegisterSigningKey(r.Context(), r.PathValue("tenant"), in.Name, in.PublicKey, how, op.Email)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, k)
}

func (s *Server) revokeSigningKey(w http.ResponseWriter, r *http.Request, op *operator) {
	var in struct{ Reason string }
	if !decode(w, r, &in) {
		return
	}
	why, ok := reason(w, r, "reason", in.Reason)
	if !ok {
		return
	}
	if err := s.svc.RevokeSigningKey(r.Context(), r.PathValue("tenant"), r.PathValue("id"), why, op.Email); err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": r.PathValue("id"), "revoked": true})
}

func (s *Server) revokeTerminal(w http.ResponseWriter, r *http.Request, op *operator) {
	var in struct{ Reason string }
	if !decode(w, r, &in) {
		return
	}
	why, ok := reason(w, r, "reason", in.Reason)
	if !ok {
		return
	}
	t, err := s.svc.RevokeTerminal(r.Context(), r.PathValue("tenant"), strings.ToUpper(strings.TrimSpace(r.PathValue("id"))), payments.Stop{By: payments.StoppedByOperator, Reason: why, Actor: op.Email})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

// cancelPayoutSchedule ends a standing payout that the merchant did not set up.
func (s *Server) cancelPayoutSchedule(w http.ResponseWriter, r *http.Request, op *operator) {
	var in struct{ Reason string }
	if !decode(w, r, &in) {
		return
	}
	why, ok := reason(w, r, "reason", in.Reason)
	if !ok {
		return
	}
	p, err := s.svc.CancelPayoutSchedule(r.Context(), r.PathValue("tenant"), r.PathValue("id"), why, op.Email)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// publicName says whose the name in a payment link's address is: a complaint gives nothing else.
func (s *Server) publicName(w http.ResponseWriter, r *http.Request, _ *operator) {
	n, err := s.svc.PublicNameOwner(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, n)
}

// withdrawPublicName takes a name from a shop that passes for somebody else with it.
func (s *Server) withdrawPublicName(w http.ResponseWriter, r *http.Request, op *operator) {
	var in struct{ Reason string }
	if !decode(w, r, &in) {
		return
	}
	why, ok := reason(w, r, "reason", in.Reason)
	if !ok {
		return
	}
	name := r.PathValue("name")
	if _, err := s.svc.WithdrawPublicName(r.Context(), name, why, op.Email); err != nil {
		s.fail(w, r, err)
		return
	}
	n, err := s.svc.PublicNameOwner(r.Context(), name)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, n)
}

// revokeDevice stops a merchant's lost or stolen phone.
func (s *Server) revokeDevice(w http.ResponseWriter, r *http.Request, op *operator) {
	var in struct{ Reason string }
	if !decode(w, r, &in) {
		return
	}
	why, ok := reason(w, r, "reason", in.Reason)
	if !ok {
		return
	}
	d, err := s.svc.StopDevice(r.Context(), r.PathValue("tenant"), "", r.PathValue("id"), payments.Stop{By: payments.StoppedByOperator, Reason: why, Actor: op.Email})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}
