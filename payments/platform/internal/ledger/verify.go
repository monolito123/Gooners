package ledger

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Violation of a ledger invariant (docs/04-serverless-backend.md §3.3).
type Violation struct {
	Invariant string
	Detail    string
}

// VerifyOptions names the accounts used by the safeguarding invariant L5.
type VerifyOptions struct {
	SafeguardingReserve     string   // e.g. asset.safeguarding_reserve
	ClientLiabilityPrefixes []string // e.g. liability.merchant_wallet., liability.merchant_reserve.
	ClientLiabilityAccounts []string // e.g. liability.pix_in_transit
}

// DefaultVerifyOptions matches the chart of accounts in Chart.
var DefaultVerifyOptions = VerifyOptions{
	SafeguardingReserve:     AccSafeguardingReserve,
	ClientLiabilityPrefixes: []string{"liability.merchant_wallet.", "liability.merchant_reserve."},
	ClientLiabilityAccounts: []string{AccPixInTransit, AccOrdersInTransit},
}

// A Question selects one line of text for each violation of an invariant.
type Question struct {
	Invariant, SQL string
	Args           []any
}

// atMost is how many violations of one invariant are listed: a ledger that is wrong everywhere has
// one for each account.
const atMost = 100

// Violations asks each question and returns what it finds, the first hundred violations of each. It
// only reads, and it fails for a database user who may not see every partner's rows: a check of part
// of the ledger says that all is well.
func Violations(ctx context.Context, pool *pgxpool.Pool, ask ...Question) ([]Violation, error) {
	var out []Violation
	for _, q := range ask {
		var found []string
		err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
			// Row-level security then refuses the question instead of leaving rows out of the answer.
			if _, err := tx.Exec(ctx, `SET LOCAL row_security = off`); err != nil {
				return err
			}
			rows, err := tx.Query(ctx, q.SQL+fmt.Sprintf(` LIMIT %d`, atMost), q.Args...)
			if err != nil {
				return err
			}
			found, err = pgx.CollectRows(rows, pgx.RowTo[string])
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", q.Invariant, err)
		}
		for _, detail := range found {
			out = append(out, Violation{q.Invariant, detail})
		}
	}
	return out, nil
}

// Verify checks invariants L1–L6 for every tenant. It reads every posting there is.
func (l *Ledger) Verify(ctx context.Context, opt VerifyOptions) ([]Violation, error) {
	out, err := Violations(ctx, l.pool, Question{"L1 journal balances", `SELECT tenant_id::text || ' ' || journal_id FROM postings GROUP BY tenant_id, journal_id
			HAVING SUM(CASE direction WHEN 'debit' THEN amount ELSE -amount END) <> 0`, nil},
		Question{"L2 balances equal postings", `WITH p AS (
				SELECT p.tenant_id, p.account_id, p.shard, SUM(CASE WHEN p.direction = a.normal_side THEN p.amount ELSE -p.amount END) AS s
				FROM postings p JOIN ledger_accounts a USING (tenant_id, account_id) GROUP BY 1, 2, 3)
			SELECT tenant_id::text || ' ' || account_id || ' shard ' || shard::text || ' = ' || COALESCE(b.balance, 0)::text || ', its postings ' || COALESCE(p.s, 0)::text
			FROM p FULL JOIN balances b USING (tenant_id, account_id, shard) WHERE COALESCE(p.s, 0) <> COALESCE(b.balance, 0)`, nil})
	if err != nil {
		return nil, err
	}
	balances, err := l.VerifyBalances(ctx, opt)
	if err != nil {
		return nil, err
	}
	return append(out, balances...), nil
}

// VerifyBalances checks what the balances alone show, L3–L6. That is quick enough for every minute.
func (l *Ledger) VerifyBalances(ctx context.Context, opt VerifyOptions) ([]Violation, error) {
	ask := []Question{
		{"L3 no forbidden negative balance", `SELECT tenant_id::text || ' ' || account_id || ' = ' || SUM(balance)::text
			FROM balances JOIN ledger_accounts a USING (tenant_id, account_id) WHERE NOT a.allow_negative
			GROUP BY tenant_id, account_id HAVING SUM(balance) < 0`, nil},
		{"L4 trial balance", `SELECT tenant_id::text || ' ' || currency || ' = ' || SUM(CASE normal_side WHEN 'debit' THEN balance ELSE -balance END)::text
			FROM balances JOIN ledger_accounts USING (tenant_id, account_id)
			GROUP BY tenant_id, currency HAVING SUM(CASE normal_side WHEN 'debit' THEN balance ELSE -balance END) <> 0`, nil},
	}
	if opt.SafeguardingReserve != "" {
		likes := make([]string, len(opt.ClientLiabilityPrefixes))
		for i, p := range opt.ClientLiabilityPrefixes {
			likes[i] = strings.ReplaceAll(p, "_", `\_`) + "%"
		}
		ask = append(ask, Question{"L5 safeguarding", `SELECT tenant_id::text || ' liabilities ' || liab::text || ' > reserve ' || res::text FROM (
				SELECT tenant_id,
					SUM(CASE WHEN account_id LIKE ANY($1) OR account_id = ANY($2) THEN balance ELSE 0 END) AS liab,
					SUM(CASE WHEN account_id = $3 THEN balance ELSE 0 END) AS res
				FROM balances GROUP BY tenant_id) x WHERE liab > res`, []any{likes, opt.ClientLiabilityAccounts, opt.SafeguardingReserve}})
	}
	// In each asset other than the base currency, what the platform holds for others (merchants'
	// holdings, coins on their way to a sale, deposits compliance holds) never exceeds its custody.
	ask = append(ask, Question{"L6 custody covers holdings", `SELECT tenant_id::text || ' ' || currency || ' holdings ' || h.n::text || ' > custody ' || COALESCE(c.n, 0)::text
		FROM (SELECT tenant_id, currency, SUM(balance) AS n FROM balances JOIN ledger_accounts USING (tenant_id, account_id)
				WHERE account_id LIKE 'liability.merchant\_holding.%' OR account_id LIKE 'liability.asset\_clearing.%'
					OR account_id LIKE 'liability.compliance\_hold.%' GROUP BY 1, 2) h
		LEFT JOIN (SELECT tenant_id, currency, SUM(balance) AS n FROM balances JOIN ledger_accounts USING (tenant_id, account_id)
				WHERE account_id LIKE 'asset.custody.%' GROUP BY 1, 2) c USING (tenant_id, currency)
		WHERE h.n > COALESCE(c.n, 0)`, nil})
	return Violations(ctx, l.pool, ask...)
}
