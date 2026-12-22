package db_test

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/monolito123/Gooners/payments/platform/internal/db"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/testpg"
)

func TestMain(m *testing.M) { testpg.Main(m) }

const (
	alfa  = "00000000-0000-4000-8000-0000000000aa"
	bravo = "00000000-0000-4000-8000-0000000000bb"
)

// shared are the tables without a partner's rows that a partner's request may read.
var shared = map[string]string{
	"transparency_roots": "the public log's daily roots",
	"version_blocks":     "app versions the platform stopped, for everybody",
}

// children are the tables whose rows belong to a row of another table.
var children = map[string]string{"webhook_deliveries": "webhook_endpoints", "dispute_events": "disputes", "journal_forks": "devices", "reversal_queue": "authorizations"}

// Every table keeps partners apart, or a partner's request has no rights on it. A new table with
// a tenant_id needs its policy, and one without needs a decision.
func TestEveryTableKeepsPartnersApart(t *testing.T) {
	pool := testpg.Pool(t)
	rows, err := pool.Query(context.Background(), `SELECT c.relname, c.relrowsecurity,
			EXISTS (SELECT 1 FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attname = 'tenant_id' AND NOT a.attisdropped),
			COALESCE((SELECT string_agg(p.polname || ' ' || p.polcmd::text || ' ' || p.polroles::regrole[]::text || ' ' || pg_get_expr(p.polqual, p.polrelid)
				|| COALESCE(' CHECK ' || pg_get_expr(p.polwithcheck, p.polrelid), ''), '; ') FROM pg_policy p WHERE p.polrelid = c.oid), ''),
			ARRAY(SELECT v FROM unnest(ARRAY['SELECT', 'INSERT', 'UPDATE', 'DELETE', 'TRUNCATE', 'REFERENCES', 'TRIGGER']) v WHERE has_table_privilege('goonerspay_partner', c.oid, v))
		FROM pg_class c WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v', 'm') ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	var name, policy string
	var secured, own bool
	var may []string
	n := 0
	_, err = pgx.ForEachRow(rows, []any{&name, &secured, &own, &policy, &may}, func() error {
		n++
		rights := strings.Join(may, " ")
		switch {
		case own:
			if want := "partner * {goonerspay_partner} (tenant_id = (current_setting('app.tenant'::text))::uuid)"; !secured || policy != want {
				t.Errorf("%s has a tenant_id: ENABLE ROW LEVEL SECURITY and CREATE POLICY as migration 0043 does (row security %v, policy %q)", name, secured, policy)
			}
		case children[name] != "":
			if !secured || !strings.HasPrefix(policy, "partner * {goonerspay_partner} (EXISTS ") || !strings.Contains(policy, "FROM "+children[name]+" ") {
				t.Errorf("%s follows %s: row security %v, policy %q", name, children[name], secured, policy)
			}
		case shared[name] != "":
			if rights != "SELECT" {
				t.Errorf("a partner's request may %q on %s, which is the same for everybody", rights, name)
			}
		case rights != "":
			t.Errorf("a partner's request may %q on %s, and nothing keeps the partners' rows in it apart", rights, name)
		}
		if strings.Contains(rights, "TRUNCATE") || strings.Contains(rights, "DELETE") && name != "dispute_files" && name != "idempotency_keys" {
			t.Errorf("a partner's request may %s on %s", rights, name)
		}
		return nil
	})
	if err != nil || n < 70 {
		t.Fatalf("%d tables: %v", n, err)
	}
	for _, books := range []string{"journals", "postings", "outbox", "adjustments", "nostr_events", "ops_audit"} {
		var change bool
		if err := pool.QueryRow(context.Background(), `SELECT has_any_column_privilege('goonerspay_partner', $1, 'UPDATE')`, books).Scan(&change); err != nil || change {
			t.Errorf("a partner's request may change %s (%v)", books, err)
		}
	}
}

func refused(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "42501"
}

// owned is a new database of an ordinary user, as managed servers give one: no superuser, for whom
// row-level security would not count.
func owned(t *testing.T) *pgxpool.Pool {
	t.Helper()
	admin, ctx := testpg.Pool(t), context.Background()
	u, err := url.Parse(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	name := "t_owner_" + strings.ToLower(ids.ULID())
	for _, sql := range []string{"CREATE ROLE " + name + " LOGIN PASSWORD 'secret' CREATEROLE", "CREATE DATABASE " + name + " OWNER " + name} {
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	u.User, u.Path = url.UserPassword(name, "secret"), "/"+name
	pool, err := db.Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		for _, sql := range []string{"DROP DATABASE IF EXISTS " + name + " WITH (FORCE)", "DROP ROLE IF EXISTS " + name} {
			if _, err := admin.Exec(ctx, sql); err != nil {
				t.Error(err)
			}
		}
	})
	// Another database of this server has the role already: only an administrator may hand it out.
	if err := db.Migrate(ctx, pool); err == nil || !strings.Contains(err.Error(), "as an administrator, run GRANT goonerspay_partner TO "+name) {
		t.Fatalf("migrating without the right to act for partners: %v", err)
	}
	if _, err := admin.Exec(ctx, "GRANT goonerspay_partner TO "+name); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool
}

// A statement that forgets whose rows it is about reaches only the caller's.
func TestTenantContext(t *testing.T) {
	pool, ctx := owned(t), context.Background()
	exec := func(ctx context.Context, sql string, args ...any) int64 {
		t.Helper()
		tag, err := pool.Exec(ctx, sql, args...)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return tag.RowsAffected()
	}
	count := func(ctx context.Context, sql string) (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, sql).Scan(&n); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return n
	}
	a, b := db.WithTenant(ctx, alfa), db.WithTenant(ctx, bravo)
	const endpoint = `INSERT INTO webhook_endpoints (id, tenant_id, url, secret, events) VALUES ($1, $2, 'https://x.example', '', '{}')`
	const delivery = `INSERT INTO webhook_deliveries (endpoint_id, message_id, type, body) VALUES ($1, $2, 'x', '{}')`
	exec(a, endpoint, "we_a", alfa)
	exec(b, endpoint, "we_b", bravo)
	exec(ctx, endpoint, "we_b2", bravo) // the platform writes for whom it says
	exec(a, delivery, "we_a", "m1")
	exec(b, delivery, "we_b", "m1")

	// What each sees and changes without naming a tenant.
	for _, c := range []struct {
		ctx       context.Context
		endpoints int
		messages  int
	}{{a, 1, 1}, {b, 2, 1}, {ctx, 3, 2}, {db.Everywhere(a), 3, 2}} {
		if e, m := count(c.ctx, `SELECT count(*) FROM webhook_endpoints`), count(c.ctx, `SELECT count(*) FROM webhook_deliveries`); e != c.endpoints || m != c.messages {
			t.Errorf("%d endpoints and %d messages, not %d and %d", e, m, c.endpoints, c.messages)
		}
	}
	if n := exec(a, `UPDATE webhook_endpoints SET url = 'https://y.example'`); n != 1 {
		t.Errorf("a change without a condition reached %d rows", n)
	}
	if n := exec(a, `UPDATE webhook_deliveries SET attempts = 9 WHERE endpoint_id = 'we_b'`); n != 0 {
		t.Errorf("a partner changed %d of another's messages", n)
	}
	for sql, args := range map[string][]any{
		endpoint: {"we_x", bravo}, delivery: {"we_b", "m9"},
		`UPDATE webhook_endpoints SET tenant_id = $1`:  {bravo},
		`SELECT count(*) FROM api_clients`:             nil,
		`SELECT count(*) FROM ops_audit`:               nil,
		`DELETE FROM payment_intents`:                  nil,
		`UPDATE journals SET type = 'x'`:               nil,
		`UPDATE nostr_events SET event = '{}'`:         nil,
		`ALTER TABLE webhook_endpoints RENAME TO gone`: nil,
	} {
		if _, err := pool.Exec(a, sql, args...); !refused(err) {
			t.Errorf("%s as a partner: %v", sql, err)
		}
	}

	// The audit trail is one chain, whoever adds to it.
	for _, c := range []struct {
		ctx context.Context
		who string
	}{{a, alfa}, {b, bravo}, {ctx, bravo}, {a, alfa}} {
		exec(c.ctx, `INSERT INTO ops_audit (tenant_id, actor, action, target) VALUES ($1, 'x', 'y', 'z')`, c.who)
	}
	if n := count(ctx, `SELECT count(*) FROM ops_audit x JOIN ops_audit y ON y.seq = x.seq + 1 AND y.prev_hash = x.hash`); n != 3 {
		t.Errorf("%d of 3 links in the audit trail", n)
	}

	// A transaction is its context's; As opens it to everybody for a moment.
	err := pgx.BeginFunc(a, pool, func(tx pgx.Tx) error {
		see := func(tx pgx.Tx, want int) {
			t.Helper()
			var n int
			if err := tx.QueryRow(a, `SELECT count(*) FROM webhook_endpoints`).Scan(&n); err != nil || n != want {
				t.Errorf("%d endpoints, not %d: %v", n, want, err)
			}
		}
		see(tx, 1)
		stop := errors.New("stop")
		if err := db.As(a, tx, func() error { see(tx, 3); return stop }); !errors.Is(err, stop) {
			t.Errorf("As returned %v", err)
		}
		see(tx, 1)
		// It also ends when a statement in it failed and the caller goes on from a savepoint.
		if err := pgx.BeginFunc(a, tx, func(sp pgx.Tx) error {
			return db.As(a, sp, func() error { _, err := sp.Exec(a, `SELECT 1/0`); return err })
		}); err == nil {
			t.Error("a division by zero went through")
		}
		see(tx, 1)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return db.As(ctx, tx, func() error { return nil }) }); err != nil {
		t.Errorf("As for the platform itself: %v", err)
	}

	// Connections change hands all the time.
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Go(func() {
			for range 50 {
				who, want := []context.Context{a, b, ctx}[i%3], []int{1, 2, 3}[i%3]
				var n int
				if err := pool.QueryRow(who, `SELECT count(*) FROM webhook_endpoints`).Scan(&n); err != nil || n != want {
					t.Errorf("%d endpoints, not %d: %v", n, want, err)
					return
				}
			}
		})
	}
	wg.Wait()
}
