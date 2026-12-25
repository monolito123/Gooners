package payments

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/ids"
)

// An adjustment is money of a sale that went back to its customer, or came back from them, after
// the sale was made: a refund that got through, a sale canceled on its day, a Pix returned under
// the MED, a chargeback and a chargeback won. Each is recorded once, in the transaction that
// makes it final, and counted by exactly one daily statement (statements.go).

// Types of adjustment (kind 7712's, docs/03 §3.2, and med_return).
const (
	adjRefund             = "refund"
	adjReversal           = "reversal"
	adjMEDReturn          = "med_return"
	adjChargeback         = "chargeback"
	adjChargebackReversed = "chargeback_reversed"
)

type adjustment struct {
	tenant, merchant, paymentIntent string
	kind                            string
	subject                         string // what it records: refund:re_…, reversal:pi_…, med:<e2e>:<id>, chargeback:dp_…
	amount                          int64
	reason                          string
	at                              time.Time
}

// adjust records an adjustment; one already recorded stays as it is.
func adjust(ctx context.Context, tx pgx.Tx, a adjustment) error {
	_, err := tx.Exec(ctx, `INSERT INTO adjustments (id, tenant_id, merchant_id, payment_intent_id, type, subject, amount, reason, occurred_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''), $9) ON CONFLICT (tenant_id, subject) DO NOTHING`,
		ids.New("adj"), a.tenant, a.merchant, a.paymentIntent, a.kind, a.subject, a.amount, a.reason, a.at)
	return err
}

// recountRefunded brings a payment's refunded amount and status in line with its refunds, those
// under way included, and the returns made under the MED.
func recountRefunded(ctx context.Context, tx pgx.Tx, tenantID, paymentIntentID string) error {
	_, err := tx.Exec(ctx, `UPDATE payment_intents p SET amount_refunded = x.n, updated_at = now(),
			status = CASE WHEN x.n = 0 THEN $3 WHEN x.n < p.amount_captured THEN $4 ELSE $5 END
		FROM (SELECT LEAST(i.amount_captured, COALESCE((SELECT sum(amount) FROM refunds WHERE payment_intent_id = i.id AND status IN ('pending', 'succeeded')), 0)
				+ COALESCE((SELECT sum(amount) FROM adjustments WHERE payment_intent_id = i.id AND type = 'med_return'), 0))::bigint AS n
			FROM payment_intents i WHERE i.tenant_id = $1 AND i.id = $2) x
		WHERE p.tenant_id = $1 AND p.id = $2 AND p.status IN ($3, $4, $5)`,
		tenantID, paymentIntentID, StatusCaptured, StatusPartiallyRefunded, StatusRefunded)
	return err
}
