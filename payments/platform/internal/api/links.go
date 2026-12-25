package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/monolito123/Gooners/payments/platform/internal/console"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// Payment links and what a shop shows of itself (docs/02 §4.8 and §8.11), and the page behind a link's
// address, where nobody signs in.

func (s *Server) createPaymentLink(w http.ResponseWriter, r *http.Request) {
	var in payments.PaymentLinkInput
	if !decode(w, r, &in) {
		return
	}
	merchant, ok := s.merchantFor(w, r, in.MerchantID)
	if !ok {
		return
	}
	in.MerchantID = merchant
	p := from(r.Context())
	l, err := s.svc.CreatePaymentLink(r.Context(), p.tenantID, in, p.actor())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, l)
}

func (s *Server) listPaymentLinks(w http.ResponseWriter, r *http.Request) {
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
	ls, more, err := s.svc.PaymentLinks(r.Context(), p.tenantID, merchant, q.Get("status"), q.Get("starting_after"), limit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	list(w, ls, more, func(l *payments.PaymentLink) string { return l.ID })
}

// ownLink loads the link of the path, if the caller may see it.
func (s *Server) ownLink(w http.ResponseWriter, r *http.Request) (*payments.PaymentLink, bool) {
	p := from(r.Context())
	l, err := s.svc.PaymentLink(r.Context(), p.tenantID, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return nil, false
	}
	if !owns(p, l.MerchantID) {
		notYours(w, r)
		return nil, false
	}
	return l, true
}

func (s *Server) getPaymentLink(w http.ResponseWriter, r *http.Request) {
	if l, ok := s.ownLink(w, r); ok {
		writeJSON(w, http.StatusOK, l)
	}
}

func (s *Server) closePaymentLink(w http.ResponseWriter, r *http.Request) {
	l, ok := s.ownLink(w, r)
	if !ok {
		return
	}
	l, err := s.svc.ClosePaymentLink(r.Context(), from(r.Context()).tenantID, l.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, l)
}

// signPaymentLink takes a link as the phone signed it, with the key of its own session.
func (s *Server) signPaymentLink(w http.ResponseWriter, r *http.Request) {
	var ev nostr.Event
	if !decode(w, r, &ev) {
		return
	}
	p := from(r.Context())
	if p.devicePub == "" {
		problem(w, r, http.StatusForbidden, "forbidden", "Only a phone of the shop signs its links", "use the session of one of the merchant's devices")
		return
	}
	l, ok := s.ownLink(w, r)
	if !ok {
		return
	}
	l, err := s.svc.SignPaymentLink(r.Context(), p.tenantID, l.ID, p.devicePub, &ev)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, l)
}

// publicProfile serves GET, PUT and DELETE /v1/merchants/{id}/public-profile. PUT sets the shop's
// public name or publishes the profile that its root key signed.
func (s *Server) publicProfile(w http.ResponseWriter, r *http.Request) {
	p, id := from(r.Context()), r.PathValue("id")
	if !owns(p, id) {
		notYours(w, r)
		return
	}
	var out *payments.PublicProfile
	var err error
	switch r.Method {
	case http.MethodGet:
		out, err = s.svc.PublicProfile(r.Context(), p.tenantID, id)
	case http.MethodPut:
		var in struct {
			Name  string       `json:"name"`
			Event *nostr.Event `json:"event"`
		}
		if !decode(w, r, &in) {
			return
		}
		switch {
		case (in.Name == "") == (in.Event == nil):
			problem(w, r, http.StatusUnprocessableEntity, "invalid-request", "Invalid request", "send name or event, one of them")
			return
		case in.Name != "":
			out, err = s.svc.SetPublicName(r.Context(), p.tenantID, id, in.Name, p.actor())
		default:
			out, err = s.svc.PublishProfile(r.Context(), p.tenantID, id, in.Event, p.actor())
		}
	default:
		if err = s.svc.WithdrawProfile(r.Context(), p.tenantID, id, p.actor()); err == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------- the page

// payPage shows a link to whoever opens its address. Reading it opens no charge: programs that fetch
// an address to show a preview read it too.
func (s *Server) payPage(w http.ResponseWriter, r *http.Request) {
	if ok, wait := s.pages.take(clientIP(r, s.cfg.TrustProxy)); !ok {
		w.Header().Set("Retry-After", retryAfter(wait))
		http.Error(w, "Muitos pedidos. Tente de novo daqui a pouco.", http.StatusTooManyRequests)
		return
	}
	page := console.PayPage{Sandbox: s.cfg.Env != "production"}
	c, err := s.svc.Checkout(r.Context(), r.PathValue("shop"), r.PathValue("link"))
	switch {
	case errors.Is(err, payments.ErrNotFound):
	case err != nil:
		s.log.Error("payment page", "err", err)
		http.Error(w, "Não conseguimos abrir a página agora. Tente de novo daqui a pouco.", http.StatusInternalServerError)
		return
	default:
		page.State, page.Shop, page.CNPJ, page.City = c.Status, c.Shop, c.CNPJ, c.City
		page.Title, page.Price, page.Until, page.URL, page.Receiver = c.Title, c.Price(), c.Until(), c.URL, c.Receiver
		if c.Status == "open" && !c.Active {
			page.State = "idle"
		}
		if c.Status == "paid" {
			// What one customer owed is paid: whoever has the address may see the receipt.
			if p, err := s.svc.LinkPayment(r.Context(), r.PathValue("shop"), r.PathValue("link"), c.Payments.Last); err == nil {
				page.ReceiptURL = p.ReceiptURL
			}
		}
	}
	if err := page.Render(w); err != nil {
		s.log.Error("payment page", "err", err)
	}
}

// linkEvent is the link as a phone of the shop signed it, for a Nostr app of the customer's to check
// (docs/03 §4.5). One that is paid once is on no relay: here it is read by who has its address.
func (s *Server) linkEvent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if ok, wait := s.pages.take(clientIP(r, s.cfg.TrustProxy)); !ok {
		w.Header().Set("Retry-After", retryAfter(wait))
		problem(w, r, http.StatusTooManyRequests, "rate-limited", "Too many requests", "")
		return
	}
	c, err := s.svc.Checkout(r.Context(), r.PathValue("shop"), r.PathValue("link"))
	if err == nil && c.Event == nil {
		err = payments.ErrNotFound
	}
	if err != nil {
		s.failCustomer(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, c.Event)
}

// payLink begins a payment. One address of the internet gets few of them, so that it cannot by itself
// take all the places of a link (payments.ErrBusy).
func (s *Server) payLink(w http.ResponseWriter, r *http.Request) {
	if ok, wait := s.paying.take(clientIP(r, s.cfg.TrustProxy)); !ok {
		w.Header().Set("Retry-After", retryAfter(wait))
		problem(w, r, http.StatusTooManyRequests, "rate-limited", "Too many requests", "")
		return
	}
	p, err := s.svc.PayLink(r.Context(), r.PathValue("shop"), r.PathValue("link"))
	if err != nil {
		s.failCustomer(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// failCustomer tells a customer's browser that something failed, but not what the bank or the
// platform said about it: that goes to the log.
func (s *Server) failCustomer(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, payments.ErrNotFound):
		problem(w, r, http.StatusNotFound, "not-found", "Not found", "")
	case errors.Is(err, payments.ErrConflict), errors.Is(err, payments.ErrMerchantInactive):
		problem(w, r, http.StatusConflict, "conflict", "The link takes no payments", "")
	case errors.Is(err, payments.ErrBusy):
		w.Header().Set("Retry-After", "60")
		problem(w, r, http.StatusTooManyRequests, "rate-limited", "Too many customers are paying this link", "")
	default:
		s.log.Error("a customer could not pay", "path", r.URL.Path, "err", err)
		problem(w, r, http.StatusServiceUnavailable, "upstream-unavailable", "Try again later", "")
	}
}

func (s *Server) linkPayment(w http.ResponseWriter, r *http.Request) {
	if ok, wait := s.pages.take(clientIP(r, s.cfg.TrustProxy)); !ok {
		w.Header().Set("Retry-After", retryAfter(wait))
		problem(w, r, http.StatusTooManyRequests, "rate-limited", "Too many requests", "")
		return
	}
	p, err := s.svc.LinkPayment(r.Context(), r.PathValue("shop"), r.PathValue("link"), r.PathValue("id"))
	if err != nil {
		s.failCustomer(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}
