package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/authswitch"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/vault"
	"github.com/monolito123/Gooners/payments/platform/internal/webhooks"
	"github.com/monolito123/Gooners/payments/platform/pkg/apipix"
)

// A refund takes the money from the merchant first and gives it to the customer second. One
// transaction debits the wallet, reserves the amount on the payment and writes the refund down
// as pending; only then is the card network or the Pix PSP asked. Their answer ends it:
// succeeded, or failed with every centavo back where it came from. Without an answer it stays
// pending, and ResumeRefunds asks again under the same ID, so nobody is paid twice and nothing
// is lost when a process stops halfway.

// Refund statuses.
const (
	refundPending   = "pending"
	refundSucceeded = "succeeded"
	refundFailed    = "failed"
)

// refundReasons are the reasons a refund may carry (docs/02 §4.6).
var refundReasons = []string{"requested_by_customer", "duplicate", "fraudulent", "product_not_received"}

// ErrRefundFailed is a refund the card network or the Pix PSP refused: nobody was paid, and the
// money is back in the wallet it came from.
var ErrRefundFailed = errors.New("the refund was refused")

// Refund is the API view of a refund.
type Refund struct {
	ID              string            `json:"id"`
	Object          string            `json:"object"`
	PaymentIntentID string            `json:"payment_intent_id"`
	Amount          int64             `json:"amount"`
	Currency        string            `json:"currency"`
	Status          string            `json:"status"`
	Method          string            `json:"method"`
	Reason          string            `json:"reason,omitempty"`
	FailureReason   string            `json:"failure_reason,omitempty"`
	Metadata        map[string]string `json:"metadata,omitempty"`
	CreatedAt       string            `json:"created_at"`

	tenantID, authID, devolucaoID string
}

// RefundInput asks for a refund.
type RefundInput struct {
	PaymentIntentID string
	Amount          int64 // 0 is all that is left to refund
	Reason          string
	Metadata        map[string]string
	// Key identifies the request (the caller's Idempotency-Key). The refund's ID derives from it,
	// so a retry finds what the first attempt did even if that one never answered.
	Key string
}

// refundID is the ID of the refund asked for with key.
func refundID(tenantID, key string) string { return ids.FromSeed("re", []byte(tenantID+"\n"+key)) }

const refundCols = `id, tenant_id::text, payment_intent_id, amount, status, method, COALESCE(reason, ''), COALESCE(failure_reason, ''),
	COALESCE(metadata, 'null'::jsonb), COALESCE(auth_id, ''), COALESCE(devolucao_id, ''), created_at`

func (s *Service) refundBy(ctx context.Context, where string, args ...any) (*Refund, error) {
	r := &Refund{Object: "refund", Currency: s.cfg.Currency}
	var meta []byte
	var created time.Time
	err := s.pool.QueryRow(ctx, `SELECT `+refundCols+` FROM refunds WHERE `+where, args...).Scan(&r.ID, &r.tenantID, &r.PaymentIntentID, &r.Amount, &r.Status, &r.Method, &r.Reason,
		&r.FailureReason, &meta, &r.authID, &r.devolucaoID, &created)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(meta, &r.Metadata)
	r.CreatedAt = created.UTC().Format(time.RFC3339)
	return r, nil
}

// GetRefund loads a refund.
func (s *Service) GetRefund(ctx context.Context, tenantID, id string) (*Refund, error) {
	return s.refundBy(ctx, `tenant_id = $1 AND id = $2`, tenantID, id)
}

// CreateRefund refunds a captured payment: an online refund authorization for cards, a
// devolução for Pix. The merchant's wallet funds it. A crypto payment has no way back to the
// payer the platform could know (the sending address may be an exchange's), so it is refused:
// the merchant returns crypto to the address the customer gives (docs/09 §3.2).
func (s *Service) CreateRefund(ctx context.Context, tenantID string, in RefundInput) (*Refund, error) {
	switch {
	case in.Amount < 0:
		return nil, invalid("amount must be positive")
	case in.Reason != "" && !slices.Contains(refundReasons, in.Reason):
		return nil, invalid("reason is one of %s", strings.Join(refundReasons, ", "))
	}
	id := ids.New("re")
	if in.Key != "" {
		id = refundID(tenantID, in.Key)
	}
	r, err := s.GetRefund(ctx, tenantID, id)
	switch {
	case errors.Is(err, ErrNotFound):
		if err := s.openRefund(ctx, tenantID, id, in); err != nil {
			return nil, err
		}
		if r, err = s.GetRefund(ctx, tenantID, id); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	case r.PaymentIntentID != in.PaymentIntentID || in.Amount > 0 && r.Amount != in.Amount:
		return nil, invalid("this Idempotency-Key was used for another refund")
	}
	if r.Status == refundPending {
		if err := s.runRefund(ctx, r); err != nil {
			// The money is set aside and the refund written down: ResumeRefunds goes on with it.
			s.log.Error("refund without an answer yet", "refund", id, "payment_intent", in.PaymentIntentID, "err", err)
		}
		if r, err = s.GetRefund(ctx, tenantID, id); err != nil {
			return nil, err
		}
	}
	if r.Status == refundFailed {
		return nil, fmt.Errorf("%w: %s (%s)", ErrRefundFailed, r.ID, r.FailureReason)
	}
	return r, nil
}

// openRefund takes the money from the merchant and writes the refund down, both or neither.
func (s *Service) openRefund(ctx context.Context, tenantID, id string, in RefundInput) error {
	pi, err := s.GetIntent(ctx, tenantID, in.PaymentIntentID)
	if err != nil {
		return err
	}
	if pi.Status != StatusCaptured && pi.Status != StatusPartiallyRefunded {
		return fmt.Errorf("%w: only captured payments can be refunded", ErrConflict)
	}
	if pi.Channel == "crypto" {
		return fmt.Errorf("%w: a crypto payment is returned in crypto, to the address the customer gives: "+
			"buy the asset (POST /v1/conversions) and send it (POST /v1/crypto/withdrawals)", ErrConflict)
	}
	amount := in.Amount
	if amount <= 0 {
		left, err := refundable(ctx, s.pool, tenantID, pi.ID, "")
		if err != nil {
			return err
		}
		if amount = left; amount == 0 {
			return invalid("nothing is left to refund")
		}
	}
	shares := reversalShares(pi.MerchantID, pi.splits, pi.SplitReversal, pi.Amount, amount)
	var method, typ, auth, devolucao string
	var ps []ledger.Posting
	if pi.txid != "" {
		method, typ, devolucao = "pix_return", "pix_refund_send", strings.ToLower(id[3:]) // 26 alphanumerics
		ps = append(walletDebits(shares), ledger.Posting{Account: ledger.AccPixInTransit, Direction: ledger.Credit, Amount: amount})
	} else {
		method, typ, auth = "card_credit", "refund", ids.New("auth")
		ps = cardRefund(pi.brand, shares, amount)
	}
	var meta []byte
	if len(in.Metadata) > 0 {
		meta, _ = json.Marshal(in.Metadata)
	}
	_, err = s.postAlso(ctx, tenantID, "refund:"+id, typ, id, ps, func(ctx context.Context, tx pgx.Tx) error {
		left, err := refundable(ctx, tx, tenantID, pi.ID, " FOR UPDATE")
		if err != nil {
			return err
		}
		if amount > left {
			return invalid("amount exceeds the refundable balance (%d)", left)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO refunds (id, tenant_id, payment_intent_id, amount, status, method, auth_id, devolucao_id, reason, metadata)
			VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), NULLIF($8, ''), NULLIF($9, ''), $10)`,
			id, tenantID, pi.ID, amount, refundPending, method, auth, devolucao, in.Reason, meta); err != nil {
			return err
		}
		return recountRefunded(ctx, tx, tenantID, pi.ID)
	})
	return err
}

// refundable is what may still be refunded of a payment: what was captured, less what was
// refunded or returned already, less what a chargeback took for good. An open chargeback
// refuses refunds altogether, since it already returns the money to the customer.
func refundable(ctx context.Context, q querier, tenantID, paymentIntentID, lock string) (int64, error) {
	var status string
	var captured, refunded int64
	err := q.QueryRow(ctx, `SELECT status, amount_captured, amount_refunded FROM payment_intents WHERE tenant_id = $1 AND id = $2`+lock, tenantID, paymentIntentID).Scan(&status, &captured, &refunded)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	if status != StatusCaptured && status != StatusPartiallyRefunded {
		return 0, fmt.Errorf("%w: the payment is %s", ErrConflict, status)
	}
	var open bool
	var lost int64
	if err := q.QueryRow(ctx, `SELECT COALESCE(bool_or(status = ANY($3)), false), COALESCE(sum(amount) FILTER (WHERE status = ANY($4)), 0)::bigint
		FROM disputes WHERE tenant_id = $1 AND payment_intent_id = $2`, tenantID, paymentIntentID,
		[]string{DisputeEvidenceRequired, DisputeRepresented, DisputePreArbitration}, []string{DisputeAccepted, DisputeLost}).Scan(&open, &lost); err != nil {
		return 0, err
	}
	if open {
		return 0, fmt.Errorf("%w: the payment has an open dispute", ErrConflict)
	}
	left := max(captured-refunded-lost, 0)
	if left == 0 && lost > 0 {
		return 0, fmt.Errorf("%w: a chargeback already returned this money to the customer", ErrConflict)
	}
	return left, nil
}

// runRefund asks the network or the PSP to pay a pending refund and records the answer. Asking
// again is safe: both know the refund by the ID it was written down with. Without an answer
// the refund stays pending.
func (s *Service) runRefund(ctx context.Context, r *Refund) error {
	if r.Method == "pix_return" {
		return s.refundPix(ctx, r)
	}
	return s.refundCard(ctx, r)
}

func (s *Service) refundCard(ctx context.Context, r *Refund) error {
	res, err := s.sw.Outcome(ctx, r.authID)
	if errors.Is(err, authswitch.ErrNotFound) { // not sent yet
		res, err = s.authorizeRefund(ctx, r)
	}
	switch {
	case errors.Is(err, authswitch.ErrInFlight):
		return nil // its outcome is on the way, or FinishInterrupted reverses it
	case errors.Is(err, vault.ErrNotFound), errors.Is(err, authswitch.ErrSTANReused):
		return s.failRefund(ctx, r, declineProcessing)
	case err != nil:
		return err
	case res.Approved:
		return s.succeedRefund(ctx, r)
	}
	return s.failRefund(ctx, r, res.Decline.Code)
}

func (s *Service) authorizeRefund(ctx context.Context, r *Refund) (authswitch.Result, error) {
	pi, err := s.GetIntent(ctx, r.tenantID, r.PaymentIntentID)
	if err != nil {
		return authswitch.Result{}, err
	}
	var terminal, mcc, mid, name, city string
	if err := s.pool.QueryRow(ctx, `SELECT a.terminal_id, m.mcc, m.scheme_mid, m.trade_name, m.city FROM authorizations a JOIN merchants m ON m.id = $2
		WHERE a.auth_id = $1`, pi.authID, pi.MerchantID).Scan(&terminal, &mcc, &mid, &name, &city); err != nil {
		return authswitch.Result{}, err
	}
	pan, err := s.vault.RevealPAN(ctx, pi.panToken)
	if err != nil {
		return authswitch.Result{}, err
	}
	// Refunds are not tapped. Their idempotency key on the terminal comes from a namespace the
	// terminal can never use (terminal STANs are digits), derived from the refund ID.
	return s.sw.Authorize(ctx, authswitch.Request{
		AuthID: r.authID, TenantID: r.tenantID, PaymentIntentID: pi.ID, Kind: authswitch.Refund, Amount: r.Amount,
		CurrencyNumeric: s.cfg.CurrencyNumeric, Channel: "card_present", TerminalID: terminal, TerminalSTAN: platformSTAN(r.ID),
		AcquirerID: s.cfg.AcquirerID,
		Card:       authswitch.Card{PAN: pan, PANRef: pi.panToken, EntryMode: "012", Funding: pi.funding, Brand: pi.brand},
		Merchant:   authswitch.Merchant{SchemeMID: mid, MCC: mcc, Name: name, City: city, Country: "BR"},
	})
}

func (s *Service) refundPix(ctx context.Context, r *Refund) error {
	if s.pix == nil {
		return fmt.Errorf("%w: Pix PSP", ErrDisabled)
	}
	var e2e string
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(pix_e2e, '') FROM payment_intents WHERE tenant_id = $1 AND id = $2`, r.tenantID, r.PaymentIntentID).Scan(&e2e); err != nil {
		return err
	}
	// The PSP may have the devolução from an attempt whose answer was lost: ask first.
	d, err := s.pix.GetDevolucao(ctx, e2e, r.devolucaoID)
	if apipix.IsNotFound(err) {
		d, err = s.pix.Devolver(ctx, e2e, r.devolucaoID, apipix.DevolucaoRequest{Valor: apipix.FormatValor(r.Amount), Natureza: "ORIGINAL"})
		if apipix.IsRefused(err) {
			// A repeat of a request that did get through can be refused as a duplicate. The money
			// goes back to the merchant only when the PSP says it has no such devolução.
			refusal := err
			if d, err = s.pix.GetDevolucao(ctx, e2e, r.devolucaoID); apipix.IsNotFound(err) {
				s.log.Warn("the PSP refused a devolução", "refund", r.ID, "err", refusal)
				return s.failRefund(ctx, r, "psp_refused")
			}
		}
	}
	if err != nil {
		return err
	}
	return s.applyDevolucao(ctx, r, d)
}

// applyDevolucao ends a Pix refund whose devolução reached a final status.
func (s *Service) applyDevolucao(ctx context.Context, r *Refund, d *apipix.Devolucao) error {
	switch d.Status {
	case apipix.DevolucaoDevolvido:
		return s.succeedRefund(ctx, r)
	case apipix.DevolucaoNaoRealizado:
		return s.failRefund(ctx, r, "returned_by_payer_bank")
	}
	return nil // EM_PROCESSAMENTO: the webhook or ResumeRefunds brings the end
}

// succeedRefund records that the customer was paid.
func (s *Service) succeedRefund(ctx context.Context, r *Refund) error {
	done := func(ctx context.Context, tx pgx.Tx) error {
		var merchant string
		err := tx.QueryRow(ctx, `UPDATE refunds r SET status = $2, updated_at = now() FROM payment_intents p WHERE r.id = $1 AND r.status = $3 AND p.id = r.payment_intent_id
			RETURNING p.merchant_id`, r.ID, refundSucceeded, refundPending).Scan(&merchant)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // ended meanwhile
		}
		if err != nil {
			return err
		}
		if err := adjust(ctx, tx, adjustment{tenant: r.tenantID, merchant: merchant, paymentIntent: r.PaymentIntentID, kind: adjRefund, subject: "refund:" + r.ID,
			amount: r.Amount, reason: r.Reason, at: s.cfg.Now()}); err != nil {
			return err
		}
		// A held sale is let go with the last centavo of it: returning a little of it would
		// otherwise free all the rest from its review.
		var left int64
		if err := tx.QueryRow(ctx, `SELECT p.amount_captured - COALESCE((SELECT sum(amount) FROM refunds WHERE payment_intent_id = p.id AND status = $2), 0)::bigint
			FROM payment_intents p WHERE p.id = $1`, r.PaymentIntentID, refundSucceeded).Scan(&left); err != nil {
			return err
		}
		if left <= 0 {
			if err := releaseHold(ctx, tx, r.tenantID, r.PaymentIntentID); err != nil {
				return err
			}
		}
		return webhooks.Enqueue(ctx, tx, r.tenantID, "refund.succeeded", map[string]any{"id": r.ID, "payment_intent_id": r.PaymentIntentID, "amount": r.Amount})
	}
	if r.Method != "pix_return" {
		return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return done(ctx, tx) })
	}
	return s.postThen(ctx, r.tenantID, "refund-done:"+r.ID, "pix_refund_confirm", r.ID, outflowConfirmed(r.Amount), done)
}

// failRefund gives a refund's money back to whoever it came from, and the payment its refundable
// amount.
func (s *Service) failRefund(ctx context.Context, r *Refund, why string) error {
	taken, err := s.ledger.Postings(ctx, r.tenantID, "refund:"+r.ID)
	if err != nil {
		return err
	}
	typ := "refund_returned"
	if r.Method == "pix_return" {
		typ = "pix_refund_returned"
	}
	return s.postThen(ctx, r.tenantID, "refund-failed:"+r.ID, typ, r.ID, ledger.Reverse(taken), func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE refunds SET status = $2, failure_reason = $3, updated_at = now() WHERE id = $1 AND status = $4`, r.ID, refundFailed, why, refundPending)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if err := recountRefunded(ctx, tx, r.tenantID, r.PaymentIntentID); err != nil {
			return err
		}
		return webhooks.Enqueue(ctx, tx, r.tenantID, "refund.failed", map[string]any{"id": r.ID, "payment_intent_id": r.PaymentIntentID, "amount": r.Amount, "reason": why})
	})
}

// ResumeRefunds goes on with refunds that got no answer: it asks the network or the PSP about
// each, and sends it when they never heard of it. It reports how many ended.
func (s *Service) ResumeRefunds(ctx context.Context) (int, error) {
	rows, err := s.pool.Query(ctx, `UPDATE refunds SET updated_at = now() WHERE id IN (SELECT id FROM refunds WHERE status = $1 AND updated_at < now() - interval '1 minute' ORDER BY updated_at LIMIT 200)
		RETURNING id, tenant_id::text`, refundPending)
	if err != nil {
		return 0, err
	}
	type pending struct{ id, tenant string }
	todo, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pending, error) {
		var x pending
		return x, r.Scan(&x.id, &x.tenant)
	})
	if err != nil {
		return 0, err
	}
	n := 0
	var failed error
	for _, x := range todo {
		r, err := s.GetRefund(ctx, x.tenant, x.id)
		if err == nil && r.Status == refundPending {
			err = s.runRefund(ctx, r)
		}
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("refund %s: %w", x.id, err))
			continue
		}
		if r, err = s.GetRefund(ctx, x.tenant, x.id); err == nil && r.Status != refundPending {
			n++
		}
	}
	return n, failed
}
