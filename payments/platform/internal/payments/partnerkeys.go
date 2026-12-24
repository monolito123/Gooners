package payments

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/vault"
)

// When a partner leaves (integration/operations-runbook.md §4.23). What the platform keeps sealed
// for it is under a key of its own (internal/vault/partner.go). Once the partner uses nothing here
// and none of it has to be kept any more, one operator asks for the key to be destroyed and another
// agrees. From then on none of it opens, in a backup either.

// CardRetention is how long a card's number is kept after its last sale. A cardholder can dispute a
// purchase for up to 540 days (Visa Core Rules §11.11.2.4), and a refund needs the number too.
const CardRetention = 540 * 24 * time.Hour

// PurgeCards deletes the numbers of the cards no sale has used for CardRetention.
func (s *Service) PurgeCards(ctx context.Context, now time.Time) (int64, error) {
	if s.vault == nil {
		return 0, nil
	}
	return s.vault.PurgeCards(ctx, now.Add(-CardRetention))
}

// StillHere is something a merchant or a partner still has with the platform.
type StillHere struct {
	What  string `json:"what"`
	Count int64  `json:"count"` // how many, or a balance in its smallest units
	// Until is when the last of it goes by itself.
	Until string `json:"until,omitempty"`
}

func (h StillHere) String() string {
	if h.Until != "" {
		return fmt.Sprintf("%s: %d, the last until %s", h.What, h.Count, h.Until)
	}
	return fmt.Sprintf("%s: %d", h.What, h.Count)
}

func scanStillHere(row pgx.CollectableRow) (h StillHere, err error) {
	var until *time.Time
	if err = row.Scan(&h.What, &h.Count, &until); until != nil {
		h.Until = until.In(brt).Format(time.DateOnly)
	}
	return h, err
}

// open is what a merchant (with an empty merchantID, every merchant of the partner) still has that
// is money, or that can still bring or take money. What it owes is not: that may be written off
// after the merchant has gone.
func (s *Service) open(ctx context.Context, q querier, tenantID, merchantID string) ([]StillHere, error) {
	const of = ` WHERE tenant_id = $1 AND ($2 = '' OR merchant_id = $2)`
	rows, err := q.Query(ctx, `
		SELECT 'in the account ' || a.account_id, sum(b.balance)::bigint, NULL::timestamptz FROM ledger_accounts a JOIN balances b USING (tenant_id, account_id)
			WHERE a.tenant_id = $1 AND a.code = ANY($3) AND ($2 = '' OR split_part(a.account_id, '.', 3) = $2) GROUP BY a.account_id HAVING sum(b.balance) <> 0
		UNION ALL SELECT 'shares of ' || ticker, sum(quantity)::bigint, NULL FROM positions`+of+` GROUP BY ticker HAVING sum(quantity) <> 0
		UNION ALL SELECT 'payments under way', count(*), NULL FROM payment_intents`+of+` AND status IN ('processing', 'requires_action') HAVING count(*) > 0
		UNION ALL SELECT 'crypto received and not settled', count(*), NULL FROM crypto_charges`+of+` AND status IN ('confirming', 'selling', 'held') HAVING count(*) > 0
		UNION ALL SELECT 'refunds under way', count(*), NULL FROM refunds r JOIN payment_intents p ON p.id = r.payment_intent_id
			WHERE r.tenant_id = $1 AND ($2 = '' OR p.merchant_id = $2) AND r.status = 'pending' HAVING count(*) > 0
		UNION ALL SELECT 'Pix on their way back', count(*), NULL FROM pix_returns r JOIN payment_intents p ON p.id = r.payment_intent_id
			WHERE r.tenant_id = $1 AND ($2 = '' OR p.merchant_id = $2) AND r.status = 'pending' HAVING count(*) > 0
		UNION ALL SELECT 'payouts under way', count(*), NULL FROM payouts`+of+` AND status = 'processing' HAVING count(*) > 0
		UNION ALL SELECT 'conversions under way', count(*), NULL FROM conversions`+of+` AND status = 'processing' HAVING count(*) > 0
		UNION ALL SELECT 'crypto withdrawals and payments abroad under way', count(*), NULL FROM asset_transfers`+of+` AND status = 'processing' HAVING count(*) > 0
		UNION ALL SELECT 'orders at B3 not settled', count(*), NULL FROM investment_orders`+of+` AND status IN ('processing', 'executed') HAVING count(*) > 0
		UNION ALL SELECT 'open disputes', count(*), NULL FROM disputes`+of+` AND status = ANY($4) HAVING count(*) > 0`,
		tenantID, merchantID, []string{"liability.merchant_wallet", "liability.merchant_payable", "liability.merchant_reserve", "liability.merchant_holding"}, openDispute)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanStillHere)
}

// inTheWay is what keeps a partner's key from being destroyed: what the partner still uses, and what
// the card networks and the law want kept.
func (s *Service) inTheWay(ctx context.Context, q querier, tenantID string) ([]StillHere, error) {
	rows, err := q.Query(ctx, `
		SELECT 'API keys that still work', count(*), NULL::timestamptz FROM api_clients WHERE tenant_id = $1 AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > now()) HAVING count(*) > 0
		UNION ALL SELECT 'OAuth clients that still work', count(*), NULL FROM oauth_clients WHERE tenant_id = $1 AND revoked_at IS NULL HAVING count(*) > 0
		UNION ALL SELECT 'merchants that are not closed', count(*), NULL FROM merchants WHERE tenant_id = $1 AND status <> $2 HAVING count(*) > 0
		UNION ALL SELECT 'card numbers, for refunds and disputes', count(*), max(last_used_at) + $3::interval FROM card_vault WHERE tenant_id = $1 HAVING count(*) > 0
		UNION ALL SELECT 'crypto transfers with who sent and who received them', count(*), max(created_at) + $4::interval FROM travel_rule_messages
			WHERE tenant_id = $1 AND (ivms101_sealed IS NOT NULL OR ivms101 IS NOT NULL) HAVING count(*) > 0
		UNION ALL SELECT 'crypto payments with who paid them', count(*), max(created_at) + $4::interval FROM crypto_charges
			WHERE tenant_id = $1 AND (payer_sealed IS NOT NULL OR payer IS NOT NULL) HAVING count(*) > 0
		UNION ALL SELECT 'documents of disputes', count(*), max(d.updated_at) + $5::interval FROM dispute_files f JOIN disputes d ON d.id = f.dispute_id
			WHERE f.tenant_id = $1 AND f.sealed IS NOT NULL HAVING count(*) > 0`,
		tenantID, MerchantClosed, CardRetention, s.cfg.TravelRuleRetention, DisputeFileRetention)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, scanStillHere)
	if err != nil {
		return nil, err
	}
	money, err := s.open(ctx, q, tenantID, "")
	return append(out, money...), err
}

func refuseOpen(who string, still []StillHere) error {
	if len(still) == 0 {
		return nil
	}
	words := make([]string, len(still))
	for i, h := range still {
		words[i] = h.String()
	}
	return fmt.Errorf("%w: %s still has %s", ErrConflict, who, strings.Join(words, "; "))
}

// What a partner's key is.
const (
	KeyInUse     = "in_use"
	KeyRequested = "destruction_requested"
	KeyDestroyed = "destroyed"
)

// PartnerKey is the key a partner's data is sealed under, and what became of it.
type PartnerKey struct {
	Object      string `json:"object"` // partner_key
	TenantID    string `json:"tenant_id"`
	KeyID       string `json:"key_id"`
	Status      string `json:"status"`
	CreatedAt   string `json:"created_at"`
	RequestedBy string `json:"requested_by,omitempty"`
	RequestedAt string `json:"requested_at,omitempty"`
	Reason      string `json:"reason,omitempty"`
	DestroyedBy string `json:"destroyed_by,omitempty"`
	DestroyedAt string `json:"destroyed_at,omitempty"`
	// RecoverableUntil is when the KMS deletes a destroyed key. Until then it can bring it back.
	RecoverableUntil string `json:"recoverable_until,omitempty"`
	// InTheWay is what has to end before the key may be destroyed, for a partner asked for by its ID.
	InTheWay []StillHere `json:"in_the_way,omitempty"`
}

func scanPartnerKey(row pgx.CollectableRow) (PartnerKey, error) {
	k := PartnerKey{Object: "partner_key", Status: KeyInUse}
	var created time.Time
	var requested, destroyed, until *time.Time
	err := row.Scan(&k.TenantID, &k.KeyID, &created, &k.RequestedBy, &requested, &k.Reason, &k.DestroyedBy, &destroyed, &until)
	k.CreatedAt = created.UTC().Format(time.RFC3339)
	if requested != nil {
		k.Status, k.RequestedAt = KeyRequested, requested.UTC().Format(time.RFC3339)
	}
	if destroyed != nil {
		k.Status, k.DestroyedAt, k.RecoverableUntil = KeyDestroyed, destroyed.UTC().Format(time.RFC3339), until.UTC().Format(time.RFC3339)
	}
	return k, err
}

func partnerKeys(ctx context.Context, q querier, where string, args ...any) ([]PartnerKey, error) {
	rows, err := q.Query(ctx, `SELECT tenant_id::text, kek_id, created_at, COALESCE(requested_by, ''), requested_at, COALESCE(reason, ''), COALESCE(destroyed_by, ''), destroyed_at,
		recoverable_until FROM partner_keys `+where, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanPartnerKey)
}

// PartnerKeys lists the partners' keys, or the key of one partner with what is in the way of its
// destruction.
func (s *Service) PartnerKeys(ctx context.Context, tenantID string) ([]PartnerKey, error) {
	out, err := partnerKeys(ctx, s.pool, `WHERE $1 = '' OR tenant_id = NULLIF($1, '')::uuid ORDER BY created_at, tenant_id`, tenantID)
	if err == nil && len(out) == 1 && tenantID != "" && out[0].Status != KeyDestroyed {
		out[0].InTheWay, err = s.inTheWay(ctx, s.pool, tenantID)
	}
	return out, err
}

// withPartnerKey runs f with a partner's key held against anybody else who decides about it, and
// returns what became of it.
func (s *Service) withPartnerKey(ctx context.Context, tenantID, actor, why string, f func(context.Context, pgx.Tx, PartnerKey) error) (*PartnerKey, error) {
	switch {
	case strings.TrimSpace(why) == "":
		return nil, invalid("a reason is required")
	case actor == "":
		return nil, invalid("an actor is required")
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		ks, err := partnerKeys(ctx, tx, `WHERE tenant_id = $1 FOR UPDATE`, tenantID)
		if err != nil {
			return err
		}
		if len(ks) == 0 {
			return fmt.Errorf("%w: partner %s has no key: nothing was sealed for it yet", ErrNotFound, tenantID)
		}
		return f(ctx, tx, ks[0])
	})
	if err != nil {
		return nil, err
	}
	ks, err := s.PartnerKeys(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	return &ks[0], nil
}

// CreatePartnerKey has the KMS make a partner's key before anything needs it: the platform makes it
// by itself, unless its own servers have no right to.
func (s *Service) CreatePartnerKey(ctx context.Context, kms vault.KMS, tenantID, reason, actor string) (*PartnerKey, error) {
	ks, err := s.PartnerKeys(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if len(ks) > 0 {
		return nil, fmt.Errorf("%w: the partner has a key, %s", ErrConflict, ks[0].KeyID)
	}
	if _, err := vault.MakePartnerKey(ctx, s.pool, kms, tenantID, s.log); err != nil {
		return nil, err
	}
	return s.withPartnerKey(ctx, tenantID, actor, reason, func(ctx context.Context, tx pgx.Tx, k PartnerKey) error {
		return audit(ctx, tx, tenantID, actor, "partner_key.create", k.KeyID, map[string]any{"reason": reason})
	})
}

// RequestKeyDestruction asks for the key of a partner that left to be destroyed. Another operator
// decides.
func (s *Service) RequestKeyDestruction(ctx context.Context, tenantID, reason, actor string) (*PartnerKey, error) {
	return s.withPartnerKey(ctx, tenantID, actor, reason, func(ctx context.Context, tx pgx.Tx, k PartnerKey) error {
		if k.Status != KeyInUse {
			return fmt.Errorf("%w: the key is %s already", ErrConflict, strings.ReplaceAll(k.Status, "_", " "))
		}
		still, err := s.inTheWay(ctx, tx, tenantID)
		if err != nil {
			return err
		}
		if err := refuseOpen("the partner", still); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE partner_keys SET requested_by = $2, requested_at = $3, reason = $4 WHERE tenant_id = $1`, tenantID, actor, s.cfg.Now(), reason); err != nil {
			return err
		}
		return audit(ctx, tx, tenantID, actor, "partner_key.destroy_request", k.KeyID, map[string]any{"reason": reason})
	})
}

// DecideKeyDestruction destroys a partner's key in the KMS, or leaves it. The operator who asked can
// withdraw the request (reject), never approve it.
func (s *Service) DecideKeyDestruction(ctx context.Context, kms vault.KMS, tenantID string, approve bool, note, actor string) (*PartnerKey, error) {
	return s.withPartnerKey(ctx, tenantID, actor, note, func(ctx context.Context, tx pgx.Tx, k PartnerKey) error {
		if k.Status != KeyRequested {
			return fmt.Errorf("%w: nobody asked for the destruction of this key, which is %s", ErrConflict, strings.ReplaceAll(k.Status, "_", " "))
		}
		if !approve {
			if _, err := tx.Exec(ctx, `UPDATE partner_keys SET requested_by = NULL, requested_at = NULL, reason = NULL WHERE tenant_id = $1`, tenantID); err != nil {
				return err
			}
			return audit(ctx, tx, tenantID, actor, "partner_key.destroy_reject", k.KeyID, map[string]any{"note": note, "requested_by": k.RequestedBy})
		}
		if strings.EqualFold(actor, k.RequestedBy) {
			return fmt.Errorf("%w: another operator than %s has to approve", ErrConflict, k.RequestedBy)
		}
		still, err := s.inTheWay(ctx, tx, tenantID)
		if err != nil {
			return err
		}
		if err := refuseOpen("the partner", still); err != nil {
			return err
		}
		// Should what follows fail, the key is destroyed and the request stays open: approved again,
		// the KMS gives the same answer.
		until, err := kms.Destroy(ctx, k.KeyID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE partner_keys SET destroyed_by = $2, destroyed_at = $3, recoverable_until = $4 WHERE tenant_id = $1`, tenantID, actor, s.cfg.Now(), until); err != nil {
			return err
		}
		if _, err := disableEndpoints(ctx, tx, tenantID, ""); err != nil {
			return err
		}
		return audit(ctx, tx, tenantID, actor, "partner_key.destroy", k.KeyID, map[string]any{"note": note, "requested_by": k.RequestedBy, "recoverable_until": until})
	})
}

// RestorePartnerKey takes a destroyed key into use again, once somebody brought it back in the KMS
// while that was still possible.
func (s *Service) RestorePartnerKey(ctx context.Context, kms vault.KMS, tenantID, reason, actor string) (*PartnerKey, error) {
	return s.withPartnerKey(ctx, tenantID, actor, reason, func(ctx context.Context, tx pgx.Tx, k PartnerKey) error {
		if k.Status != KeyDestroyed {
			return fmt.Errorf("%w: the key is %s", ErrConflict, strings.ReplaceAll(k.Status, "_", " "))
		}
		if err := vault.Works(ctx, kms, k.KeyID); err != nil {
			return fmt.Errorf("%w: the KMS has to bring the key back first (operations-runbook.md §4.23): %v", ErrConflict, err)
		}
		if _, err := tx.Exec(ctx, `UPDATE partner_keys SET requested_by = NULL, requested_at = NULL, reason = NULL, destroyed_by = NULL, destroyed_at = NULL, recoverable_until = NULL
			WHERE tenant_id = $1`, tenantID); err != nil {
			return err
		}
		return audit(ctx, tx, tenantID, actor, "partner_key.restore", k.KeyID, map[string]any{"reason": reason, "destroyed_by": k.DestroyedBy, "destroyed_at": k.DestroyedAt})
	})
}
