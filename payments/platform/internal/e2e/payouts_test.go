package e2e

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/internal/pixout"
)

// bank is the partner bank, which can be out of reach or stop answering.
type bank struct {
	pixout.Sender
	down bool           // nothing reaches it
	mute bool           // it does what it is asked, and no answer arrives
	sent map[string]int // how often each payout reached it
}

func (b *bank) Send(ctx context.Context, t pixout.Transfer) (pixout.Result, error) {
	if b.down {
		return pixout.Result{}, errors.New("no route to the bank")
	}
	b.sent[t.IdempotencyKey]++
	res, err := b.Sender.Send(ctx, t)
	if b.mute {
		return pixout.Result{}, context.DeadlineExceeded
	}
	return res, err
}

func (b *bank) Get(ctx context.Context, id string) (pixout.Result, error) {
	if b.down || b.mute {
		return pixout.Result{}, context.DeadlineExceeded
	}
	return b.Sender.Get(ctx, id)
}

// A payout without an answer is neither lost nor paid twice. The platform finds out what became of
// it, sends it again when the bank never had it, and gives the money back when that is too late.
func TestPayoutWithoutAnAnswer(t *testing.T) {
	ctx := context.Background()
	b := &bank{sent: map[string]int{}}
	st := newStack(t, func(d *payments.Deps) { b.Sender, d.Payout = d.Payout, b })
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "A")
	st.settled(merchant, terminal, 90_000)
	st.delivered()
	left := st.wallet(account)

	pay := func(amount int64) map[string]any {
		t.Helper()
		_, p := st.call("POST", "/v1/payouts", map[string]any{"quote_id": st.quote(account, amount, 201)["id"]}, 201)
		return p
	}
	// later makes a payout older, and its last question to the bank long past.
	later := func(p map[string]any, age string) {
		t.Helper()
		st.exec(`UPDATE payouts SET updated_at = now() - interval '1 minute', created_at = created_at - $2::text::interval WHERE id = $1`, p["id"], age)
	}
	finish := func(want int) {
		t.Helper()
		if n, err := st.svc.FinishPayouts(ctx); err != nil || n != want {
			t.Fatalf("finished %d payouts, want %d: %v", n, want, err)
		}
	}
	// is checks a payout, the wallet and the one webhook that tells how the payout ended.
	is := func(p map[string]any, status, reason string, asked int) {
		t.Helper()
		_, x := st.call("GET", "/v1/payouts/"+str(p["id"]), nil, 200)
		if x["status"] != status || str(x["failure_reason"]) != reason || x["merchant_id"] != merchant || num(x["amount"]) != num(p["amount"]) ||
			status == "paid" && len(str(x["end_to_end_id"])) != 32 || (x["paid_at"] != nil) != (status == "paid") {
			t.Fatalf("want %s %s, got %v", status, reason, x)
		}
		if status != "failed" {
			left -= num(p["amount"])
		}
		if got := st.wallet(account); got != left {
			t.Fatalf("the wallet of a payout that is %s: %d, want %d", status, got, left)
		}
		if n := b.sent[str(p["id"])]; n != asked {
			t.Fatalf("the bank received it %d times, want %d", n, asked)
		}
		ev := st.delivered()
		told := slices.Concat(ev["payout.paid"], ev["payout.failed"])
		if status == "processing" {
			left += num(p["amount"]) // looked at again when it has ended
			if len(told) != 0 {
				t.Fatalf("told about a payout without an outcome: %v", told)
			}
			return
		}
		if len(told) != 1 || len(ev["payout."+status]) != 1 || told[0]["id"] != p["id"] || num(told[0]["amount"]) != num(p["amount"]) || str(told[0]["reason"]) != reason || str(told[0]["end_to_end_id"]) != str(x["end_to_end_id"]) {
			t.Fatalf("webhooks of a payout that is %s: %v", status, ev)
		}
	}

	// The bank paid it, and its answer got lost.
	b.mute = true
	p := pay(10_000)
	finish(0) // the request's own question may still be under way
	is(p, "processing", "", 1)
	b.mute = false
	later(p, "1 minute")
	finish(1)
	is(p, "paid", "", 1)
	finish(0)

	// It never reached the bank: sent again, within the same half hour.
	b.down = true
	p = pay(5_000)
	later(p, "1 minute")
	finish(0)
	is(p, "processing", "", 0)
	b.down = false
	later(p, "1 minute")
	finish(1)
	is(p, "paid", "", 1)

	// Out of reach for too long: not sent any more, and the money comes back.
	b.down = true
	p = pay(5_000)
	b.down = false
	later(p, "26 minutes")
	finish(1)
	is(p, "failed", "not_received", 0)

	// Not received, and the merchant may no longer move money out.
	b.down = true
	p = pay(5_000)
	b.down = false
	st.exec(`UPDATE merchants SET status = 'restricted' WHERE id = $1`, merchant)
	later(p, "1 minute")
	finish(1)
	st.exec(`UPDATE merchants SET status = 'active' WHERE id = $1`, merchant)
	is(p, "failed", "canceled", 0)

	// Refused by the bank: said at once, in its words.
	_, q := st.call("POST", "/v1/payouts/quotes", map[string]any{"account_id": account, "amount": 700, "destination": map[string]any{"type": "pix", "key_type": "email", "key": "fail@example.com"}}, 201)
	_, p = st.call("POST", "/v1/payouts", map[string]any{"quote_id": q["id"]}, 201)
	if p["status"] != "failed" || p["failure_detail"] != "Conta de destino encerrada" {
		t.Fatalf("a refused payout: %v", p)
	}
	is(p, "failed", "refused", 1)

	// Stopped before the payout was written down: nothing left the wallet either.
	end := st.interruptions("INSERT", "payouts", "")
	if code, _ := st.call("POST", "/v1/payouts", map[string]any{"quote_id": st.quote(account, 700, 201)["id"]}, 0); code != 500 {
		t.Fatalf("an interrupted payout answered %d", code)
	}
	end()
	if got := st.wallet(account); got != left {
		t.Fatalf("the wallet after an interrupted payout: %d, want %d", got, left)
	}
	// Stopped after the bank paid, before that was written down.
	end = st.interruptions("UPDATE", "payouts", "")
	p = pay(700)
	end()
	is(p, "processing", "", 1)
	later(p, "1 minute")
	finish(1)
	is(p, "paid", "", 1)

	// The bank's API tells nothing: an operator asks the bank, and says what became of it.
	actor := payments.Verdict{Note: "in the bank's statement, ticket 4471", Actor: "ops:ana@goonerspay.example"}
	decide := func(id string, done bool, ref string) (string, error) {
		v := actor
		v.ID, v.Done, v.Ref = id, done, ref
		return st.svc.SettleOutcome(ctx, v)
	}
	b.mute = true
	p = pay(1_000)
	id, e2e := str(p["id"]), "E9999999920261222120012345678901"
	later(p, "10 minutes")
	if _, err := decide(id, false, ""); !errors.Is(err, payments.ErrConflict) {
		t.Fatalf("decided while the platform still sends it: %v", err)
	}
	later(p, "20 minutes")
	finish(0)
	open, err := st.svc.OpenOutcomes(ctx)
	if err != nil || len(open) != 1 || open[0].Kind != "payout" || open[0].ID != id || open[0].Merchant != merchant || open[0].What != "10.00 BRL" || !slices.Equal(open[0].LookFor, []string{id}) {
		t.Fatalf("payouts for an operator: %+v %v", open, err)
	}
	if m := st.metric(`goonerspay_outcomes_unknown{kind="payout"}`); !strings.HasSuffix(m, " 1") {
		t.Fatalf("the metric: %q", m)
	}
	if _, err := decide(id, true, "881276"); err == nil || errors.Is(err, payments.ErrConflict) {
		t.Fatalf("paid without the Pix's end-to-end ID: %v", err)
	}
	is(p, "processing", "", 1)
	if status, err := decide(id, true, e2e[:32]); err != nil || status != "paid" {
		t.Fatalf("paid, an operator says: %s %v", status, err)
	}
	is(p, "paid", "", 1)
	if _, err := decide(id, false, ""); !errors.Is(err, payments.ErrConflict) {
		t.Fatalf("decided twice: %v", err)
	}
	b.down = true
	p = pay(1_000)
	later(p, "31 minutes")
	if status, err := decide(str(p["id"]), false, ""); err != nil || status != "failed" {
		t.Fatalf("not paid, an operator says: %s %v", status, err)
	}
	is(p, "failed", "canceled", 0)
	b.down, b.mute = false, false
	finish(0)

	// Another merchant's phone does not see it.
	ph, _ := enrolledPhone(t, st)
	if code, _ := ph.do("GET", "/v1/payouts/"+id, nil); code != 404 {
		t.Fatalf("another merchant's payout: %d", code)
	}
	if bal, err := st.ledger.Balance(ctx, tenant, "liability.pix_in_transit"); err != nil || bal != 0 {
		t.Fatalf("Pix in transit at the end: %d %v", bal, err)
	}
	st.verifyLedger("payouts without an answer")
}
