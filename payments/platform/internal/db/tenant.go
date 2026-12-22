package db

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// PartnerRole is the database role a partner's requests run under. Row-level security shows it
// only the rows of the partner the connection was taken for, and it has no rights on the tables
// that are the platform's own (migration 0043). It is the second line of defence: every statement
// names its tenant too.
const PartnerRole = "goonerspay_partner"

type tenantKey struct{}

// WithTenant returns a context whose statements, on a pool made by Open, see and change only
// tenant's rows. A transaction keeps what its context said when it began.
func WithTenant(ctx context.Context, tenant string) context.Context {
	return context.WithValue(ctx, tenantKey{}, tenant)
}

// Everywhere returns a context whose statements see the rows of every partner again. It is for a
// question that is about all of them, asked for one: each use says which.
func Everywhere(ctx context.Context) context.Context { return WithTenant(ctx, "") }

// As runs fn in tx as the platform, which sees every partner's rows, whoever tx belongs to.
func As(ctx context.Context, tx pgx.Tx, fn func() error) error {
	var was, now string
	if err := tx.QueryRow(ctx, `SELECT current_setting('role'), set_config('role', 'none', true)`).Scan(&was, &now); err != nil {
		return err
	}
	err := fn()
	if _, back := tx.Exec(ctx, `SELECT set_config('role', $1, true)`, was); err == nil {
		err = back
	}
	return err
}

// forTenant prepares a connection for whoever takes it from the pool: the platform, or the
// partner its context names. A connection that cannot be prepared is thrown away.
func forTenant(ctx context.Context, c *pgx.Conn) (bool, error) {
	want, _ := ctx.Value(tenantKey{}).(string)
	state := c.PgConn().CustomData()
	if have, known := state["tenant"].(string); known && have == want || !known && want == "" {
		return true, nil
	}
	role := "none"
	if want != "" {
		role = PartnerRole
	}
	if _, err := c.Exec(ctx, `SELECT set_config('role', $1, false), set_config('app.tenant', $2, false)`, role, want); c.IsClosed() {
		return false, nil // it was dead already: the pool takes another
	} else if err != nil {
		return false, err
	}
	state["tenant"] = want
	return true, nil
}
