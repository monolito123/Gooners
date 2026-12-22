package payments

import (
	"context"
	"encoding/json"
	"slices"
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
}

// OperatorQueue counts, in every tenant, the merchants waiting for a KYB decision, the open
// compliance cases, the open fraud shield reviews, the open reconciliation exceptions, the
// open reasons that lower merchants' risk tiers and the root keys being replaced.
// Every tenant with merchants or API keys is listed, and the platform tenant always.
func (s *Service) OperatorQueue(ctx context.Context) ([]TenantQueue, error) {
	rows, err := s.pool.Query(ctx, `SELECT tenant_id::text, sum(m)::bigint, sum(k)::bigint, sum(c)::bigint, sum(r)::bigint, sum(x)::bigint, sum(d)::bigint, sum(b)::bigint FROM (
		SELECT tenant_id, count(*) AS m, count(*) FILTER (WHERE status = 'kyb_in_review') AS k, 0 AS c, 0 AS r, 0 AS x, 0 AS d, 0 AS b FROM merchants GROUP BY tenant_id
		UNION ALL SELECT tenant_id, 0, 0, count(*), 0, 0, 0, 0 FROM compliance_cases WHERE status = 'open' GROUP BY tenant_id
		UNION ALL SELECT tenant_id, 0, 0, 0, count(*), 0, 0, 0 FROM risk_assessments WHERE review_status = 'open' GROUP BY tenant_id
		UNION ALL SELECT tenant_id, 0, 0, 0, 0, count(*), 0, 0 FROM recon_exceptions WHERE resolved_at IS NULL GROUP BY tenant_id
		UNION ALL SELECT tenant_id, 0, 0, 0, 0, 0, count(*), 0 FROM risk_downgrades WHERE cleared_at IS NULL GROUP BY tenant_id
		UNION ALL SELECT tenant_id, 0, 0, 0, 0, 0, 0, count(*) FROM root_rebinds WHERE status IN ('requested', 'approved') GROUP BY tenant_id
		UNION ALL SELECT tenant_id, 0, 0, 0, 0, 0, 0, 0 FROM api_clients GROUP BY tenant_id
		UNION ALL SELECT $1::uuid, 0, 0, 0, 0, 0, 0, 0
	) q GROUP BY tenant_id ORDER BY tenant_id`, PlatformTenant)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (TenantQueue, error) {
		var q TenantQueue
		return q, r.Scan(&q.TenantID, &q.Merchants, &q.KYB, &q.Cases, &q.Reviews, &q.Exceptions, &q.Downgrades, &q.Rebinds)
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
