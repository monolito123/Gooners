package payments

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/authswitch"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/webhooks"
)

// ErrCancelWindow is a cancellation asked for after the day of the sale. The network has cleared
// it by then, so a reversal would no longer reach the customer: the sale is refunded instead.
var ErrCancelWindow = fmt.Errorf("%w: a sale is canceled on the day it is made; refund this one", ErrConflict)

// cancelReasons are the reasons a cancellation may carry (docs/02 §4.6).
var cancelReasons = []string{"requested_by_customer", "duplicate", "fraudulent", "abandoned"}

// Cancel undoes a captured card payment on the day it was made, before clearing, or gives up an
// unpaid one (cancelUnpaid). One transaction reverses the sale in the ledger, takes back what
// was released of it and marks the payment canceled. From then on the cancellation is certain,
// and what is left of it, the reversal at the network first of all, is done here or by
// FinishClaims.
func (s *Service) Cancel(ctx context.Context, tenantID, id, reason string) (*Intent, error) {
	if reason != "" && !slices.Contains(cancelReasons, reason) {
		return nil, invalid("reason is one of %s", strings.Join(cancelReasons, ", "))
	}
	pi, err := s.GetIntent(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	switch pi.Status {
	case StatusRequiresPaymentMethod, StatusRequiresAction:
		if err := s.cancelUnpaid(ctx, pi, reason); err != nil {
			return nil, err
		}
		return s.GetIntent(ctx, tenantID, id)
	case StatusCaptured:
	default:
		return nil, fmt.Errorf("%w: cannot cancel a %s payment intent", ErrConflict, pi.Status)
	}
	if pi.authID == "" {
		return nil, fmt.Errorf("%w: captured Pix payments are refunded, not canceled", ErrConflict)
	}
	now := s.cfg.Now()
	if !businessDay(pi.capturedAt).Equal(businessDay(now)) {
		return nil, ErrCancelWindow
	}
	if err := s.cancelSale(ctx, tenantID, pi, reason, now); err != nil {
		return nil, err
	}
	if err := s.finishCancel(ctx, tenantID, id); err != nil {
		s.log.Error("finish a cancellation", "payment_intent", id, "err", err) // FinishClaims goes on with it
	}
	return s.GetIntent(ctx, tenantID, id)
}

// cancelSale reverses a sale in the ledger. If the merchant's wallet cannot cover an instant
// release that was already paid out, the cancellation is refused before anything reaches the
// network. now is the moment the cancellation was accepted: on the day of the sale, so both are
// on the same statement.
func (s *Service) cancelSale(ctx context.Context, tenantID string, pi *Intent, reason string, now time.Time) error {
	sale, err := s.ledger.Postings(ctx, tenantID, "capture:"+pi.ID)
	if err != nil {
		return err
	}
	if len(sale) == 0 {
		return fmt.Errorf("payment %s is captured without a capture journal", pi.ID)
	}
	released, err := s.claimCancel(ctx, tenantID, pi.ID)
	if err != nil {
		return err
	}
	_, err = s.postAlso(ctx, tenantID, cancelKey(pi.ID), "card_capture_reversal", pi.ID, ledger.Merge(append(released, ledger.Reverse(sale)...)), func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE payment_intents SET status = $3, cancellation_reason = NULLIF($5, ''), updated_at = now() WHERE tenant_id = $1 AND id = $2 AND status = $4`,
			tenantID, pi.ID, StatusCanceled, StatusCaptured, reason)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: the payment changed meanwhile", ErrConflict)
		}
		var disputed bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM disputes WHERE tenant_id = $1 AND payment_intent_id = $2 AND (status <> $3 OR recovered < amount))`, tenantID, pi.ID, DisputeWon).Scan(&disputed); err != nil {
			return err
		}
		if disputed {
			return fmt.Errorf("%w: a chargeback already returns this money to the customer", ErrConflict)
		}
		if err := adjust(ctx, tx, adjustment{tenant: tenantID, merchant: pi.MerchantID, paymentIntent: pi.ID, kind: adjReversal, subject: "reversal:" + pi.ID,
			amount: pi.AmountCaptured, reason: reason, at: now}); err != nil {
			return err
		}
		return webhooks.Enqueue(ctx, tx, tenantID, "payment_intent.canceled", canceledEvent(pi.ID, reason))
	})
	if errors.Is(err, ErrFunds) || errors.Is(err, ErrConflict) {
		// Refused for certain: the receivables go on as they were. After any other error the
		// journal may have been posted, so FinishClaims finds out.
		if err := s.dropCancel(ctx, tenantID, pi.ID); err != nil {
			s.log.Error("give a sale's receivables back", "payment_intent", pi.ID, "err", err) // their claims lapse
		}
	}
	return err
}

// finishCancel does what is left of a cancellation the ledger has: the reversal at the network
// (a reversal the network does not answer is stored and forwarded), the platform's claims at
// the registrar, and the sale's receivables and reserve.
func (s *Service) finishCancel(ctx context.Context, tenantID, id string) error {
	pi, err := s.GetIntent(ctx, tenantID, id)
	if err != nil {
		return err
	}
	if _, err := s.sw.Reverse(ctx, pi.authID, 0, "requested_by_merchant"); err != nil && !errors.Is(err, authswitch.ErrAlreadyReversed) {
		return err
	}
	if s.registrar != nil {
		// The platform no longer finances the reversed sale: free its assignments at the
		// registrar. The units' lower totals are registered by the next SyncReceivableUnits.
		rows, err := s.pool.Query(ctx, `SELECT DISTINCT merchant_id FROM receivables WHERE tenant_id = $1 AND payment_intent_id = $2`, tenantID, id)
		if err != nil {
			return err
		}
		merchants, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, m := range merchants {
			key := "capture:" + id
			if m != pi.MerchantID {
				key += ":" + m
			}
			if err := s.registrar.CancelEffect(ctx, key); err != nil {
				s.log.Error("cancel the registrar effect of a reversed sale", "payment_intent", id, "key", key, "err", err)
			}
		}
	}
	return s.closeCancel(ctx, tenantID, id)
}
