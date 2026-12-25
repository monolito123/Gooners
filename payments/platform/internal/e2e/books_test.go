package e2e

import (
	"bytes"
	"context"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/db"
	"github.com/monolito123/Gooners/payments/platform/internal/metrics"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
)

// The platform checks its own ledger (docs/04 §3.3, runbook §4.25): what the balances show every
// minute, and once a night every posting, and that the ledger says the same as the approvals, the
// sales and the payment schedules. Every test here ends with the whole check (newStack).

func (st *stack) verifyLedger(step string) {
	st.t.Helper()
	if v, err := payments.VerifyBooks(context.Background(), st.pool, slog.New(slog.DiscardHandler)); err != nil || len(v) > 0 {
		st.t.Fatalf("%s: ledger invariants: %v %v", step, v, err)
	}
}

// madeUp checks the ledger now and not when the test ends: from here on the test writes sales into the
// database that nobody made, and the ledger knows nothing of them.
func (st *stack) madeUp() {
	st.t.Helper()
	st.verifyLedger("before the made-up sales")
	st.cooked = true
}

func TestLedgerChecks(t *testing.T) {
	// Three in the morning in Brasília, before the hour of the nightly check.
	ck := &clock{}
	ck.offset.Store(int64(time.Until(time.Now().UTC().Truncate(24 * time.Hour).Add(30 * time.Hour))))
	st := newStack(t, func(c *payments.Config) { c.Now = ck.now })
	ctx := t.Context()

	instant, _, terminal := st.tiered(cnpj("112223330001"), "A")
	later, _, laterTerminal := st.tiered(cnpj("112223330002"), "D") // is paid when the network pays
	quick := st.sale(instant, terminal, 12990)
	card := st.sale(later, laterTerminal, 5000)
	undone := st.sale(later, laterTerminal, 700)
	st.call("POST", "/v1/payment-intents/"+undone+"/cancel", map[string]any{}, 200)
	pix, _ := st.paidPix(map[string]any{"merchant_id": instant, "amount": 2500})
	unpaid, _ := st.pixCharge(instant, 900)
	_, waiting := st.call("POST", "/v1/payment-intents", map[string]any{"merchant_id": later, "amount": 800, "channel": "card_present"}, 201)
	st.madeUp()

	// Which invariants the checks since the last call found violated, and how often; and whether every
	// one of them was logged with where to look.
	violations := func() map[string]int {
		out := map[string]int{}
		var b bytes.Buffer
		metrics.Default.Write(ctx, &b)
		for _, line := range strings.Split(b.String(), "\n") {
			if rest, ok := strings.CutPrefix(line, `goonerspay_ledger_violations_total{invariant="`); ok {
				number, n, _ := strings.Cut(rest, `"} `)
				out[number], _ = strconv.Atoi(n)
			}
		}
		return out
	}
	was := violations()
	if len(was) != 9 {
		t.Fatalf("an alert waits for a rise, and not all counters are there to rise: %v", was)
	}
	watch := func(step string, want map[string]int, words ...string) {
		t.Helper()
		before := len(st.logs.String())
		st.svc.WatchBooks(ctx, "replica-1")
		log, now := st.logs.String()[before:], violations()
		got, lines := map[string]int{}, 0
		for k, n := range now {
			if n != was[k] {
				got[k] = n - was[k]
				lines += n - was[k]
			}
		}
		was = now
		if !maps.Equal(got, want) {
			t.Fatalf("%s: violations of %v were counted, want %v:\n%s", step, got, want, log)
		}
		if n := strings.Count(log, `msg="ledger invariant violated"`); n != lines {
			t.Fatalf("%s: %d violated invariants logged, want %d:\n%s", step, n, lines, log)
		}
		for _, w := range words {
			if !strings.Contains(log, w) {
				t.Fatalf("%s: the log does not say %q:\n%s", step, w, log)
			}
		}
	}
	nights := func(want int) {
		t.Helper()
		var n int
		if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM daily_jobs WHERE job = 'ledger'`).Scan(&n); err != nil || n != want {
			t.Fatalf("%d nightly checks on record, want %d: %v", n, want, err)
		}
	}
	quiet := map[string]int{}

	// During the day only the balances are looked at.
	watch("all is well", quiet)
	wallet := "liability.merchant_wallet." + instant
	st.exec(`UPDATE balances SET balance = balance + 1 WHERE account_id = $1`, wallet)
	watch("money from nowhere", map[string]int{"L4": 1, "L5": 1}, "L4 trial balance", tenant+" BRL = -1", "L5 safeguarding")
	watch("and it is still there", map[string]int{"L4": 1, "L5": 1})
	nights(0)
	st.exec(`ALTER TABLE balances RENAME TO balances_away`)
	watch("nobody can look", quiet, "check the ledger's balances", `relation \"balances\" does not exist`)
	st.exec(`ALTER TABLE balances_away RENAME TO balances`)

	// Another replica at work: this one leaves it alone.
	st.exec(`UPDATE job_leases SET holder = 'replica-2', expires_at = now() + interval '1 minute' WHERE name = 'ledger-checks'`)
	watch("another replica checks", quiet)
	st.exec(`UPDATE job_leases SET expires_at = now() - interval '1 second' WHERE name = 'ledger-checks'`)

	// At night all of it is, once.
	ck.advance(2*time.Hour + time.Minute)
	watch("the night's check", map[string]int{"L2": 1, "L4": 1, "L5": 1}, wallet+" shard 0")
	nights(1)
	st.exec(`UPDATE balances SET balance = balance - 1 WHERE account_id = $1`, wallet)
	watch("mended", quiet)

	// A night's check that could not be made is made as soon as it can.
	ck.advance(24 * time.Hour)
	back := st.interruptions("UPDATE", "job_leases", `WHEN (NEW.expires_at > now() + interval '30 minutes')`)
	watch("the lease was lost", quiet, `job=ledger`, "another replica has taken over")
	back()
	st.exec(`ALTER TABLE receivables RENAME TO receivables_away`)
	watch("it failed", quiet, `job=ledger`, "L9 what is owed is scheduled")
	st.exec(`ALTER TABLE receivables_away RENAME TO receivables`)
	nights(1)
	watch("it worked", quiet)
	nights(2)
	if line := st.metric(`goonerspay_daily_job_age_seconds{job="ledger"}`); line == "" {
		t.Fatal("nobody would notice that the nightly check has stopped")
	}

	// What the ledger alone cannot show.
	touched := `, updated_at = now() - interval '61 minutes'`
	for _, c := range []struct {
		step, do, undo string
		id             string
		want           map[string]int
		words          []string
	}{
		{"a sale booked with another amount", `UPDATE payment_intents SET amount_captured = amount_captured + 1 WHERE id = $1`, `UPDATE payment_intents SET amount_captured = amount_captured - 1 WHERE id = $1`, quick,
			map[string]int{"L7": 1}, []string{tenant + " " + quick + " sold 12991, booked 12990"}},
		{"a sale nobody booked", `UPDATE payment_intents SET captured_at = now(), amount_captured = amount WHERE id = $1`, `UPDATE payment_intents SET captured_at = NULL, amount_captured = 0 WHERE id = $1`, unpaid,
			map[string]int{"L7": 1}, []string{unpaid + " sold 900, booked nothing"}},
		{"a journal without its sale", `UPDATE payment_intents SET captured_at = NULL WHERE id = $1`, `UPDATE payment_intents SET captured_at = now() WHERE id = $1`, pix,
			map[string]int{"L7": 1}, []string{pix + " sold nothing, booked 2500"}},
		{"a customer charged for a sale that was undone", `WITH a AS (UPDATE authorizations SET status = 'approved'` + touched + ` WHERE payment_intent_id = $1) UPDATE payment_intents SET metadata = metadata` + touched + ` WHERE id = $1`,
			`UPDATE authorizations SET status = 'reversed' WHERE payment_intent_id = $1`, undone, map[string]int{"L8": 1}, []string{undone + " approved 700, sold nothing"}},
		{"which may still be on its way", `UPDATE authorizations SET status = 'approved', updated_at = now() - interval '59 minutes' WHERE payment_intent_id = $1`, `UPDATE authorizations SET status = 'reversed' WHERE payment_intent_id = $1`, undone, quiet, nil},
		{"a sale of this morning undone just now", `WITH a AS (UPDATE authorizations SET status = 'approved'` + touched + ` WHERE payment_intent_id = $1) UPDATE payment_intents SET updated_at = now() WHERE id = $1`,
			`UPDATE authorizations SET status = 'reversed' WHERE payment_intent_id = $1`, undone, quiet, nil},
		{"an approval no payment knows of", `WITH a AS (UPDATE authorizations SET status = 'approved'` + touched + ` WHERE payment_intent_id = $1) UPDATE payment_intents SET auth_id = NULL WHERE id = $1`,
			`WITH a AS (UPDATE authorizations SET status = 'reversed' WHERE payment_intent_id = $1 RETURNING auth_id) UPDATE payment_intents SET auth_id = a.auth_id FROM a WHERE id = $1`, undone,
			map[string]int{"L8": 1}, []string{" approved 700, sold nothing"}},
		{"a card nobody has tapped", `UPDATE payment_intents SET metadata = metadata` + touched + ` WHERE id = $1`, `UPDATE payment_intents SET updated_at = now() WHERE id = $1`, str(waiting["id"]), quiet, nil},
		{"a card sale without an approval", `UPDATE payment_intents SET auth_id = NULL` + touched + ` WHERE id = $1`, `UPDATE payment_intents p SET auth_id = a.auth_id FROM authorizations a WHERE a.payment_intent_id = p.id AND p.id = $1`, card,
			map[string]int{"L8": 1}, []string{card + " approved nothing, sold 5000"}},
		{"a sale the network was told to forget", `WITH a AS (UPDATE authorizations SET status = 'reversed'` + touched + ` WHERE payment_intent_id = $1) UPDATE payment_intents SET metadata = metadata` + touched + ` WHERE id = $1`,
			`UPDATE authorizations SET status = 'approved' WHERE payment_intent_id = $1`, card, map[string]int{"L8": 1}, []string{card + " approved nothing, sold 5000"}},
		{"another amount than the customer approved", `WITH a AS (UPDATE authorizations SET amount = amount - 1` + touched + ` WHERE payment_intent_id = $1) UPDATE payment_intents SET metadata = metadata` + touched + ` WHERE id = $1`,
			`UPDATE authorizations SET amount = amount + 1 WHERE payment_intent_id = $1`, card, map[string]int{"L8": 1}, []string{card + " approved 4999, sold 5000"}},
		{"a schedule that promises more than is owed", `UPDATE receivables SET amount = amount + 1 WHERE payment_intent_id = $1`, `UPDATE receivables SET amount = amount - 1 WHERE payment_intent_id = $1`, card,
			map[string]int{"L9": 1}, []string{tenant + " " + later + " owed 4840, scheduled 4841"}},
		{"a debt on no schedule", `UPDATE receivables SET status = 'released' WHERE payment_intent_id = $1`, `UPDATE receivables SET status = 'pending' WHERE payment_intent_id = $1`, card,
			map[string]int{"L9": 1}, []string{later + " owed 4840, scheduled 0"}},
		{"money that is moving", `UPDATE receivables SET amount = amount + 1, claim = 'scheduled', claimed_until = now() WHERE payment_intent_id = $1`,
			`UPDATE receivables SET amount = amount - 1, claim = NULL, claimed_until = NULL WHERE payment_intent_id = $1`, card, quiet, nil},
	} {
		st.exec(c.do, c.id)
		watch(c.step+", during the day", quiet)
		ck.advance(24 * time.Hour)
		watch(c.step, c.want, c.words...)
		st.exec(c.undo, c.id)
	}
	ck.advance(24 * time.Hour)
	watch("all is well again", quiet)

	// Whoever may not see every partner's rows is told so, and not that all is well.
	if v, err := payments.VerifyBooks(db.WithTenant(ctx, tenant), st.pool, slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), "row-level security") {
		t.Fatalf("a check of part of the ledger: %v %v", v, err)
	}
}
