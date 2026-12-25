package db

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/monolito123/Gooners/payments/platform/internal/trace"
)

// statements adds the time a request spends in the database, and waiting for a connection, to its
// trace.
type statements struct{}

var (
	_ pgx.QueryTracer       = statements{}
	_ pgxpool.AcquireTracer = statements{}
)

type (
	statementKey struct{}
	statement    struct {
		sql   string
		start time.Time
	}
	acquireKey struct{}
)

func (statements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if trace.From(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, statementKey{}, statement{q.SQL, time.Now()})
}

func (statements) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if q, ok := ctx.Value(statementKey{}).(statement); ok {
		trace.From(ctx).Statement(q.sql, q.start)
	}
}

func (statements) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	if trace.From(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, acquireKey{}, time.Now())
}

func (statements) TraceAcquireEnd(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireEndData) {
	if start, ok := ctx.Value(acquireKey{}).(time.Time); ok {
		trace.From(ctx).Waited(time.Since(start))
	}
}
