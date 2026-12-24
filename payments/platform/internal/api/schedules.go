package api

import (
	"net/http"
	"strconv"

	"github.com/monolito123/Gooners/payments/platform/internal/payments"
)

// Standing payouts (docs/02 §7.3): a merchant's own, for its phones and for its partner.

func (s *Server) schedulePayouts(w http.ResponseWriter, r *http.Request) {
	var in payments.PayoutScheduleInput
	if !decode(w, r, &in) || !s.ownAccount(w, r, in.AccountID) {
		return
	}
	p := from(r.Context())
	ps, err := s.svc.SchedulePayouts(r.Context(), p.tenantID, in, p.order())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, ps)
}

func (s *Server) listPayoutSchedules(w http.ResponseWriter, r *http.Request) {
	p, q := from(r.Context()), r.URL.Query()
	merchant := q.Get("merchant_id")
	if p.merchantID != "" {
		if merchant != "" && merchant != p.merchantID {
			notYours(w, r)
			return
		}
		merchant = p.merchantID
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	out, more, err := s.svc.PayoutSchedules(r.Context(), p.tenantID, merchant, q.Get("status"), q.Get("starting_after"), limit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	list(w, out, more, func(p *payments.PayoutSchedule) string { return p.ID })
}

// cancelPayoutSchedule needs no proof of who asks: the money stays where it is, and the merchant is told.
func (s *Server) cancelPayoutSchedule(w http.ResponseWriter, r *http.Request) {
	p := from(r.Context())
	if m, err := s.svc.ScheduledMerchant(r.Context(), p.tenantID, r.PathValue("id")); err != nil {
		s.fail(w, r, err)
		return
	} else if !owns(p, m) {
		notYours(w, r)
		return
	}
	ps, err := s.svc.CancelPayoutSchedule(r.Context(), p.tenantID, r.PathValue("id"), "", p.actor())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, ps)
}
