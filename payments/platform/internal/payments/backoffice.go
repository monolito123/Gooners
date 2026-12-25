package payments

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// What the back-office (internal/backoffice) reads besides the operator commands' own
// methods: the work waiting in each tenant, the audit trail, and its sign-ins.

// TenantQueue is what waits for operators in one tenant.
type TenantQueue struct {
	TenantID   string `json:"tenant_id"`
	Merchants  int64  `json:"merchants"`
	KYB        int64  `json:"kyb_in_review"`
	Cases      int64  `json:"open_cases"`
	Reviews    int64  `json:"open_risk_reviews"`
	Exceptions int64  `json:"open_recon_exceptions"`
	Downgrades int64  `json:"open_downgrades"` // reasons lowering a merchant's risk tier
	Rebinds    int64  `json:"open_root_rebinds"`
	ToFile     int64  `json:"disputes_to_file"`    // answers to send to the sponsor
	Unanswered int64  `json:"disputes_unanswered"` // the merchant had its last reminder
}

// OperatorQueue counts, in every tenant, the merchants waiting for a KYB decision, the open
// compliance cases, the open fraud shield reviews, the open reconciliation exceptions, the
// open reasons that lower merchants' risk tiers, the root keys being replaced and the disputes to
// file or without an answer.
// Every tenant with merchants or API keys is listed, and the platform tenant always.
func (s *Service) OperatorQueue(ctx context.Context) ([]TenantQueue, error) {
	rows, err := s.pool.Query(ctx, `SELECT tenant_id::text, sum(m)::bigint, sum(k)::bigint, sum(c)::bigint, sum(r)::bigint, sum(x)::bigint, sum(d)::bigint, sum(b)::bigint, sum(f)::bigint, sum(u)::bigint FROM (
		SELECT tenant_id, count(*) AS m, count(*) FILTER (WHERE status = 'kyb_in_review') AS k, 0 AS c, 0 AS r, 0 AS x, 0 AS d, 0 AS b, 0 AS f, 0 AS u FROM merchants GROUP BY tenant_id
		UNION ALL SELECT tenant_id, 0, 0, count(*), 0, 0, 0, 0, 0, 0 FROM compliance_cases WHERE status = 'open' GROUP BY tenant_id
		UNION ALL SELECT tenant_id, 0, 0, 0, count(*), 0, 0, 0, 0, 0 FROM risk_assessments WHERE review_status = 'open' GROUP BY tenant_id
		UNION ALL SELECT tenant_id, 0, 0, 0, 0, count(*), 0, 0, 0, 0 FROM recon_exceptions WHERE resolved_at IS NULL GROUP BY tenant_id
		UNION ALL SELECT tenant_id, 0, 0, 0, 0, 0, count(*), 0, 0, 0 FROM risk_downgrades WHERE cleared_at IS NULL GROUP BY tenant_id
		UNION ALL SELECT tenant_id, 0, 0, 0, 0, 0, 0, count(*), 0, 0 FROM root_rebinds WHERE status IN ('requested', 'approved') GROUP BY tenant_id
		UNION ALL SELECT tenant_id, 0, 0, 0, 0, 0, 0, 0, count(*), 0 FROM disputes WHERE status = 'represented' AND filed_at IS NULL GROUP BY tenant_id
		UNION ALL SELECT tenant_id, 0, 0, 0, 0, 0, 0, 0, 0, count(*) FROM disputes WHERE `+unansweredDisputes+` GROUP BY tenant_id
		UNION ALL SELECT tenant_id, 0, 0, 0, 0, 0, 0, 0, 0, 0 FROM api_clients GROUP BY tenant_id
		UNION ALL SELECT $1::uuid, 0, 0, 0, 0, 0, 0, 0, 0, 0
	) q GROUP BY tenant_id ORDER BY tenant_id`, PlatformTenant)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (TenantQueue, error) {
		var q TenantQueue
		return q, r.Scan(&q.TenantID, &q.Merchants, &q.KYB, &q.Cases, &q.Reviews, &q.Exceptions, &q.Downgrades, &q.Rebinds, &q.ToFile, &q.Unanswered)
	})
}

// NextMerchantStatuses are the statuses a merchant in status may be moved to
// (SetMerchantStatus).
func NextMerchantStatuses(status string) []string {
	return append([]string{}, merchantTransitions[status]...)
}

// AuditRow is one row of the operations audit trail (runbook §6).
type AuditRow struct {
	Seq      int64           `json:"seq"`
	TenantID *string         `json:"tenant_id"`
	Actor    string          `json:"actor"`
	Action   string          `json:"action"`
	Target   string          `json:"target"`
	Detail   json.RawMessage `json:"detail"`
	At       time.Time       `json:"at"`
	Hash     string          `json:"hash"`
}

// ListAudit reads the audit trail newest first, from before seq (0: the newest), optionally
// only one tenant's rows, one target's or one actor's.
func (s *Service) ListAudit(ctx context.Context, tenantID, target, actor string, before int64, limit int) ([]AuditRow, bool, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if tenantID != "" && !ValidUUID(tenantID) {
		return nil, false, invalid("tenant must be a UUID")
	}
	var tenant any // NULL: every tenant (a typed parameter, so '' is never cast to a UUID)
	if tenantID != "" {
		tenant = tenantID
	}
	rows, err := s.pool.Query(ctx, `SELECT seq, tenant_id::text, actor, action, target, COALESCE(detail, 'null'::jsonb), at, hash FROM ops_audit
		WHERE ($1::uuid IS NULL OR tenant_id = $1::uuid) AND ($2 = '' OR target = $2) AND ($3 = '' OR actor = $3) AND ($4 = 0 OR seq < $4)
		ORDER BY seq DESC LIMIT $5`, tenant, target, actor, before, limit+1)
	if err != nil {
		return nil, false, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (AuditRow, error) {
		var a AuditRow
		var detail []byte
		err := r.Scan(&a.Seq, &a.TenantID, &a.Actor, &a.Action, &a.Target, &detail, &a.At, &a.Hash)
		a.Detail = detail
		return a, err
	})
	if err != nil {
		return nil, false, err
	}
	if out == nil {
		out = []AuditRow{}
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// AuditOperator records something an operator did outside any tenant (signing in to the
// back-office) in the audit trail.
func (s *Service) AuditOperator(ctx context.Context, actor, action, target string, detail any) error {
	if actor == "" {
		return invalid("an actor is required for %s", action)
	}
	d, _ := json.Marshal(detail)
	_, err := s.pool.Exec(ctx, `INSERT INTO ops_audit (tenant_id, actor, action, target, detail) VALUES (NULL, $1, $2, $3, $4)`, actor, action, target, d)
	return err
}

// ValidUUID reports whether s is a UUID in its canonical text form.
func ValidUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch {
		case slices.Contains([]int{8, 13, 18, 23}, i):
			if c != '-' {
				return false
			}
		case !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'):
			return false
		}
	}
	return true
}

// DisputeViews are the lists operators work through: answers to file with the sponsor, disputes the
// merchant can still answer, answers that were filed, and what has ended.
var DisputeViews = []string{"to_file", "unanswered", "filed", "closed"}

// DisputeRow is a dispute in a list.
type DisputeRow struct {
	ID            string     `json:"id"`
	MerchantID    string     `json:"merchant_id"`
	Merchant      string     `json:"merchant"`
	Scheme        string     `json:"scheme"`
	NetworkCaseID string     `json:"network_case_id"`
	Category      string     `json:"category"`
	ReasonCode    string     `json:"reason_code"`
	Amount        int64      `json:"amount"`
	Represented   *int64     `json:"represented_amount"`
	Recovered     int64      `json:"recovered_amount"`
	Status        string     `json:"status"`
	EvidenceDueAt time.Time  `json:"evidence_due_at"`
	SubmittedAt   *time.Time `json:"submitted_at"`
	FiledAt       *time.Time `json:"filed_at"`
}

// DisputeQueue lists a tenant's disputes in a view, the nearest deadline first (the last one first
// in what has ended), 50 at a time after the dispute after.
func (s *Service) DisputeQueue(ctx context.Context, tenantID, view, after string) ([]DisputeRow, bool, error) {
	if !slices.Contains(DisputeViews, view) {
		return nil, false, invalid("view is one of %s", strings.Join(DisputeViews, ", "))
	}
	const page = 50
	rows, err := s.pool.Query(ctx, `WITH q AS (SELECT d.id, d.merchant_id, m.trade_name, d.scheme, d.network_case_id, d.category, d.reason_code, d.amount, d.represented, d.recovered,
				d.status, d.evidence_due_at, d.submitted_at, d.filed_at, extract(epoch FROM d.evidence_due_at) * CASE $2 WHEN 'closed' THEN -1 ELSE 1 END AS n
			FROM disputes d JOIN merchants m ON m.id = d.merchant_id
			WHERE d.tenant_id = $1 AND CASE $2 WHEN 'to_file' THEN d.status = 'represented' AND d.filed_at IS NULL
				WHEN 'unanswered' THEN d.status = 'evidence_required'
				WHEN 'filed' THEN d.status = 'pre_arbitration' OR d.status = 'represented' AND d.filed_at IS NOT NULL
				ELSE d.status IN ('accepted', 'won', 'lost') END)
		SELECT id, merchant_id, trade_name, scheme, network_case_id, category, reason_code, amount, represented, recovered, status, evidence_due_at, submitted_at, filed_at
		FROM q WHERE $3 = '' OR (n, id) > (SELECT extract(epoch FROM evidence_due_at) * CASE $2 WHEN 'closed' THEN -1 ELSE 1 END, id FROM disputes WHERE tenant_id = $1 AND id = $3)
		ORDER BY n, id LIMIT $4`, tenantID, view, after, page+1)
	if err != nil {
		return nil, false, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[DisputeRow])
	if err != nil {
		return nil, false, err
	}
	if len(out) > page {
		return out[:page], true, nil
	}
	return out, false, nil
}

// DisputeCase is a dispute as operations file it: with who sold, and what happened when.
type DisputeCase struct {
	*Dispute
	Merchant       CaseMerchant   `json:"merchant"`
	Sale           CaseSale       `json:"sale"`
	FiledBy        string         `json:"filed_by,omitempty"`
	FiledReference string         `json:"filed_reference,omitempty"`
	History        []DisputeEvent `json:"history"`
}

// CaseMerchant is who sold.
type CaseMerchant struct {
	LegalName string `json:"legal_name"`
	TradeName string `json:"trade_name"`
	CNPJ      string `json:"cnpj"`
	City      string `json:"city"`
	MCC       string `json:"mcc"`
	SchemeMID string `json:"scheme_mid"`
}

// CaseSale is what was sold, and on which card.
type CaseSale struct {
	Amount       int64     `json:"amount"`
	Installments int       `json:"installments"`
	Brand        string    `json:"brand"`
	Last4        string    `json:"last4"`
	Funding      string    `json:"funding"`
	CapturedAt   time.Time `json:"captured_at"`
}

// DisputeEvent is one step of a case, and where it came from.
type DisputeEvent struct {
	Event  string    `json:"event"`
	Source string    `json:"source"`
	At     time.Time `json:"at"`
}

// GetDisputeCase loads one dispute for operators.
func (s *Service) GetDisputeCase(ctx context.Context, tenantID, id string) (*DisputeCase, error) {
	d, err := s.GetDispute(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	c := &DisputeCase{Dispute: d}
	if err := s.pool.QueryRow(ctx, `SELECT m.legal_name, m.trade_name, m.document, COALESCE(m.city, ''), m.mcc, m.scheme_mid,
			p.amount_captured, COALESCE(p.installments, 1), COALESCE(p.card_brand, ''), COALESCE(p.card_last4, ''), COALESCE(p.card_funding, ''), COALESCE(p.captured_at, p.created_at),
			COALESCE(d.filed_by, ''), COALESCE(d.filed_reference, '')
		FROM disputes d JOIN merchants m ON m.id = d.merchant_id JOIN payment_intents p ON p.id = d.payment_intent_id WHERE d.id = $1`, id).
		Scan(&c.Merchant.LegalName, &c.Merchant.TradeName, &c.Merchant.CNPJ, &c.Merchant.City, &c.Merchant.MCC, &c.Merchant.SchemeMID,
			&c.Sale.Amount, &c.Sale.Installments, &c.Sale.Brand, &c.Sale.Last4, &c.Sale.Funding, &c.Sale.CapturedAt, &c.FiledBy, &c.FiledReference); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT event, source, at FROM dispute_events WHERE dispute_id = $1 ORDER BY at, event`, id)
	if err != nil {
		return nil, err
	}
	c.History, err = pgx.CollectRows(rows, pgx.RowToStructByPos[DisputeEvent])
	return c, err
}
