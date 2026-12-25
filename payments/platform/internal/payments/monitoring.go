package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/kyb"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/pricing"
	"github.com/monolito123/Gooners/payments/platform/internal/risk"
	"github.com/monolito123/Gooners/payments/platform/internal/webhooks"
)

// The watch on merchants (docs/01 §7.3, docs/07 §1.4). Every day each merchant's disputes are
// measured against the card schemes' monitoring programmes, and its fraud and its typical sale
// against its own past. A merchant that gets close to a programme, or changes suddenly, is
// advanced less: each open reason lowers its risk tier one level, which cuts its exposure limit
// and raises its reserve at once. Reasons open by themselves and are closed by an operator who
// looked into them.

// Reasons that lower a merchant's risk tier.
const (
	LowerDisputeRatio = "dispute_ratio" // 60% of a monitoring programme's threshold
	LowerFraudSpike   = "fraud_spike"   // confirmed fraud rose suddenly
	LowerTicketShift  = "ticket_shift"  // the typical sale is suddenly much larger
	LowerJournalFork  = "journal_fork"  // a terminal signed two histories (docs/03 §7.1)
	LowerKYBChange    = "kyb_change"    // the company's registration changed
)

// lowerTier opens a reason that lowers a merchant's risk tier, with its audit row and the
// partner's event. It reports false when the reason was already open.
func (s *Service) lowerTier(ctx context.Context, tx pgx.Tx, tenantID, merchantID, reason string, detail any) (bool, error) {
	m, err := s.lockMerchant(ctx, tx, tenantID, merchantID)
	if err != nil {
		return false, err
	}
	d, _ := json.Marshal(detail)
	tag, err := tx.Exec(ctx, `INSERT INTO risk_downgrades (id, tenant_id, merchant_id, reason, detail) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (merchant_id, reason) WHERE cleared_at IS NULL DO NOTHING`, ids.New("rdg"), tenantID, merchantID, reason, d)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	s.log.Warn("merchant's risk tier lowered", "merchant", merchantID, "reason", reason, "detail", string(d))
	return true, s.tierChanged(ctx, tx, tenantID, m, "risk:monitoring", "merchant.risk_tier_lowered", map[string]any{"reason": reason, "detail": detail})
}

func (s *Service) lockMerchant(ctx context.Context, tx pgx.Tx, tenantID, merchantID string) (*Merchant, error) {
	return s.merchant(ctx, tx.QueryRow(ctx, `SELECT `+merchantCols+` FROM merchants WHERE tenant_id = $1 AND id = $2 FOR NO KEY UPDATE`, tenantID, merchantID))
}

// tierChanged records a change to what the platform advances to a merchant: the audit row with
// the tiers before and after, and account.reserve.changed when the effective tier moved.
func (s *Service) tierChanged(ctx context.Context, tx pgx.Tx, tenantID string, before *Merchant, actor, action string, detail map[string]any) error {
	after, err := s.merchant(ctx, tx.QueryRow(ctx, `SELECT `+merchantCols+` FROM merchants WHERE tenant_id = $1 AND id = $2`, tenantID, before.ID))
	if err != nil {
		return err
	}
	detail["from"], detail["to"] = before.RiskTier, after.RiskTier
	if err := audit(ctx, tx, tenantID, actor, action, before.ID, detail); err != nil || before.RiskTier == after.RiskTier {
		return err
	}
	return webhooks.Enqueue(ctx, tx, tenantID, "account.reserve.changed", map[string]any{"id": after.AccountID, "object": "account", "merchant_id": after.ID,
		"risk_tier": after.RiskTier, "previous_risk_tier": before.RiskTier, "reserve_bps": s.cfg.Limits[after.RiskTier].ReserveBps, "reasons": after.RiskReasons})
}

// ClearDowngrade closes a reason that lowers a merchant's risk tier, once an operator has looked
// into it. What the operator saw does not open the reason again; new events do.
func (s *Service) ClearDowngrade(ctx context.Context, tenantID, merchantID, reason, note, actor string) (*MerchantRisk, error) {
	if note == "" {
		return nil, invalid("a note is required")
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		m, err := s.lockMerchant(ctx, tx, tenantID, merchantID)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE risk_downgrades SET cleared_at = $4, cleared_by = $5, clear_note = $6 WHERE tenant_id = $1 AND merchant_id = $2 AND reason = $3 AND cleared_at IS NULL`,
			tenantID, merchantID, reason, s.cfg.Now(), actor, note)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: %q is not lowering the merchant's tier", ErrNotFound, reason)
		}
		return s.tierChanged(ctx, tx, tenantID, m, actor, "merchant.risk_reason_cleared", map[string]any{"reason": reason, "note": note})
	})
	if err != nil {
		return nil, err
	}
	return s.MerchantRisk(ctx, tenantID, merchantID)
}

// SetMerchantTier changes the risk tier of a merchant's plan: an operator's judgement of its
// history. Open reasons keep lowering it from there.
func (s *Service) SetMerchantTier(ctx context.Context, tenantID, merchantID, tier, reason, actor string) (*MerchantRisk, error) {
	if !slices.Contains([]string{"A", "B", "C", "D"}, tier) {
		return nil, invalid("tier is A, B, C or D")
	}
	if reason == "" {
		return nil, invalid("a reason is required")
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		m, err := s.lockMerchant(ctx, tx, tenantID, merchantID)
		if err != nil {
			return err
		}
		if m.Plan.Tier == tier {
			return fmt.Errorf("%w: the merchant's plan is already tier %s", ErrConflict, tier)
		}
		plan := m.Plan
		plan.Tier = tier
		b, _ := json.Marshal(plan)
		if _, err := tx.Exec(ctx, `UPDATE merchants SET plan = $3 WHERE tenant_id = $1 AND id = $2`, tenantID, merchantID, b); err != nil {
			return err
		}
		return s.tierChanged(ctx, tx, tenantID, m, actor, "merchant.tier", map[string]any{"plan_from": m.Plan.Tier, "plan_to": tier, "reason": reason})
	})
	if err != nil {
		return nil, err
	}
	return s.MerchantRisk(ctx, tenantID, merchantID)
}

// MerchantRisk is what operators see of a merchant's advances: its tier and why, its limit and how
// much of it is used, its reserve, and its latest monitoring ratios.
type MerchantRisk struct {
	MerchantID     string           `json:"merchant_id"`
	PlanTier       string           `json:"plan_tier"`
	RiskTier       string           `json:"risk_tier"`
	Reasons        []RiskReason     `json:"reasons"`
	Volume30d      int64            `json:"volume_30d"`
	ExposureLimit  int64            `json:"exposure_limit"`
	Exposure       int64            `json:"exposure"`
	ReserveBps     int64            `json:"reserve_bps"`
	Reserved       int64            `json:"reserved"`
	ReservedByDate []map[string]any `json:"reserved_by_date"`
	Owed           int64            `json:"owed"` // chargebacks and returns the merchant has not covered
	Monitoring     []Monitoring     `json:"monitoring"`
}

// RiskReason is an open reason that lowers a merchant's tier.
type RiskReason struct {
	Reason string          `json:"reason"`
	Detail json.RawMessage `json:"detail"`
	Since  time.Time       `json:"since"`
}

// Monitoring is a merchant's day against one scheme programme.
type Monitoring struct {
	Programme    string `json:"programme"`
	Day          string `json:"day"`
	Disputes     int64  `json:"disputes"`
	Sales        int64  `json:"sales"`
	RatioBps     int64  `json:"ratio_bps"`
	ThresholdBps int64  `json:"threshold_bps"`
	Level        string `json:"level"`
}

// MerchantRisk reads a merchant's advance limits, reserve and monitoring, for operators.
func (s *Service) MerchantRisk(ctx context.Context, tenantID, merchantID string) (*MerchantRisk, error) {
	m, err := s.GetMerchant(ctx, tenantID, merchantID)
	if err != nil {
		return nil, err
	}
	r := &MerchantRisk{MerchantID: m.ID, PlanTier: m.Plan.Tier, RiskTier: m.RiskTier, ReserveBps: s.cfg.Limits[m.RiskTier].ReserveBps}
	s.volumes.Delete(tenantID + "/" + m.ID) // an operator sees today's figures, not the cached ones
	if r.Volume30d, err = s.volume(ctx, tenantID, m.ID); err != nil {
		return nil, err
	}
	room, err := s.room(ctx, s.pool, tenantID, m, r.Volume30d)
	if err != nil {
		return nil, err
	}
	r.ExposureLimit, r.Exposure = room.limit, room.exposure
	if r.Reserved, err = s.ledger.Balance(ctx, tenantID, ledger.MerchantReserve(m.ID)); err != nil {
		return nil, err
	}
	if r.Owed, err = s.ledger.Balance(ctx, tenantID, ledger.MerchantRecoverable(m.ID)); err != nil {
		return nil, err
	}
	if r.ReservedByDate, err = s.reservedByDate(ctx, tenantID, m.ID); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT reason, COALESCE(detail, 'null'), created_at FROM risk_downgrades WHERE tenant_id = $1 AND merchant_id = $2 AND cleared_at IS NULL ORDER BY created_at`,
		tenantID, m.ID)
	if err != nil {
		return nil, err
	}
	if r.Reasons, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (RiskReason, error) {
		var x RiskReason
		var d []byte
		err := row.Scan(&x.Reason, &d, &x.Since)
		x.Detail = d
		return x, err
	}); err != nil {
		return nil, err
	}
	rows, err = s.pool.Query(ctx, `SELECT DISTINCT ON (programme) programme, to_char(day, 'YYYY-MM-DD'), disputes, sales, ratio_bps, threshold_bps, level FROM merchant_monitoring
		WHERE tenant_id = $1 AND merchant_id = $2 ORDER BY programme, day DESC`, tenantID, m.ID)
	if err != nil {
		return nil, err
	}
	r.Monitoring, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Monitoring, error) {
		var x Monitoring
		return x, row.Scan(&x.Programme, &x.Day, &x.Disputes, &x.Sales, &x.RatioBps, &x.ThresholdBps, &x.Level)
	})
	if r.Reasons == nil {
		r.Reasons = []RiskReason{}
	}
	if r.Monitoring == nil {
		r.Monitoring = []Monitoring{}
	}
	return r, err
}

// Downgrade is a merchant advanced less than its plan allows, for the operators' list.
type Downgrade struct {
	MerchantID string `json:"merchant_id"`
	TradeName  string `json:"trade_name"`
	PlanTier   string `json:"plan_tier"`
	RiskReason
}

// Downgrades are a tenant's open reasons that lower merchants' tiers, the newest first.
func (s *Service) Downgrades(ctx context.Context, tenantID string) ([]Downgrade, error) {
	rows, err := s.pool.Query(ctx, `SELECT d.merchant_id, m.trade_name, COALESCE(m.plan ->> 'tier', m.plan ->> 'Tier', ''), d.reason, COALESCE(d.detail, 'null'), d.created_at
		FROM risk_downgrades d JOIN merchants m ON m.id = d.merchant_id WHERE d.tenant_id = $1 AND d.cleared_at IS NULL ORDER BY d.created_at DESC, d.id LIMIT 200`, tenantID)
	if err != nil {
		return nil, err
	}
	return pgx.AppendRows([]Downgrade{}, rows, func(r pgx.CollectableRow) (Downgrade, error) {
		var x Downgrade
		var d []byte
		err := r.Scan(&x.MerchantID, &x.TradeName, &x.PlanTier, &x.Reason, &d, &x.Since)
		x.Detail = d
		return x, err
	})
}

// MonitoringHour is the hour (Brasília time) from which each day's monitoring runs.
const MonitoringHour = 4

// MonitorMerchants measures every merchant with recent disputes against the schemes' programmes,
// and looks for fraud spikes and ticket shifts. It lowers the tier of the merchants that need
// it and reports how many it lowered.
func (s *Service) MonitorMerchants(ctx context.Context, now time.Time) (int, error) {
	type finding struct {
		tenant, merchant, reason string
		detail                   map[string]any
	}
	var found []finding
	day := pricing.Date(now)
	// lastCleared is when an operator last closed the reason: what happened before it has been
	// looked into and does not open the reason again.
	const lastCleared = `COALESCE((SELECT MAX(cleared_at) FROM risk_downgrades r WHERE r.merchant_id = %s.merchant_id AND r.reason = '%s'), '-infinity')`

	for _, p := range s.cfg.Programmes {
		rows, err := s.pool.Query(ctx, `WITH d AS (
				SELECT d.tenant_id, d.merchant_id, count(*) AS disputes, count(*) FILTER (WHERE d.created_at > `+fmt.Sprintf(lastCleared, "d", LowerDisputeRatio)+`) AS fresh
				FROM disputes d WHERE d.scheme = $1 AND d.created_at > $2::timestamptz - interval '30 days' AND d.created_at <= $2 GROUP BY 1, 2)
			SELECT d.tenant_id::text, d.merchant_id, d.disputes, d.fresh, p.month, p.before FROM d, LATERAL (
				SELECT count(*) FILTER (WHERE captured_at > $2::timestamptz - interval '30 days') AS month, count(*) FILTER (WHERE captured_at <= $2::timestamptz - interval '30 days') AS before
				FROM payment_intents i WHERE i.tenant_id = d.tenant_id AND i.merchant_id = d.merchant_id AND i.card_brand = $1 AND i.status <> 'canceled'
					AND i.captured_at > $2::timestamptz - interval '60 days' AND i.captured_at <= $2) p ORDER BY 1, 2`, p.Brand, now)
		if err != nil {
			return 0, err
		}
		type measured struct {
			tenant, merchant               string
			disputes, fresh, month, before int64
		}
		ms, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (measured, error) {
			var x measured
			return x, r.Scan(&x.tenant, &x.merchant, &x.disputes, &x.fresh, &x.month, &x.before)
		})
		if err != nil {
			return 0, err
		}
		for _, x := range ms {
			sales := x.month
			if p.PriorMonth {
				// A merchant that sold less the month before is growing: its own month is fairer.
				sales = max(x.before, x.month)
			}
			ratio, level := risk.RatioBps(x.disputes, sales), p.Level(x.disputes, sales)
			if _, err := s.pool.Exec(ctx, `INSERT INTO merchant_monitoring (tenant_id, merchant_id, programme, day, disputes, sales, ratio_bps, threshold_bps, level)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) ON CONFLICT (tenant_id, merchant_id, programme, day)
				DO UPDATE SET disputes = EXCLUDED.disputes, sales = EXCLUDED.sales, ratio_bps = EXCLUDED.ratio_bps, threshold_bps = EXCLUDED.threshold_bps, level = EXCLUDED.level`,
				x.tenant, x.merchant, p.Name, day, x.disputes, sales, ratio, p.RatioBps, level); err != nil {
				return 0, err
			}
			if p.Level(x.fresh, sales) != risk.WatchOK {
				found = append(found, finding{x.tenant, x.merchant, LowerDisputeRatio, map[string]any{"programme": p.Name, "level": level, "ratio_bps": ratio, "threshold_bps": p.RatioBps, "disputes": x.disputes, "sales": sales}})
			}
		}
		// The schemes watch the acquirer's portfolio too.
		if _, err := s.pool.Exec(ctx, `INSERT INTO platform_monitoring (programme, day, events, total, ratio_bps)
			SELECT $1, $2::date, d.n, p.n, CASE WHEN d.n = 0 THEN 0 WHEN p.n = 0 THEN 10000 ELSE d.n * 10000 / p.n END
			FROM (SELECT count(*) AS n FROM disputes WHERE scheme = $3 AND created_at > $4::timestamptz - interval '30 days' AND created_at <= $4) d,
				(SELECT count(*) AS n FROM payment_intents WHERE card_brand = $3 AND status <> 'canceled' AND captured_at > $4::timestamptz - interval '30 days' AND captured_at <= $4) p
			ON CONFLICT (programme, day) DO UPDATE SET events = EXCLUDED.events, total = EXCLUDED.total, ratio_bps = EXCLUDED.ratio_bps`,
			p.Name, day, p.Brand, now); err != nil {
			return 0, err
		}
	}
	// Card testing, the platform's own measure of what Visa's programme calls enumeration.
	if _, err := s.pool.Exec(ctx, `INSERT INTO platform_monitoring (programme, day, events, total, ratio_bps)
		SELECT 'card_testing', $1::date, a.n, a.total, CASE WHEN a.total = 0 THEN 0 ELSE a.n * 10000 / a.total END
		FROM (SELECT count(*) FILTER (WHERE server_signals && $2::text[]) AS n, count(*) AS total FROM risk_assessments WHERE created_at > $3::timestamptz - interval '30 days' AND created_at <= $3) a
		ON CONFLICT (programme, day) DO UPDATE SET events = EXCLUDED.events, total = EXCLUDED.total, ratio_bps = EXCLUDED.ratio_bps`,
		day, []string{risk.SigCardTesting, risk.SigBINSpread}, now); err != nil {
		return 0, err
	}

	// Fraud confirmed by a chargeback or by a review: this week against the four before it.
	rows, err := s.pool.Query(ctx, `SELECT f.tenant_id::text, f.merchant_id,
			count(*) FILTER (WHERE f.at > $1::timestamptz - interval '7 days' AND f.at > `+fmt.Sprintf(lastCleared, "f", LowerFraudSpike)+`),
			count(*) FILTER (WHERE f.at <= $1::timestamptz - interval '7 days')
		FROM (SELECT tenant_id, merchant_id, created_at AS at FROM disputes WHERE category = 'fraud' AND created_at > $1::timestamptz - interval '35 days' AND created_at <= $1
			UNION ALL SELECT tenant_id, merchant_id, reviewed_at FROM risk_assessments WHERE review_status = 'fraud' AND reviewed_at > $1::timestamptz - interval '35 days' AND reviewed_at <= $1) f
		GROUP BY 1, 2`, now)
	if err != nil {
		return 0, err
	}
	var tenant, merchant string
	var week, before int64
	if _, err := pgx.ForEachRow(rows, []any{&tenant, &merchant, &week, &before}, func() error {
		if risk.FraudSpike(week, before) {
			found = append(found, finding{tenant, merchant, LowerFraudSpike, map[string]any{"last_7_days": week, "previous_28_days": before}})
		}
		return nil
	}); err != nil {
		return 0, err
	}

	// The typical sale: this week's median against the 30 days before it. A shift an operator
	// accepted is the merchant's new normal, so it is not raised again until the window before
	// it has caught up.
	rows, err = s.pool.Query(ctx, `SELECT i.tenant_id::text, i.merchant_id, count(*) FILTER (WHERE i.week), COALESCE(percentile_cont(0.5) WITHIN GROUP (ORDER BY i.amount) FILTER (WHERE i.week), 0)::bigint,
			count(*) FILTER (WHERE NOT i.week), COALESCE(percentile_cont(0.5) WITHIN GROUP (ORDER BY i.amount) FILTER (WHERE NOT i.week), 0)::bigint
		FROM (SELECT tenant_id, merchant_id, amount, captured_at > $1::timestamptz - interval '7 days' AS week FROM payment_intents
			WHERE channel = 'card_present' AND captured_at > $1::timestamptz - interval '37 days' AND captured_at <= $1) i
		WHERE NOT EXISTS (SELECT 1 FROM risk_downgrades r WHERE r.merchant_id = i.merchant_id AND r.reason = $2 AND r.cleared_at > $1::timestamptz - interval '37 days')
		GROUP BY 1, 2`, now, LowerTicketShift)
	if err != nil {
		return 0, err
	}
	var weekSales, weekMedian, monthSales, monthMedian int64
	if _, err := pgx.ForEachRow(rows, []any{&tenant, &merchant, &weekSales, &weekMedian, &monthSales, &monthMedian}, func() error {
		if risk.TicketShift(weekSales, weekMedian, monthSales, monthMedian) {
			found = append(found, finding{tenant, merchant, LowerTicketShift, map[string]any{"median_last_7_days": weekMedian, "median_30_days_before": monthMedian, "sales_last_7_days": weekSales}})
		}
		return nil
	}); err != nil {
		return 0, err
	}

	lowered := 0
	for _, f := range found {
		var opened bool
		if err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			var err error
			opened, err = s.lowerTier(ctx, tx, f.tenant, f.merchant, f.reason, f.detail)
			return err
		}); err != nil {
			return lowered, err
		}
		if opened {
			lowered++
		}
	}
	return lowered, nil
}

// ---------------------------------------------------------------- KYB changes

// RegistrationEvery is how often an active merchant's CNPJ registration is read again.
const RegistrationEvery = 30 * 24 * time.Hour

// RecheckRegistrations reads again the registrations of active merchants last read more than
// RegistrationEvery ago, a few at a time, and lowers the tier of a merchant whose company
// changed since onboarding: its situation, its name, its activity or its partners. A company
// that people approved before the registry had it is compared with what was declared once the
// registry has it. It reports how many it read.
func (s *Service) RecheckRegistrations(ctx context.Context, now time.Time) (int, error) {
	if s.kyb == nil {
		return 0, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT tenant_id::text, id, document, legal_name, kyb_result FROM merchants WHERE status IN ('active', 'restricted') AND kyb_result IS NOT NULL AND length(document) = 14
			AND COALESCE(registration_checked_at, kyb_checked_at) < $1 ORDER BY COALESCE(registration_checked_at, kyb_checked_at) LIMIT 5`, now.Add(-RegistrationEvery))
	if err != nil {
		return 0, err
	}
	type due struct {
		tenant, id, document, legalName string
		result                          []byte
	}
	ds, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (due, error) {
		var x due
		return x, r.Scan(&x.tenant, &x.id, &x.document, &x.legalName, &x.result)
	})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, d := range ds {
		var known kyb.Result
		if err := json.Unmarshal(d.result, &known); err != nil {
			return n, fmt.Errorf("merchant %s: unreadable KYB result: %w", d.id, err)
		}
		current, err := s.kyb.Company(ctx, d.document)
		var changes map[string]any
		switch {
		case errors.Is(err, kyb.ErrNotRegistered):
			if known.Company != nil {
				changes = map[string]any{"status": map[string]string{"from": known.Company.Status, "to": "not registered"}}
			}
		case err != nil:
			// The registry did not answer: ask again tomorrow.
			s.log.Warn("registration re-check failed", "merchant", d.id, "err", err)
			if _, err := s.pool.Exec(ctx, `UPDATE merchants SET registration_checked_at = $2 WHERE id = $1`, d.id, now.Add(24*time.Hour-RegistrationEvery)); err != nil {
				return n, err
			}
			continue
		case known.Company == nil:
			declared := *current
			declared.Status, declared.LegalName = "active", d.legalName
			changes = registrationChanges(&declared, current)
		default:
			changes = registrationChanges(known.Company, current)
		}
		err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			if current != nil {
				// The next re-check compares with what is registered now.
				c, _ := json.Marshal(current)
				if _, err := tx.Exec(ctx, `UPDATE merchants SET registration_checked_at = $2, kyb_result = jsonb_set(kyb_result, '{company}', $3::jsonb) WHERE id = $1`, d.id, now, c); err != nil {
					return err
				}
			} else if _, err := tx.Exec(ctx, `UPDATE merchants SET registration_checked_at = $2 WHERE id = $1`, d.id, now); err != nil {
				return err
			}
			if len(changes) == 0 {
				return nil
			}
			_, err := s.lowerTier(ctx, tx, d.tenant, d.id, LowerKYBChange, changes)
			return err
		})
		if err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// registrationChanges is what changed in a company's registration that matters to the risk of
// advancing it money.
func registrationChanges(from, to *kyb.Company) map[string]any {
	out := map[string]any{}
	add := func(field, a, b string) {
		if a != b {
			out[field] = map[string]string{"from": a, "to": b}
		}
	}
	add("status", from.Status, to.Status)
	if kyb.CompanyKey(from.LegalName) != kyb.CompanyKey(to.LegalName) {
		add("legal_name", from.LegalName, to.LegalName)
	}
	add("cnae", from.CNAE, to.CNAE)
	partners := func(c *kyb.Company) string {
		names := make([]string, len(c.Partners))
		for i, p := range c.Partners {
			names[i] = kyb.CompanyKey(p.Name)
		}
		sort.Strings(names)
		return strings.Join(names, "; ")
	}
	add("partners", partners(from), partners(to))
	return out
}
