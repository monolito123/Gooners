package payments

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/pricing"
)

// What the platform advances to a merchant (docs/07 §1.4). The merchant's risk tier sets the
// price of an advance (pricing.Costs), the most that may be advanced and not yet settled by the
// schemes, and the part of each advance held in the rolling reserve (pricing.Limits). The tier
// is the plan's, lowered one level by each open reason in risk_downgrades (monitoring.go).
//
// A receivable is claimed before anything pays it, which does two things. The exposure limit is
// checked and taken in one step, so concurrent sales and payouts cannot pass it together. And
// a process that stops halfway leaves a claim FinishClaims can resolve, instead of money paid
// against a receivable that still looks unpaid.

// claimTTL is how long a claim holds a receivable. It outlasts the slowest registrar call; a
// claim older than this belongs to a process that stopped.
const claimTTL = 2 * time.Minute

// Journal types that release a receivable.
const (
	journalInstant   = "instant_release"
	journalScheduled = "scheduled_release"
)

var (
	errOverLimit = errors.New("the merchant's advance limit is reached")
	errClaimed   = errors.New("a receivable is no longer pending")
)

// receivableKey is the idempotency key of the one journal that releases a receivable, early or
// on its date: the ledger refuses a second one.
func receivableKey(id int64) string { return fmt.Sprintf("receivable:%d", id) }

// cancelKey is the idempotency key of the journal that reverses a cancelled sale.
func cancelKey(paymentIntentID string) string { return "cancel:" + paymentIntentID }

// querier is the pool or a transaction.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// advance is a receivable about to be paid before its date.
type advance struct {
	id                   int64
	amount, fee, reserve int64
}

// advanceRoom is a merchant's exposure limit and how much of it is taken.
type advanceRoom struct{ limit, exposure int64 }

func (r advanceRoom) left() int64 { return max(r.limit-r.exposure, 0) }

// volumeCache is a merchant's volume as a replica last read it.
type volumeCache struct {
	amount int64
	at     time.Time
}

// volume is what a merchant sold on cards in the last 30 days, net of the merchant discount: the
// base of its exposure limit. Splits count for the merchant that receives them. A replica
// reuses it for baselineTTL, since a busy merchant's sum is too much work for every sale.
func (s *Service) volume(ctx context.Context, tenantID, merchantID string) (int64, error) {
	now, key := s.cfg.Now(), tenantID+"/"+merchantID
	if v, ok := s.volumes.Load(key); ok {
		if c := v.(volumeCache); now.Sub(c.at) < baselineTTL && !now.Before(c.at) {
			return c.amount, nil
		}
	}
	c := volumeCache{at: now}
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(SUM(amount), 0)::bigint FROM receivables
		WHERE tenant_id = $1 AND merchant_id = $2 AND created_at > $3 AND status <> 'reversed'`,
		tenantID, merchantID, now.AddDate(0, 0, -pricing.VolumeDays)).Scan(&c.amount); err != nil {
		return 0, err
	}
	s.volumes.Store(key, c)
	return c.amount, nil
}

// room reads a merchant's exposure: advanced and not yet settled by the schemes, and claimed for
// an advance under way. q is the claim's transaction or the pool.
func (s *Service) room(ctx context.Context, q querier, tenantID string, m *Merchant, volume int64) (advanceRoom, error) {
	r := advanceRoom{limit: s.cfg.Limits.Exposure(m.RiskTier, volume)}
	err := q.QueryRow(ctx, `SELECT
		COALESCE((SELECT SUM(amount) FROM receivables WHERE tenant_id = $1 AND merchant_id = $2 AND status = 'advanced' AND settles_on > $3), 0)::bigint
		+ COALESCE((SELECT SUM(amount) FROM receivables WHERE tenant_id = $1 AND merchant_id = $2 AND status = 'pending' AND claim = 'advance'), 0)::bigint`,
		tenantID, m.ID, pricing.Date(s.cfg.Now())).Scan(&r.exposure)
	return r, err
}

// claimAdvances claims receivables for an advance, all of them or none: errOverLimit when the
// merchant's exposure limit has no room for them, errClaimed when one is no longer pending.
func (s *Service) claimAdvances(ctx context.Context, tx pgx.Tx, tenantID, merchantID string, volume int64, as []advance) error {
	// One claim at a time per merchant, on its row as it is now: its tier may have just changed.
	m, err := s.merchant(ctx, tx.QueryRow(ctx, `SELECT `+merchantCols+` FROM merchants WHERE tenant_id = $1 AND id = $2 FOR NO KEY UPDATE`, tenantID, merchantID))
	if err != nil {
		return err
	}
	r, err := s.room(ctx, tx, tenantID, m, volume)
	if err != nil {
		return err
	}
	var total int64
	ids, fees, reserves := make([]int64, len(as)), make([]int64, len(as)), make([]int64, len(as))
	for i, a := range as {
		total += a.amount
		ids[i], fees[i], reserves[i] = a.id, a.fee, a.reserve
	}
	if total > r.left() {
		return errOverLimit
	}
	// Locked in id order, as a cancellation locks them.
	tag, err := tx.Exec(ctx, `WITH free AS (
			SELECT r.id, u.fee, u.reserve FROM receivables r JOIN unnest($4::bigint[], $5::bigint[], $6::bigint[]) AS u (id, fee, reserve) ON u.id = r.id
			WHERE r.tenant_id = $1 AND r.merchant_id = $2 AND r.status = 'pending' AND NOT r.held AND r.claim IS NULL ORDER BY r.id FOR UPDATE OF r)
		UPDATE receivables r SET claim = 'advance', claimed_until = $3, advance_fee = free.fee, reserve = free.reserve FROM free WHERE r.id = free.id`,
		tenantID, merchantID, s.cfg.Now().Add(claimTTL), ids, fees, reserves)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != int64(len(as)) {
		return errClaimed
	}
	return nil
}

// payAdvance pays a claimed receivable before its date: its instant release, then its new
// status and its reserve lot.
func (s *Service) payAdvance(ctx context.Context, tenantID, merchantID, ref string, a advance) error {
	if err := s.post(ctx, tenantID, receivableKey(a.id), journalInstant, ref, releaseInstant(merchantID, a.amount, a.fee, a.reserve)); err != nil {
		return err
	}
	return s.finishClaim(ctx, a.id, journalInstant)
}

// finishClaim records that a claimed receivable's journal was posted.
func (s *Service) finishClaim(ctx context.Context, id int64, journalType string) error {
	status := map[string]string{journalInstant: "advanced", journalScheduled: "released"}[journalType]
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var tenant, merchant string
		var reserve int64
		err := tx.QueryRow(ctx, `UPDATE receivables SET status = $2, claim = NULL, claimed_until = NULL WHERE id = $1 AND status = 'pending'
			RETURNING tenant_id::text, merchant_id, reserve`, id, status).Scan(&tenant, &merchant, &reserve)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // already finished
		}
		if err != nil || reserve == 0 || status != "advanced" {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO reserve_lots (receivable_id, tenant_id, merchant_id, amount, remaining, releases_on) VALUES ($1, $2, $3, $4, $4, $5)
			ON CONFLICT (receivable_id) DO NOTHING`, id, tenant, merchant, reserve, pricing.Date(s.cfg.Now()).AddDate(0, 0, s.cfg.ReserveDays))
		return err
	})
}

// dropClaims gives receivables back unpaid: they settle on schedule, or back a later advance.
func (s *Service) dropClaims(ctx context.Context, ids []int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE receivables SET claim = NULL, claimed_until = NULL, advance_fee = 0, reserve = 0 WHERE id = ANY($1) AND status = 'pending'`, ids)
	return err
}

func advanceIDs(as []advance) []int64 {
	ids := make([]int64, len(as))
	for i, a := range as {
		ids[i] = a.id
	}
	return ids
}

// claimCancel takes hold of a sale's receivables and reserve lots for its cancellation, all of
// them or none, and returns the postings that take back what was released of the sale: what
// the reserve no longer holds of an advance comes from the wallet.
func (s *Service) claimCancel(ctx context.Context, tenantID, paymentIntentID string) ([]ledger.Posting, error) {
	var ps []ledger.Posting
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		type part struct {
			id          int64
			merchant    string
			amount, fee int64
			status      string
			claimed     bool
		}
		rows, err := tx.Query(ctx, `SELECT id, merchant_id, amount, advance_fee, status, claim IS NOT NULL FROM receivables
			WHERE tenant_id = $1 AND payment_intent_id = $2 ORDER BY id FOR UPDATE`, tenantID, paymentIntentID)
		if err != nil {
			return err
		}
		parts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (part, error) {
			var x part
			return x, r.Scan(&x.id, &x.merchant, &x.amount, &x.fee, &x.status, &x.claimed)
		})
		if err != nil {
			return err
		}
		ids := make([]int64, len(parts))
		for i, x := range parts {
			if x.claimed {
				return fmt.Errorf("%w: money of this sale is moving right now; try again in a moment", ErrConflict)
			}
			ids[i] = x.id
		}
		if _, err := tx.Exec(ctx, `UPDATE receivables SET claim = 'cancel', claimed_until = $2 WHERE id = ANY($1)`, ids, s.cfg.Now().Add(claimTTL)); err != nil {
			return err
		}
		held := map[int64]int64{}
		rows, err = tx.Query(ctx, `UPDATE reserve_lots SET move = 'cancel', move_amount = remaining WHERE receivable_id = ANY($1) AND remaining > 0 AND move IS NULL
			RETURNING receivable_id, remaining`, ids)
		if err != nil {
			return err
		}
		var id, remaining int64
		if _, err := pgx.ForEachRow(rows, []any{&id, &remaining}, func() error { held[id] = remaining; return nil }); err != nil {
			return err
		}
		var moving bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM reserve_lots WHERE receivable_id = ANY($1) AND move <> 'cancel')`, ids).Scan(&moving); err != nil {
			return err
		}
		if moving {
			return fmt.Errorf("%w: money of this sale is moving right now; try again in a moment", ErrConflict)
		}
		ps = nil
		for _, x := range parts {
			switch x.status {
			case "advanced":
				ps = append(ps, ledger.Reverse(releaseInstant(x.merchant, x.amount, x.fee, held[x.id]))...)
			case "released":
				ps = append(ps, ledger.Reverse(releaseScheduled(x.merchant, x.amount))...)
			}
		}
		return nil
	})
	return ps, err
}

// resumeCancel takes over a cancellation whose journal was posted, once its claims lapsed.
func (s *Service) resumeCancel(ctx context.Context, tenantID, paymentIntentID string) error {
	now := s.cfg.Now()
	tag, err := s.pool.Exec(ctx, `UPDATE receivables SET claimed_until = $3 WHERE tenant_id = $1 AND payment_intent_id = $2 AND claim = 'cancel' AND claimed_until < $4`,
		tenantID, paymentIntentID, now.Add(claimTTL), now)
	if err != nil || tag.RowsAffected() > 0 {
		return err
	}
	var underWay bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM receivables WHERE tenant_id = $1 AND payment_intent_id = $2 AND claim = 'cancel')`, tenantID, paymentIntentID).Scan(&underWay); err != nil {
		return err
	}
	if underWay {
		return fmt.Errorf("%w: the sale is being cancelled", ErrConflict)
	}
	return nil
}

// finishCancel closes a cancellation, once the ledger and the network have it.
func (s *Service) finishCancel(ctx context.Context, tenantID, paymentIntentID string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE payment_intents SET status = $3, updated_at = now() WHERE tenant_id = $1 AND id = $2`, tenantID, paymentIntentID, StatusCanceled); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE receivables SET status = 'reversed', claim = NULL, claimed_until = NULL WHERE tenant_id = $1 AND payment_intent_id = $2`, tenantID, paymentIntentID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE reserve_lots SET remaining = 0, move = NULL, move_amount = NULL
			WHERE receivable_id IN (SELECT id FROM receivables WHERE tenant_id = $1 AND payment_intent_id = $2)`, tenantID, paymentIntentID)
		return err
	})
}

// dropCancel gives a sale's receivables and reserve lots back after a cancellation that was not
// posted.
func (s *Service) dropCancel(ctx context.Context, tenantID, paymentIntentID string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE receivables SET claim = NULL, claimed_until = NULL WHERE tenant_id = $1 AND payment_intent_id = $2 AND claim = 'cancel'`, tenantID, paymentIntentID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE reserve_lots SET move = NULL, move_amount = NULL
			WHERE move = 'cancel' AND receivable_id IN (SELECT id FROM receivables WHERE tenant_id = $1 AND payment_intent_id = $2)`, tenantID, paymentIntentID)
		return err
	})
}

// FinishClaims resolves the claims of processes that stopped halfway: when the journal was
// posted, the release or the cancellation is completed, and otherwise the receivable is given
// back. It reports how many it resolved; one that fails does not hold up the others.
func (s *Service) FinishClaims(ctx context.Context) (int, error) {
	rows, err := s.pool.Query(ctx, `SELECT r.id, r.tenant_id::text, r.payment_intent_id, r.claim, COALESCE(j.type, '') FROM receivables r
		LEFT JOIN journals j ON j.tenant_id = r.tenant_id
			AND j.idempotency_key = CASE r.claim WHEN 'cancel' THEN 'cancel:' || r.payment_intent_id ELSE 'receivable:' || r.id END
		WHERE r.claimed_until < $1 ORDER BY r.id LIMIT 1000`, s.cfg.Now())
	if err != nil {
		return 0, err
	}
	type stale struct {
		id                         int64
		tenant, pi, claim, journal string
	}
	todo, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (stale, error) {
		var x stale
		return x, r.Scan(&x.id, &x.tenant, &x.pi, &x.claim, &x.journal)
	})
	if err != nil {
		return 0, err
	}
	n := 0
	var failed error
	canceled := map[string]bool{} // a cancellation claims every receivable of its sale
	for _, x := range todo {
		switch {
		case canceled[x.pi]:
			continue
		case x.claim == "cancel" && x.journal != "":
			canceled[x.pi] = true
			_, err = s.Cancel(ctx, x.tenant, x.pi)
		case x.claim == "cancel":
			canceled[x.pi] = true
			err = s.dropCancel(ctx, x.tenant, x.pi)
		case x.journal != "":
			err = s.finishClaim(ctx, x.id, x.journal)
		default:
			err = s.dropClaims(ctx, []int64{x.id})
		}
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("receivable %d (%s): %w", x.id, x.claim, err))
			continue
		}
		n++
		s.log.Warn("an interrupted release or cancellation was resolved", "receivable", x.id, "claim", x.claim, "journal", x.journal)
	}
	return n, failed
}

// ---------------------------------------------------------------- the rolling reserve

// SettleReserves moves what the reserve owes: it finishes movements that were interrupted, pays
// what merchants still owe after their wallets were used (RecoverShortfalls), the oldest lots
// first, and gives back the lots whose time is up. It reports how many movements it posted;
// one that fails does not hold up the others. Only the holder of the periodic jobs' lease
// runs it.
func (s *Service) SettleReserves(ctx context.Context, now time.Time) (int, error) {
	moved := 0
	var failed error
	// post posts the movements of the lots a query wrote down, and reports how many there were.
	post := func(sql string, args ...any) (int, error) {
		rows, err := s.pool.Query(ctx, sql, args...)
		if err != nil {
			return 0, err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return 0, err
		}
		for _, id := range ids {
			switch ok, err := s.postReserveMove(ctx, id); {
			case err != nil:
				failed = errors.Join(failed, fmt.Errorf("reserve lot %d: %w", id, err))
			case ok:
				moved++
			}
		}
		return len(ids), nil
	}
	if _, err := post(`SELECT receivable_id FROM reserve_lots WHERE move IN ('release', 'use') ORDER BY receivable_id`); err != nil {
		return moved, err
	}

	rows, err := s.pool.Query(ctx, `SELECT b.tenant_id::text, substr(b.account_id, 28), SUM(b.balance)::bigint FROM balances b
		WHERE b.account_id LIKE 'asset.merchant\_recoverable.%'
			AND EXISTS (SELECT 1 FROM reserve_lots l WHERE l.tenant_id = b.tenant_id AND l.merchant_id = substr(b.account_id, 28) AND l.remaining > 0)
		GROUP BY 1, 2 HAVING SUM(b.balance) > 0`)
	if err != nil {
		return moved, err
	}
	type owed struct {
		tenant, merchant string
		amount           int64
	}
	debts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (owed, error) {
		var x owed
		return x, r.Scan(&x.tenant, &x.merchant, &x.amount)
	})
	if err != nil {
		return moved, err
	}
	for _, d := range debts {
		// Each lot gives what is still owed after the lots before it.
		if _, err := post(`WITH l AS (SELECT receivable_id, remaining, COALESCE(SUM(remaining) OVER (ORDER BY releases_on, receivable_id ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING), 0) AS before
				FROM reserve_lots WHERE tenant_id = $1 AND merchant_id = $2 AND remaining > 0 AND move IS NULL)
			UPDATE reserve_lots r SET move = 'use', move_amount = LEAST(l.remaining, $3 - l.before) FROM l
			WHERE r.receivable_id = l.receivable_id AND r.move IS NULL AND r.remaining = l.remaining AND l.before < $3
			RETURNING r.receivable_id`, d.tenant, d.merchant, d.amount); err != nil {
			return moved, err
		}
	}

	for {
		n, err := post(`UPDATE reserve_lots SET move = 'release', move_amount = remaining WHERE move IS NULL AND receivable_id IN (SELECT receivable_id FROM reserve_lots
			WHERE remaining > 0 AND move IS NULL AND releases_on <= $1 ORDER BY receivable_id LIMIT 500) RETURNING receivable_id`, pricing.Date(now))
		if err != nil {
			return moved, err
		}
		if n == 0 {
			return moved, failed
		}
	}
}

// postReserveMove posts a lot's written-down movement and closes it. It reports false when there
// was nothing left to pay.
func (s *Service) postReserveMove(ctx context.Context, id int64) (bool, error) {
	var tenant, merchant, move string
	var amount int64
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT tenant_id::text, merchant_id, move, move_amount, moves FROM reserve_lots WHERE receivable_id = $1 AND move IN ('release', 'use')`, id).
		Scan(&tenant, &merchant, &move, &amount, &n); err != nil {
		return false, err
	}
	key, ref := fmt.Sprintf("reserve:%d:%d", id, n), fmt.Sprint(id)
	var err error
	if move == "release" {
		err = s.post(ctx, tenant, key, "reserve_release", ref, ledger.ReserveRelease(merchant, amount))
	} else {
		// The merchant's debt falls, and with it the client money that needs safeguarding.
		err = s.post(ctx, tenant, key, "reserve_use", ref, append(ledger.ReserveUse(merchant, amount), ledger.SafeguardRelease(amount)...))
	}
	if errors.Is(err, ErrFunds) && move == "use" {
		// The wallet paid the debt meanwhile: the lot stays as it was.
		_, err := s.pool.Exec(ctx, `UPDATE reserve_lots SET move = NULL, move_amount = NULL WHERE receivable_id = $1 AND moves = $2`, id, n)
		return false, err
	}
	if err != nil {
		return false, err
	}
	_, err = s.pool.Exec(ctx, `UPDATE reserve_lots SET remaining = remaining - move_amount, move = NULL, move_amount = NULL, moves = moves + 1
		WHERE receivable_id = $1 AND moves = $2 AND move IS NOT NULL`, id, n)
	return err == nil, err
}

// reservedByDate is when a merchant's reserve returns to its wallet.
func (s *Service) reservedByDate(ctx context.Context, tenantID, merchantID string) ([]map[string]any, error) {
	rows, err := s.pool.Query(ctx, `SELECT releases_on, SUM(remaining)::bigint FROM reserve_lots WHERE tenant_id = $1 AND merchant_id = $2 AND remaining > 0
		GROUP BY releases_on ORDER BY releases_on`, tenantID, merchantID)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	defer rows.Close()
	for rows.Next() {
		var d time.Time
		var n int64
		if err := rows.Scan(&d, &n); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"date": d.Format("2006-01-02"), "amount": n})
	}
	return out, rows.Err()
}
