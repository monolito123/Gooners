package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/pixout"
	"github.com/monolito123/Gooners/payments/platform/internal/registrar"
	"github.com/monolito123/Gooners/payments/platform/pkg/apipix"
)

// Payout statuses.
const (
	PayoutProcessing = "processing" // the bank has not said what became of it
	PayoutPaid       = "paid"
	PayoutFailed     = "failed" // its money is in the wallet again
)

const (
	// payoutResend is how long a payout the bank never received is still sent. After that the
	// merchant gets the money back, instead of a payment at a time nobody expects.
	payoutResend = 25 * time.Minute
	// payoutUnknown is when operators see one without an outcome (openOutcomes). By then the
	// platform sends it no more, so what they find out at the bank stays true.
	payoutUnknown = 30 * time.Minute
)

// Payout is the API view of a payout.
type Payout struct {
	ID            string `json:"id"`
	Object        string `json:"object"`
	MerchantID    string `json:"merchant_id"`
	Status        string `json:"status"`
	Amount        int64  `json:"amount"`
	Currency      string `json:"currency"`
	Rail          string `json:"rail"`
	EndToEndID    string `json:"end_to_end_id,omitempty"`
	QuoteID       string `json:"quote_id"`
	ScheduleID    string `json:"schedule_id,omitempty"` // the standing payout it is one of
	FailureReason string `json:"failure_reason,omitempty"`
	FailureDetail string `json:"failure_detail,omitempty"` // in the bank's words
	CreatedAt     string `json:"created_at"`
	PaidAt        string `json:"paid_at,omitempty"`

	tenant  string
	to      Destination
	askedAt time.Time
}

// GetPayout returns a payout.
func (s *Service) GetPayout(ctx context.Context, tenantID, id string) (*Payout, error) {
	p := &Payout{ID: id, Object: "payout", Currency: s.cfg.Currency, Rail: "pix", tenant: tenantID}
	var to []byte
	var ended *time.Time
	err := s.pool.QueryRow(ctx, `SELECT p.merchant_id, p.quote_id, COALESCE(p.schedule_id, ''), p.amount, p.status, COALESCE(p.e2e_id, ''), COALESCE(p.reason, ''), COALESCE(p.detail, ''), p.created_at, p.ended_at, q.destination
		FROM payouts p JOIN payout_quotes q ON q.id = p.quote_id WHERE p.tenant_id = $1 AND p.id = $2`, tenantID, id).
		Scan(&p.MerchantID, &p.QuoteID, &p.ScheduleID, &p.Amount, &p.Status, &p.EndToEndID, &p.FailureReason, &p.FailureDetail, &p.askedAt, &ended, &to)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	p.CreatedAt = p.askedAt.UTC().Format(time.RFC3339)
	if ended != nil && p.Status == PayoutPaid {
		p.PaidAt = ended.UTC().Format(time.RFC3339)
	}
	return p, json.Unmarshal(to, &p.to)
}

// ExecutePayout advances the quoted receivables, debits the wallet and sends the Pix.
func (s *Service) ExecutePayout(ctx context.Context, tenantID, quoteID string, by Order) (*Payout, error) {
	if s.payout == nil {
		return nil, fmt.Errorf("%w: payout bank", ErrDisabled)
	}
	var merchantID string
	var amount, fees int64
	var detail []byte
	var expires time.Time
	var used bool
	err := s.pool.QueryRow(ctx, `SELECT merchant_id, amount, fee_total, detail, expires_at, used FROM payout_quotes WHERE tenant_id = $1 AND id = $2`,
		tenantID, quoteID).Scan(&merchantID, &amount, &fees, &detail, &expires, &used)
	if errors.Is(err, pgx.ErrNoRows) || used {
		return nil, fmt.Errorf("%w: quote not found or already used", ErrConflict)
	}
	if err != nil {
		return nil, err
	}
	// Check everything that can refuse the payout before the quote is spent.
	if s.cfg.Now().After(expires) {
		return nil, fmt.Errorf("%w: quote expired at %s", ErrExpired, expires.UTC().Format(time.RFC3339))
	}
	m, err := s.GetMerchant(ctx, tenantID, merchantID)
	if err != nil {
		return nil, err
	}
	if err := requireMoneyOut(m); err != nil {
		return nil, err // restricted or frozen after the quote was issued
	}
	avail, owes, err := s.spendable(ctx, tenantID, merchantID)
	if err != nil {
		return nil, err
	}
	var lines []advanceLine
	_ = json.Unmarshal(detail, &lines)
	as := make([]advance, len(lines))
	for i, l := range lines {
		as[i] = advance{id: l.ReceivableID, amount: l.Amount, fee: l.Fee, reserve: l.Reserve}
		avail += l.Amount - l.Reserve
	}
	switch {
	case owes > 0:
		return nil, owing(owes)
	case avail < amount:
		return nil, fmt.Errorf("%w: the balance changed, and what the quote counted on is no longer there; request a new quote", ErrConflict)
	}
	var volume int64
	if len(as) > 0 {
		if volume, err = s.volume(ctx, tenantID, merchantID); err != nil {
			return nil, err
		}
	}
	// The quote is spent and its receivables claimed in one step: the exposure limit is checked
	// again here, since other sales and payouts may have used it since the quote.
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE payout_quotes SET used = true WHERE tenant_id = $1 AND id = $2 AND NOT used`, tenantID, quoteID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: quote not found or already used", ErrConflict) // a concurrent request spent it
		}
		if len(as) == 0 {
			return nil
		}
		return s.claimAdvances(ctx, tx, tenantID, merchantID, volume, as)
	})
	switch {
	case errors.Is(err, errOverLimit):
		mAdvanceLimited.Inc("payout")
		return nil, fmt.Errorf("%w: %v; request a new quote", ErrConflict, err)
	case errors.Is(err, errClaimed):
		return nil, fmt.Errorf("%w: %v; request a new quote", ErrConflict, err)
	case err != nil:
		return nil, err
	}

	// The assignment of the advanced receivables is registered before any money moves; if the
	// registrar refuses (a lien registered since the quote), the quote is given back.
	if s.registrar != nil && len(as) > 0 {
		reg, err := s.receivableLines(ctx, tenantID, advanceIDs(as))
		if err == nil {
			err = s.commitAdvance(ctx, tenantID, merchantID, "advance:"+quoteID, "payout_advance", quoteID, reg)
		}
		if err != nil {
			if err := s.dropClaims(ctx, advanceIDs(as)); err != nil {
				s.log.Error("give the receivables back", "quote", quoteID, "err", err) // their claims lapse
			}
			_, _ = s.pool.Exec(ctx, `UPDATE payout_quotes SET used = false WHERE tenant_id = $1 AND id = $2`, tenantID, quoteID)
			if errors.Is(err, registrar.ErrUnavailable) {
				return nil, fmt.Errorf("%w: the receivables are committed at the registrar; request a new quote", ErrConflict)
			}
			return nil, fmt.Errorf("%w: the receivables registrar did not answer: %v", ErrUnavailable, err)
		}
	}

	for _, a := range as {
		if err := s.payAdvance(ctx, tenantID, merchantID, quoteID, a); err != nil {
			return nil, err
		}
	}
	return s.pay(ctx, tenantID, merchantID, amount-fees, func(ctx context.Context, tx pgx.Tx, id string) error {
		return s.keepPayout(ctx, tx, id, tenantID, merchantID, quoteID, "", amount-fees, by)
	})
}

// keepPayout writes down a payout, and who ordered it.
func (s *Service) keepPayout(ctx context.Context, tx pgx.Tx, id, tenantID, merchantID, quoteID, scheduleID string, net int64, by Order) error {
	if _, err := tx.Exec(ctx, `INSERT INTO payouts (id, tenant_id, merchant_id, quote_id, schedule_id, amount, status, created_at) VALUES ($1, $2, $3, $4, NULLIF($5, ''), $6, 'processing', $7)`,
		id, tenantID, merchantID, quoteID, scheduleID, net, s.cfg.Now()); err != nil {
		return err
	}
	return audit(ctx, tx, tenantID, by.Actor, "payout.order", id, by.detail(map[string]any{"merchant_id": merchantID, "amount": net}))
}

// pay debits the wallet together with what keep writes, the payout's row for one: from there on it
// is paid or given back. Then it has the bank pay it.
func (s *Service) pay(ctx context.Context, tenantID, merchantID string, net int64, keep func(ctx context.Context, tx pgx.Tx, id string) error) (*Payout, error) {
	id := ids.New("po")
	_, err := s.postAlso(ctx, tenantID, "payout:"+id, "payout_send", id, ledger.PayoutSend(merchantID, net, 0), func(ctx context.Context, tx pgx.Tx) error { return keep(ctx, tx, id) })
	if err != nil {
		return nil, err
	}
	p, err := s.GetPayout(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	ended, err := s.sendPayout(ctx, p)
	if err != nil {
		s.log.Error("book a payout", "payout", id, "err", err) // FinishPayouts does
		return p, nil
	}
	return ended, nil
}

// sendPayout has the bank pay p, and books what it answers. The bank takes a payout's ID as its
// idempotency key: sent again, it is not paid again.
func (s *Service) sendPayout(ctx context.Context, p *Payout) (*Payout, error) {
	res, err := s.payout.Send(ctx, pixout.Transfer{IdempotencyKey: p.ID, Amount: p.Amount, KeyType: strings.ToUpper(p.to.KeyType), Key: p.to.Key, Description: "Repasse " + p.ID})
	return s.concludePayout(ctx, p, res, err)
}

// concludePayout books what the bank says became of p. Without an answer p stays as it is.
func (s *Service) concludePayout(ctx context.Context, p *Payout, res pixout.Result, err error) (*Payout, error) {
	var refused *pixout.Rejection
	switch {
	case errors.As(err, &refused):
		s.log.Warn("the bank refused a payout", "payout", p.ID, "err", err)
		return s.endPayout(ctx, p, PayoutFailed, pixout.Result{Reason: refused.Reason}, FailedRefused)
	case err != nil:
		s.log.Warn("a payout has no outcome yet", "payout", p.ID, "err", err)
	case res.Status == pixout.StatusDone:
		return s.endPayout(ctx, p, PayoutPaid, res, "")
	case res.Status == pixout.StatusFailed:
		return s.endPayout(ctx, p, PayoutFailed, res, FailedRefused)
	case res.Status != pixout.StatusProcessing:
		s.log.Error("a payout has a status the platform does not know", "payout", p.ID, "status", res.Status)
	}
	return p, nil
}

// endPayout books how p ended, once: with the journal go its row and the merchant's webhook. It
// returns p as it is then, which another answer may have decided first.
func (s *Service) endPayout(ctx context.Context, p *Payout, status string, res pixout.Result, reason string) (*Payout, error) {
	key, typ, lines := "payout-done:"+p.ID, "payout_confirm", outflowConfirmed(p.Amount)
	data, what := map[string]any{"id": p.ID, "merchant_id": p.MerchantID, "amount": p.Amount}, "o saque de "+reais(p.Amount)
	if p.ScheduleID != "" {
		data["schedule_id"], what = p.ScheduleID, "o saque programado de "+reais(p.Amount)
	}
	text := what + " caiu na conta."
	if status == PayoutFailed {
		text = what + " não deu certo, e o valor voltou para o seu saldo."
		key, typ, lines = "payout-failed:"+p.ID, "payout_returned", ledger.PayoutReturned(p.MerchantID, p.Amount)
		data["reason"] = reason
	}
	for name, v := range map[string]string{"end_to_end_id": res.EndToEndID, "detail": res.Reason} {
		if v != "" {
			data[name] = v
		}
	}
	err := s.postThen(ctx, p.tenant, key, typ, p.ID, lines, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE payouts SET status = $2, transfer_id = NULLIF($3, ''), e2e_id = NULLIF($4, ''), reason = NULLIF($5, ''), detail = NULLIF($6, ''), ended_at = $7, updated_at = now()
			WHERE id = $1 AND status = 'processing'`, p.ID, status, res.ID, res.EndToEndID, reason, res.Reason, s.cfg.Now())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errEnded
		}
		if err := s.tell(ctx, tx, p.tenant, p.MerchantID, "payout."+status, data, text); err != nil || p.ScheduleID == "" {
			return err
		}
		return s.scheduleOutcome(ctx, tx, p.ScheduleID, reason)
	})
	if err != nil && !errors.Is(err, errEnded) {
		return nil, err
	}
	if err == nil && status == PayoutPaid {
		mPayout.Observe(s.cfg.Now().Sub(p.askedAt).Seconds())
	}
	return s.GetPayout(ctx, p.tenant, p.ID)
}

// FinishPayouts asks the bank what became of the payouts without an outcome, and deals with those
// it never received. It returns how many ended.
func (s *Service) FinishPayouts(ctx context.Context) (int, error) {
	if s.payout == nil {
		return 0, nil
	}
	// A request's own call to the bank has ended after half a minute.
	return s.resume(ctx, `UPDATE payouts SET updated_at = now() WHERE id IN (SELECT id FROM payouts WHERE status = 'processing' AND updated_at < now() - interval '30 seconds'
		ORDER BY updated_at LIMIT 200 FOR UPDATE SKIP LOCKED) RETURNING tenant_id::text, id`, func(ctx context.Context, x openRow) (bool, error) {
		p, err := s.GetPayout(ctx, x.tenant, x.id)
		if err != nil || p.Status != PayoutProcessing {
			return false, err
		}
		res, err := s.payout.Get(ctx, p.ID)
		if errors.Is(err, pixout.ErrNotFound) {
			p, err = s.payoutNotReceived(ctx, p)
		} else {
			p, err = s.concludePayout(ctx, p, res, err)
		}
		return err == nil && p.Status != PayoutProcessing, err
	})
}

// payoutNotReceived sends a payout the bank does not know again, or gives its money back: when the
// merchant asked too long ago, or may no longer move money out.
func (s *Service) payoutNotReceived(ctx context.Context, p *Payout) (*Payout, error) {
	if s.cfg.Now().Sub(p.askedAt) > payoutResend {
		return s.endPayout(ctx, p, PayoutFailed, pixout.Result{}, FailedNotReceived)
	}
	m, err := s.GetMerchant(ctx, p.tenant, p.MerchantID)
	if err != nil {
		return nil, err
	}
	if err := requireMoneyOut(m); err != nil {
		s.log.Info("a payout that had not left is given back", "payout", p.ID, "why", err)
		return s.endPayout(ctx, p, PayoutFailed, pixout.Result{}, FailedByOperator)
	}
	return s.sendPayout(ctx, p)
}

// settlePayout books what an operator found out at the bank about a payout (SettleOutcome).
func (s *Service) settlePayout(ctx context.Context, tenantID string, v Verdict) (time.Time, func() (string, error), error) {
	p, err := s.GetPayout(ctx, tenantID, v.ID)
	if err != nil {
		return time.Time{}, nil, err
	}
	switch {
	case p.Status != PayoutProcessing:
		return p.askedAt, nil, errEnded
	case s.cfg.Now().Sub(p.askedAt) < payoutUnknown:
		return p.askedAt, nil, fmt.Errorf("%w: the platform still sends it, and asks the bank every minute", ErrConflict)
	case v.Done && !apipix.ValidEndToEndID(v.Ref):
		return p.askedAt, nil, invalid("the number of a Pix that was paid is its end-to-end ID, 32 letters and digits")
	}
	return p.askedAt, func() (string, error) {
		if v.Done {
			p, err = s.endPayout(ctx, p, PayoutPaid, pixout.Result{EndToEndID: v.Ref}, "")
		} else {
			p, err = s.endPayout(ctx, p, PayoutFailed, pixout.Result{}, FailedByOperator)
		}
		if err != nil {
			return "", err
		}
		return p.Status, nil
	}, nil
}
