package payments

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/netguard"
	"github.com/monolito123/Gooners/payments/platform/internal/pricing"
	"github.com/monolito123/Gooners/payments/platform/internal/registrar"
	"github.com/monolito123/Gooners/payments/platform/internal/webhooks"
)

// Balance is the API view of an account balance (docs/02 §6.2).
type Balance struct {
	AccountID       string           `json:"account_id"`
	Currency        string           `json:"currency"`
	Available       int64            `json:"available"`
	Owed            int64            `json:"owed"` // what the next credits pay before anything is available
	Pending         int64            `json:"pending"`
	Reserved        int64            `json:"reserved"`
	ReservedByDate  []map[string]any `json:"reserved_by_date"` // when the rolling reserve returns to available
	InstantEligible int64            `json:"instant_eligible"`
	Held            int64            `json:"held"` // receivables waiting for a risk review; not in pending
	PendingByDate   []map[string]any `json:"pending_by_date"`
	AsOf            string           `json:"as_of"`
}

// GetBalance reads a merchant account's balance.
func (s *Service) GetBalance(ctx context.Context, tenantID, accountID string) (*Balance, error) {
	m, err := s.merchantByAccount(ctx, tenantID, accountID)
	if err != nil {
		return nil, err
	}
	avail, err := s.ledger.Balance(ctx, tenantID, ledger.MerchantWallet(m.ID))
	if err != nil {
		return nil, err
	}
	owed, err := s.ledger.Balance(ctx, tenantID, ledger.MerchantRecoverable(m.ID))
	if err != nil {
		return nil, err
	}
	reserved, err := s.ledger.Balance(ctx, tenantID, ledger.MerchantReserve(m.ID))
	if err != nil {
		return nil, err
	}
	b := &Balance{AccountID: accountID, Currency: s.cfg.Currency, Available: max(avail-owed, 0), Owed: max(owed-avail, 0), Reserved: reserved, PendingByDate: []map[string]any{}, AsOf: s.cfg.Now().UTC().Format(time.RFC3339)}
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(SUM(amount), 0) FROM receivables WHERE tenant_id = $1 AND merchant_id = $2 AND status = 'pending' AND held`,
		tenantID, m.ID).Scan(&b.Held); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT settles_on, SUM(amount) FROM receivables WHERE tenant_id = $1 AND merchant_id = $2 AND status = 'pending' AND NOT held
		GROUP BY settles_on ORDER BY settles_on`, tenantID, m.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var d time.Time
		var n int64
		if err := rows.Scan(&d, &n); err != nil {
			return nil, err
		}
		b.Pending += n
		b.PendingByDate = append(b.PendingByDate, map[string]any{"date": d.Format("2006-01-02"), "amount": n})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if b.ReservedByDate, err = s.reservedByDate(ctx, tenantID, m.ID); err != nil {
		return nil, err
	}
	if _, ok := s.cfg.Costs.AnnualRate(m.RiskTier); ok && b.Pending > 0 && b.Owed == 0 {
		volume, err := s.volume(ctx, tenantID, m.ID)
		if err != nil {
			return nil, err
		}
		room, err := s.room(ctx, s.pool, tenantID, m, volume)
		if err != nil {
			return nil, err
		}
		b.InstantEligible = min(b.Pending, room.left())
	}
	return b, nil
}

// AccountMerchant returns the merchant that owns an account.
func (s *Service) AccountMerchant(ctx context.Context, tenantID, accountID string) (string, error) {
	m, err := s.merchantByAccount(ctx, tenantID, accountID)
	if err != nil {
		return "", err
	}
	return m.ID, nil
}

// QuoteMerchant returns the merchant a payout quote belongs to.
func (s *Service) QuoteMerchant(ctx context.Context, tenantID, quoteID string) (string, error) {
	var m string
	err := s.pool.QueryRow(ctx, `SELECT merchant_id FROM payout_quotes WHERE tenant_id = $1 AND id = $2`, tenantID, quoteID).Scan(&m)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("%w: quote not found or already used", ErrConflict)
	}
	return m, err
}

// Entries lists the wallet's latest ledger postings and whether there are older ones.
func (s *Service) Entries(ctx context.Context, tenantID, accountID string, limit int, after string) ([]map[string]any, bool, error) {
	m, err := s.merchantByAccount(ctx, tenantID, accountID)
	if err != nil {
		return nil, false, err
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	// The cursor is the last entry's id: its journal and its place in it ("jr_….2").
	afterJournal, afterSeq := "", 0
	if after != "" {
		j, seq, ok := strings.Cut(after, ".")
		n, err := strconv.Atoi(seq)
		if !ok || err != nil || n < 0 {
			return nil, false, invalid("starting_after is an entry id, for example jr_01JBK6E5F6G7H8J9K0M1M2N3P5.1")
		}
		afterJournal, afterSeq = j, n
	}
	es, err := s.ledger.Entries(ctx, tenantID, ledger.MerchantWallet(m.ID), limit+1, afterJournal, afterSeq)
	if err != nil {
		return nil, false, err
	}
	more := len(es) > limit
	if more {
		es = es[:limit]
	}
	out := make([]map[string]any, 0, len(es))
	for _, e := range es {
		out = append(out, map[string]any{"id": fmt.Sprintf("%s.%d", e.JournalID, e.Seq), "journal_id": e.JournalID, "seq": e.Seq, "direction": e.Direction,
			"amount": e.Amount, "type": e.Type, "reference": e.Reference, "posted_at": e.PostedAt.UTC().Format(time.RFC3339)})
	}
	return out, more, nil
}

// Destination of a payout.
type Destination struct {
	Type    string `json:"type"`
	KeyType string `json:"key_type"`
	Key     string `json:"key"`
}

type advanceLine struct {
	ReceivableID int64  `json:"receivable_id"`
	Date         string `json:"receivable_date"`
	Amount       int64  `json:"amount"`
	BusinessDays int    `json:"business_days"`
	Fee          int64  `json:"fee"`
	Reserve      int64  `json:"reserve"` // held in the rolling reserve, not paid out
}

// Quote is the API view of a payout quote (docs/02 §7.1).
type Quote struct {
	ID               string         `json:"id"`
	Object           string         `json:"object"`
	Amount           int64          `json:"amount"`
	Currency         string         `json:"currency"`
	Funding          map[string]any `json:"funding"`
	FeeTotal         int64          `json:"fee_total"`
	NetToDestination int64          `json:"net_to_destination"`
	EffectiveMonthly int64          `json:"effective_monthly_rate_bps"`
	RiskTier         string         `json:"risk_tier"`
	ExpiresAt        string         `json:"expires_at"`
}

// QuotePayout prices a payout: available balance first, then pending receivables in date
// order, each advanced at amount × ((1 + r)^(du/252) − 1), as far as the merchant's exposure
// limit goes. A tier with a rolling reserve advances more than it pays out: the difference
// stays in the merchant's reserve.
func (s *Service) QuotePayout(ctx context.Context, tenantID, accountID string, amount int64, dest Destination) (*Quote, error) {
	if amount <= 0 || amount > MaxAmount {
		return nil, invalid("amount must be positive and at most %d centavos", MaxAmount)
	}
	if dest.Type != "pix" || dest.Key == "" || dest.KeyType == "" {
		return nil, invalid("destination must be a Pix key with key_type")
	}
	m, err := s.merchantByAccount(ctx, tenantID, accountID)
	if err != nil {
		return nil, err
	}
	if dest.KeyType, dest.Key, err = normalizePixKey(dest.KeyType, dest.Key); err != nil {
		return nil, err
	}
	if err := requireMoneyOut(m); err != nil {
		return nil, err // restricted merchants' funds stay held
	}
	avail, owes, err := s.spendable(ctx, tenantID, m.ID)
	if err != nil {
		return nil, err
	}
	fromAvail := min(avail, amount)
	need := amount - fromAvail
	lines := []advanceLine{} // an empty list, never null, when nothing is advanced
	var advanced, fees, reserved int64
	annual, eligible := s.cfg.Costs.AnnualRate(m.RiskTier)
	if need > 0 {
		if owes > 0 {
			return nil, owing(owes)
		}
		if !eligible {
			return nil, fmt.Errorf("%w: available balance is %d and the merchant is not eligible for advances", ErrFunds, avail)
		}
		volume, err := s.volume(ctx, tenantID, m.ID)
		if err != nil {
			return nil, err
		}
		room, err := s.room(ctx, s.pool, tenantID, m, volume)
		if err != nil {
			return nil, err
		}
		type candidate struct {
			id          int64
			day         time.Time
			amount      int64
			arrangement string
		}
		rows, err := s.pool.Query(ctx, `SELECT id, settles_on, amount, COALESCE(arrangement, '') FROM receivables WHERE tenant_id = $1 AND merchant_id = $2 AND status = 'pending' AND NOT held AND claim IS NULL
			ORDER BY settles_on, id LIMIT 1000`, tenantID, m.ID)
		if err != nil {
			return nil, err
		}
		var cands []candidate
		for rows.Next() {
			var c candidate
			if err := rows.Scan(&c.id, &c.day, &c.amount, &c.arrangement); err != nil {
				rows.Close()
				return nil, err
			}
			cands = append(cands, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		key := func(c candidate) registrar.UnitKey {
			return registrar.UnitKey{Document: m.document, Arrangement: c.arrangement, SettlesOn: c.day.Format("2006-01-02")}
		}
		// Only receivables whose UR is free at the registrar can be advanced: another
		// institution may hold a lien on them (docs/07 §1.6).
		var free map[registrar.UnitKey]int64
		if s.registrar != nil && len(cands) > 0 {
			var keys []registrar.UnitKey
			seen := map[registrar.UnitKey]bool{}
			for _, c := range cands {
				if k := key(c); !seen[k] {
					seen[k] = true
					keys = append(keys, k)
				}
			}
			if free, err = s.freeAmounts(ctx, tenantID, m.ID, keys); err != nil {
				return nil, fmt.Errorf("%w: the receivables registrar did not answer: %v", ErrUnavailable, err)
			}
		}
		limited := false
		for _, c := range cands {
			if advanced-reserved >= need {
				break
			}
			if advanced+c.amount > room.left() {
				limited = true
				continue // a smaller one may still fit
			}
			if free != nil {
				if free[key(c)] < c.amount {
					continue
				}
				free[key(c)] -= c.amount
			}
			l := advanceLine{ReceivableID: c.id, Date: c.day.Format("2006-01-02"), Amount: c.amount}
			l.BusinessDays = pricing.BusinessDaysBetween(s.cfg.Now(), c.day)
			l.Fee = pricing.AdvanceFee(l.Amount, annual, l.BusinessDays)
			l.Reserve = s.cfg.Limits.Reserve(m.RiskTier, l.Amount, l.Fee)
			lines = append(lines, l)
			advanced += l.Amount
			fees += l.Fee
			reserved += l.Reserve
		}
		// Whole receivables are advanced; anything above the request stays in the wallet.
		if advanced-reserved < need {
			if limited {
				mAdvanceLimited.Inc("payout")
				return nil, fmt.Errorf("%w: available %d plus the %d that can be advanced within the merchant's limit is less than %d", ErrFunds, avail, advanced-reserved, amount)
			}
			return nil, fmt.Errorf("%w: available %d plus receivables %d is less than %d", ErrFunds, avail, advanced-reserved, amount)
		}
	}
	net := amount - fees
	q := &Quote{ID: ids.New("pq"), Object: "payout_quote", Amount: amount, Currency: s.cfg.Currency, FeeTotal: fees, NetToDestination: net, RiskTier: m.RiskTier,
		Funding:   map[string]any{"from_available": fromAvail, "advanced": advanced, "reserved": reserved, "advance_detail": lines},
		ExpiresAt: s.cfg.Now().Add(s.cfg.QuoteTTL).UTC().Format(time.RFC3339)}
	if eligible {
		q.EffectiveMonthly = int64(pricingMonthlyBps(annual))
	}
	detail, _ := json.Marshal(lines)
	destJSON, _ := json.Marshal(dest)
	if _, err := s.pool.Exec(ctx, `INSERT INTO payout_quotes (id, tenant_id, merchant_id, amount, fee_total, detail, destination, expires_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		q.ID, tenantID, m.ID, amount, fees, detail, destJSON, s.cfg.Now().Add(s.cfg.QuoteTTL)); err != nil {
		return nil, err
	}
	return q, nil
}

// owing refuses to advance anything to a merchant that owes: its next credits are what pays that.
func owing(n int64) error {
	return fmt.Errorf("%w: the merchant owes %d, which its next credits pay first", ErrFunds, n)
}

func pricingMonthlyBps(annual float64) float64 {
	return float64(int64((pow(1+annual, 21.0/252)-1)*10000 + 0.5))
}

// ReleaseDue makes receivables available on their settlement date (standard settlement), a batch
// at a time. One that cannot be released does not hold up the others: its claim lapses, and
// FinishClaims settles what became of it before the next attempt.
func (s *Service) ReleaseDue(ctx context.Context, day time.Time) (int, error) {
	type r struct {
		id            int64
		tenant, merch string
		amount        int64
	}
	n := 0
	var failed error
	for {
		rows, err := s.pool.Query(ctx, `UPDATE receivables SET claim = 'scheduled', claimed_until = $2 WHERE id IN (
				SELECT id FROM receivables WHERE status = 'pending' AND NOT held AND claim IS NULL AND settles_on <= $1 ORDER BY id LIMIT 500 FOR UPDATE SKIP LOCKED)
			RETURNING id, tenant_id::text, merchant_id, amount`, pricing.Date(day), s.cfg.Now().Add(claimTTL))
		if err != nil {
			return n, err
		}
		rs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (r, error) {
			var x r
			return x, row.Scan(&x.id, &x.tenant, &x.merch, &x.amount)
		})
		if err != nil {
			return n, err
		}
		if len(rs) == 0 {
			return n, failed
		}
		for _, x := range rs {
			err := s.post(ctx, x.tenant, receivableKey(x.id), journalScheduled, fmt.Sprint(x.id), releaseScheduled(x.merch, x.amount))
			if err == nil {
				err = s.finishClaim(ctx, x.id, journalScheduled)
			}
			if err != nil {
				failed = errors.Join(failed, fmt.Errorf("receivable %d: %w", x.id, err))
				continue
			}
			n++
		}
	}
}

// RecordSchemeSettlement posts cash received from a scheme against the scheme receivable,
// by hand. ReconcileCardReport is the normal path; this one is for reports that cannot be
// imported line by line, and it is recorded in the audit trail.
func (s *Service) RecordSchemeSettlement(ctx context.Context, tenantID, brand, reportID string, amount int64, actor string) error {
	if actor == "" {
		return invalid("an actor is required")
	}
	if err := s.post(ctx, tenantID, "scheme-settlement:"+reportID, "scheme_settlement", reportID, ledger.SchemeSettlement(brand, amount)); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return audit(ctx, tx, tenantID, actor, "settlement.manual", reportID, map[string]any{"brand": brand, "amount": amount})
	})
}

// WebhookEndpoint is the API view of a webhook endpoint (the secret is returned once).
type WebhookEndpoint struct {
	ID     string   `json:"id"`
	Object string   `json:"object"`
	URL    string   `json:"url"`
	Events []string `json:"events"`
	// SignatureScheme is v1 (a shared secret) or v2a (the partner has the public key).
	SignatureScheme string `json:"signature_scheme"`
	Secret          string `json:"secret,omitempty"` // only when created: rotations return the new one
	PublicKey       string `json:"public_key,omitempty"`
	// Status is enabled, or disabled once DELETE /v1/webhook-endpoints/{id} stopped it.
	Status     string `json:"status,omitempty"`
	CreatedAt  string `json:"created_at,omitempty"`
	DisabledAt string `json:"disabled_at,omitempty"`
}

// ReplayWebhooks schedules an endpoint's deliveries in [since, until) again (docs/02 §10).
func (s *Service) ReplayWebhooks(ctx context.Context, tenantID, endpointID string, since, until time.Time) (int64, error) {
	if until.IsZero() {
		until = s.cfg.Now()
	}
	if !since.Before(until) || since.Before(s.cfg.Now().Add(-webhooks.Kept)) {
		return 0, invalid("since must be before until and within the last 30 days")
	}
	e, err := s.GetWebhookEndpoint(ctx, tenantID, endpointID)
	if err != nil {
		return 0, err
	}
	if e.Status == "disabled" {
		return 0, fmt.Errorf("%w: the endpoint is disabled; create a new one and replay to it", ErrConflict)
	}
	return webhooks.Replay(ctx, s.pool, tenantID, endpointID, since, until)
}

// WebhookPolicy is where partner webhook URLs may point: anywhere in the sandbox (partners'
// local receivers), public https addresses everywhere else.
func (s *Service) WebhookPolicy() netguard.Policy {
	sandbox := s.cfg.Env == "" || s.cfg.Env == "sandbox"
	return netguard.Policy{AllowPrivate: sandbox, RequireHTTPS: !sandbox}
}

// maxEndpoints is how many webhook endpoints a partner may have in use. Each is served on its own,
// so nobody can take up the sender.
const maxEndpoints = 20

// CreateWebhookEndpoint registers an endpoint that is sent events signed under scheme (v1 when
// empty). The key that signs them is stored sealed; only a v1 secret is returned, once.
func (s *Service) CreateWebhookEndpoint(ctx context.Context, tenantID, url, scheme string, events []string) (*WebhookEndpoint, error) {
	if err := s.WebhookPolicy().ValidateURL(ctx, url); err != nil {
		return nil, invalid("%v", err)
	}
	if len(events) == 0 {
		events = []string{"*"}
	}
	e := &WebhookEndpoint{ID: ids.New("we"), Object: "webhook_endpoint", URL: url, Events: events, SignatureScheme: cmp.Or(scheme, webhooks.HMAC),
		Status: "enabled", CreatedAt: s.cfg.Now().UTC().Format(time.RFC3339)}
	key, public, err := webhooks.NewKey(e.SignatureScheme)
	if err != nil {
		return nil, invalid("%v", err)
	}
	e.PublicKey = public
	if public == "" {
		e.Secret = key
	}
	stored, err := s.sealWebhookKey(ctx, tenantID, e.ID, key)
	if err != nil {
		return nil, err
	}
	var inUse int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM webhook_endpoints WHERE tenant_id = $1 AND disabled_at IS NULL`, tenantID).Scan(&inUse); err != nil {
		return nil, err
	}
	if inUse >= maxEndpoints {
		return nil, fmt.Errorf("%w: %d webhook endpoints are in use, the most there can be: stop one first", ErrConflict, inUse)
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO webhook_endpoints (id, tenant_id, url, secret, public_key, events) VALUES ($1, $2, $3, $4, NULLIF($5, ''), $6)`, e.ID, tenantID, url, stored, public, events)
	return e, err
}

func (s *Service) sealWebhookKey(ctx context.Context, tenantID, endpointID, key string) (string, error) {
	if s.vault != nil {
		return s.vault.SealSecret(ctx, tenantID, key, endpointID)
	}
	if s.cfg.Env == "production" {
		return "", fmt.Errorf("%w: the vault is required to store webhook secrets", ErrDisabled)
	}
	return key, nil
}

// RotatedSecret is a webhook endpoint's new signing secret, returned once, or its new public key.
type RotatedSecret struct {
	ID             string    `json:"id"`
	Object         string    `json:"object"`
	Secret         string    `json:"secret,omitempty"`
	PublicKey      string    `json:"public_key,omitempty"`
	PreviousExpiry time.Time `json:"previous_secret_expires_at"`
}

// RotateWebhookSecret gives an endpoint a new key to sign with. The old one keeps signing
// beside it for overlap (default 24 hours, at most 7 days), so the partner can deploy the new
// one without losing a delivery; a leaked secret is rotated with an overlap of zero.
func (s *Service) RotateWebhookSecret(ctx context.Context, tenantID, endpointID, actor string, overlap time.Duration) (*RotatedSecret, error) {
	if overlap < 0 || overlap > 7*24*time.Hour {
		return nil, invalid("overlap_hours is between 0 and 168")
	}
	e, err := s.GetWebhookEndpoint(ctx, tenantID, endpointID)
	if err != nil {
		return nil, err
	}
	key, public, err := webhooks.NewKey(e.SignatureScheme)
	if err != nil {
		return nil, err
	}
	stored, err := s.sealWebhookKey(ctx, tenantID, endpointID, key)
	if err != nil {
		return nil, err
	}
	until := s.cfg.Now().Add(overlap)
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE webhook_endpoints SET previous_secret = secret, previous_until = $4, secret = $3, public_key = NULLIF($5, '') WHERE tenant_id = $1 AND id = $2`,
			tenantID, endpointID, stored, until, public)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return audit(ctx, tx, tenantID, actor, "webhook_endpoint.rotate_secret", endpointID, map[string]any{"overlap_hours": overlap.Hours()})
	})
	if err != nil {
		return nil, err
	}
	out := &RotatedSecret{ID: endpointID, Object: "webhook_secret", PublicKey: public, PreviousExpiry: until.UTC()}
	if public == "" {
		out.Secret = key
	}
	return out, nil
}

func pow(x, y float64) float64 { return math.Pow(x, y) }
