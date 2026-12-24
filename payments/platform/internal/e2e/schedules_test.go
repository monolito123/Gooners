package e2e

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/payments"
)

// standing is the merchant's newest standing payout as the API shows it, nil without one.
func (st *stack) standing(merchant string) map[string]any {
	st.t.Helper()
	_, l := st.call("GET", "/v1/payout-schedules?limit=1&merchant_id="+merchant, nil, 200)
	if d := l["data"].([]any); len(d) == 1 {
		return d[0].(map[string]any)
	}
	return nil
}

func moment(t *testing.T, v any) time.Time {
	t.Helper()
	x, err := time.Parse(time.RFC3339, str(v))
	if err != nil {
		t.Fatalf("%v is not a time: %v", v, err)
	}
	return x
}

// A standing payout sends, on each of its dates and once, what the balance has above what it
// keeps. A date on which nothing may leave is let go, and the next one takes all there is.
func TestStandingPayout(t *testing.T) {
	ctx := context.Background()
	b := &bank{sent: map[string]int{}}
	st := newStack(t, func(d *payments.Deps) { b.Sender, d.Payout = d.Payout, b })
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "A")
	reader := st.reader(st.relayURL)
	st.call("PUT", "/v1/merchants/"+merchant+"/nostr-notices", map[string]any{"npub": reader.npub}, 200)
	reader.gets([2]string{"", everything})
	st.settled(merchant, terminal, 90_000)
	st.delivered()

	// run is one pass of the job at the standing payout's next date, or a little after it.
	late := time.Duration(0)
	run := func(want int) (map[string]any, time.Time) {
		t.Helper()
		at := moment(t, st.standing(merchant)["next_payout_at"])
		if n, err := st.svc.RunPayoutSchedules(ctx, at.Add(-time.Second)); err != nil || n != 0 {
			t.Fatalf("a second early: %d %v", n, err)
		}
		if n, err := st.svc.RunPayoutSchedules(ctx, at.Add(late)); err != nil || n != want {
			t.Fatalf("on the date: %d payouts, want %d: %v", n, want, err)
		}
		if n, err := st.svc.RunPayoutSchedules(ctx, at.Add(late)); err != nil || n != 0 {
			t.Fatalf("the same date again: %d %v", n, err)
		}
		return st.standing(merchant), at
	}
	set := func(body map[string]any) map[string]any {
		t.Helper()
		body["account_id"] = account
		if body["destination"] == nil {
			body["destination"] = map[string]any{"type": "pix", "key_type": "cnpj", "key": "11.222.333/0001-81"}
		}
		_, p := st.call("POST", "/v1/payout-schedules", body, 201)
		return p
	}

	// What makes no sense is refused, and there is none yet.
	for detail, body := range map[string]map[string]any{
		"frequency is":       {"frequency": "hourly", "time": "18:00"},
		"weekday, 1":         {"frequency": "weekly", "time": "18:00"},
		"goes with a weekly": {"frequency": "daily", "weekday": 5, "time": "18:00"},
		"day, 1 to 31":       {"frequency": "monthly", "day": 32, "time": "18:00"},
		"time is HH:MM":      {"frequency": "daily", "time": "24:00"},
		"in Brasília":        {"frequency": "daily", "time": "9:00"},
		"keep and minimum":   {"frequency": "daily", "time": "18:00", "keep": -1},
		"not a valid CPF":    {"frequency": "daily", "time": "18:00", "destination": map[string]any{"type": "pix", "key_type": "cpf", "key": "52998224720"}},
		"must be a Pix key":  {"frequency": "daily", "time": "18:00", "destination": map[string]any{"type": "ted", "key_type": "cpf", "key": "52998224725"}},
	} {
		body["account_id"] = account
		if body["destination"] == nil {
			body["destination"] = map[string]any{"type": "pix", "key_type": "cnpj", "key": "11222333000181"}
		}
		if _, out := st.call("POST", "/v1/payout-schedules", body, 422); !strings.Contains(str(out["detail"]), detail) {
			t.Errorf("%v: %v", body, out)
		}
	}
	if p := st.standing(merchant); p != nil {
		t.Fatalf("one was kept: %v", p)
	}

	// ---- every Friday, all but R$ 200,00 ----
	p := set(map[string]any{"frequency": "weekly", "weekday": 5, "time": "18:00", "keep": 20_000, "minimum": 5_000})
	at := moment(t, p["next_payout_at"])
	if local := at.In(payments.BRT); p["status"] != "active" || p["object"] != "payout_schedule" || p["merchant_id"] != merchant || num(p["weekday"]) != 5 || p["day"] != nil || p["last_run"] != nil ||
		!strings.HasPrefix(str(p["created_by"]), "api:ak_") || p["destination"].(map[string]any)["key"] != "11222333000181" || num(p["minimum"]) != 5_000 ||
		local.Weekday() != time.Friday || local.Format("15:04") != "18:00" || time.Until(at) > 7*24*time.Hour {
		t.Fatalf("the standing payout: %v", p)
	}
	if ev := st.delivered()["payout_schedule.created"]; len(ev) != 1 || ev[0]["id"] != p["id"] || ev[0]["next_payout_at"] != p["next_payout_at"] || ev[0]["replaces"] != nil {
		t.Fatalf("the partner heard %v", ev)
	}
	reader.gets([2]string{"payout_schedule.created " + str(p["id"]), "Loja: a loja tem um saque programado: toda sexta-feira às 18:00, o que passar de R$ 200,00 vai para a chave Pix CNPJ 11.222.333/0001-81, se der pelo menos R$ 50,00. O próximo é em " +
		at.In(payments.BRT).Format("02/01/2006 às 15:04") + ". Se não foi você, avise o seu atendimento já."})

	available := st.wallet(account)
	x, _ := run(1)
	last := x["last_run"].(map[string]any)
	if last["result"] != "paid" || num(last["amount"]) != available-20_000 || last["reason"] != nil || !moment(t, x["next_payout_at"]).Equal(at.AddDate(0, 0, 7)) {
		t.Fatalf("after its date: %v", x)
	}
	if left := st.wallet(account); left != 20_000 {
		t.Fatalf("the balance keeps %d", left)
	}
	_, po := st.call("GET", "/v1/payouts/"+str(last["payout_id"]), nil, 200)
	if po["status"] != "paid" || po["schedule_id"] != p["id"] || num(po["amount"]) != available-20_000 || b.sent[str(po["id"])] != 1 {
		t.Fatalf("its payout: %v, sent %v", po, b.sent)
	}
	if actor, _ := st.ordered("payout.order", str(po["id"])); actor != "schedule:"+str(p["id"]) {
		t.Errorf("ordered by %s", actor)
	}
	if ev := st.delivered()["payout.paid"]; len(ev) != 1 || ev[0]["schedule_id"] != p["id"] {
		t.Fatalf("the partner heard %v", ev)
	}
	reader.gets([2]string{"payout.paid " + str(po["id"]), fmt.Sprintf("Loja: o saque programado de R$ %d,%02d caiu na conta.", (available-20_000)/100, (available-20_000)%100)})

	// ---- dates on which nothing leaves ----
	skipped := func(reason string) {
		t.Helper()
		x, at := run(0)
		if last := x["last_run"].(map[string]any); last["result"] != "skipped" || last["reason"] != reason || last["payout_id"] != nil || last["amount"] != nil || !moment(t, x["next_payout_at"]).Equal(at.AddDate(0, 0, 7)) {
			t.Fatalf("a date skipped for %s: %v", reason, x)
		}
	}
	skipped("below_minimum") // R$ 200,00 stay
	st.settled(merchant, terminal, 50_000)
	available = st.wallet(account)
	st.exec(`UPDATE merchants SET payouts_frozen_reason = 'root_key_changed', payouts_frozen_until = now() + interval '1 hour' WHERE id = $1`, merchant)
	skipped("payouts_frozen")
	st.exec(`UPDATE merchants SET payouts_frozen_reason = NULL, payouts_frozen_until = NULL, status = 'restricted' WHERE id = $1`, merchant)
	skipped("merchant_not_active")
	st.exec(`UPDATE merchants SET status = 'active' WHERE id = $1`, merchant)
	if got := st.wallet(account); got != available || len(b.sent) != 1 {
		t.Fatalf("money left: %d of %d, %v", got, available, b.sent)
	}

	// ---- a stop in the middle takes nothing, and many at once send once ----
	at = moment(t, st.standing(merchant)["next_payout_at"])
	resume := st.interruptions("UPDATE", "payout_schedules", "")
	if n, err := st.svc.RunPayoutSchedules(ctx, at); err == nil || n != 0 {
		t.Fatalf("a payout went through an interruption: %d %v", n, err)
	}
	resume()
	if got := st.wallet(account); got != available || len(b.sent) != 1 {
		t.Fatalf("an interrupted date took money: %d of %d, %v", got, available, b.sent)
	}
	var sent atomic.Int64
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			n, err := st.svc.RunPayoutSchedules(ctx, at.Add(3*7*24*time.Hour)) // and the platform had been down for three Fridays
			if err != nil {
				t.Errorf("one of many: %v", err)
			}
			sent.Add(int64(n))
		})
	}
	wg.Wait()
	if got := st.wallet(account); got != 20_000 || sent.Load() != 1 || len(b.sent) != 2 {
		t.Fatalf("many at once: %d payouts, %d left, %v", sent.Load(), got, b.sent)
	}
	if x := st.standing(merchant); !moment(t, x["next_payout_at"]).Equal(at.AddDate(0, 0, 28)) {
		t.Fatalf("after three weeks without the platform: %v", x)
	}

	// ---- a new one takes its place, and its answer from the bank gets lost ----
	st.settled(merchant, terminal, 50_000)
	st.delivered()
	first := p["id"]
	p = set(map[string]any{"frequency": "daily", "time": "00:00", "destination": map[string]any{"type": "pix", "key_type": "email", "key": "fail@example.com"}})
	if ev := st.delivered(); len(ev["payout_schedule.created"]) != 1 || ev["payout_schedule.created"][0]["replaces"] != first || len(ev["payout_schedule.ended"]) != 0 || num(p["minimum"]) != 100 || num(p["keep"]) != 0 {
		t.Fatalf("the new one is %v, and the partner heard %v", p, ev)
	}
	_, l := st.call("GET", "/v1/payout-schedules?status=ended&merchant_id="+merchant, nil, 200)
	if d := l["data"].([]any); len(d) != 1 || d[0].(map[string]any)["id"] != first || d[0].(map[string]any)["ended_reason"] != "replaced" || d[0].(map[string]any)["next_payout_at"] != nil {
		t.Fatalf("the one before: %v", l)
	}
	if _, l := st.call("GET", "/v1/payout-schedules?limit=1", nil, 200); l["has_more"] != true || l["next_cursor"] != p["id"] {
		t.Fatalf("a page of all of the partner's: %v", l)
	} else if _, l = st.call("GET", "/v1/payout-schedules?starting_after="+str(p["id"]), nil, 200); len(l["data"].([]any)) != 1 || l["data"].([]any)[0].(map[string]any)["id"] != first {
		t.Fatalf("the next page: %v", l)
	}

	// The bank refuses the key. That a payout did not reach the bank in between says nothing of it.
	available, late = st.wallet(account), 20*time.Second
	outcome := func(result string) map[string]any {
		t.Helper()
		x, _ := run(1)
		if last := x["last_run"].(map[string]any); last["result"] != result || num(last["amount"]) != available {
			t.Fatalf("want %s: %v", result, x)
		}
		return x
	}
	outcome("failed")
	outcome("failed")
	b.down = true
	x = outcome("processing")
	b.down = false
	st.exec(`UPDATE payouts SET updated_at = now() - interval '1 minute', created_at = created_at - interval '26 minutes' WHERE id = $1`, x["last_run"].(map[string]any)["payout_id"])
	if n, err := st.svc.FinishPayouts(ctx); err != nil || n != 1 {
		t.Fatalf("given back: %d %v", n, err)
	}
	if x = st.standing(merchant); x["status"] != "active" || st.wallet(account) != available {
		t.Fatalf("after two refusals and one that never arrived: %v, balance %d of %d", x, st.wallet(account), available)
	}
	st.delivered()
	x = outcome("failed")
	if x["status"] != "ended" || x["ended_reason"] != "destination_refused" || x["ended_at"] == nil || x["next_payout_at"] != nil || st.wallet(account) != available {
		t.Fatalf("after three refusals: %v, balance %d of %d", x, st.wallet(account), available)
	}
	if ev := st.delivered(); len(ev["payout.failed"]) != 1 || len(ev["payout_schedule.ended"]) != 1 || ev["payout_schedule.ended"][0]["reason"] != "destination_refused" {
		t.Fatalf("the partner heard %v", ev)
	}

	// A payout that arrives starts the count again.
	p = set(map[string]any{"frequency": "monthly", "day": 31, "time": "07:30", "minimum": 1})
	st.exec(`UPDATE payout_schedules SET refusals = 2 WHERE id = $1`, p["id"])
	outcome("paid")
	var refusals int
	if err := st.pool.QueryRow(ctx, `SELECT refusals FROM payout_schedules WHERE id = $1`, p["id"]).Scan(&refusals); err != nil || refusals != 0 {
		t.Fatalf("%d refusals after one that was paid: %v", refusals, err)
	}

	// ---- canceled, by its own partner only ----
	other := st.partner(tenantB)
	if _, l := other.call("GET", "/v1/payout-schedules", nil, 200); len(l["data"].([]any)) != 0 {
		t.Errorf("another partner sees %v", l)
	}
	other.call("POST", "/v1/payout-schedules/"+str(p["id"])+"/cancel", nil, 404)
	st.delivered()
	_, x = st.call("POST", "/v1/payout-schedules/"+str(p["id"])+"/cancel", nil, 200)
	if x["status"] != "ended" || x["ended_reason"] != "canceled" {
		t.Fatalf("canceled: %v", x)
	}
	if ev := st.delivered()["payout_schedule.ended"]; len(ev) != 1 || ev[0]["reason"] != "canceled" || ev[0]["id"] != p["id"] {
		t.Fatalf("the partner heard %v", ev)
	}
	if actor, _ := st.ordered("payout_schedule.cancel", str(p["id"])); !strings.HasPrefix(actor, "api:ak_") {
		t.Errorf("canceled by %s", actor)
	}
	st.call("POST", "/v1/payout-schedules/"+str(p["id"])+"/cancel", nil, 409)
	st.call("POST", "/v1/payout-schedules/psch_01JBK7F6G7H8J9K0M1M2N3P4Q5/cancel", nil, 404)
	if n, err := st.svc.RunPayoutSchedules(ctx, time.Now().AddDate(1, 0, 0)); err != nil || n != 0 {
		t.Fatalf("an ended one sent %d payouts: %v", n, err)
	}

	// ---- not for a merchant whose money may not leave, and none once it is closed ----
	st.exec(`UPDATE merchants SET status = 'restricted' WHERE id = $1`, merchant)
	st.call("POST", "/v1/payout-schedules", map[string]any{"account_id": account, "frequency": "daily", "time": "18:00", "destination": map[string]any{"type": "pix", "key_type": "cnpj", "key": "11222333000181"}}, 409)
	st.exec(`UPDATE merchants SET status = 'active' WHERE id = $1`, merchant)
	closing, itsAccount := st.merchant(st.key)
	st.call("POST", "/v1/payout-schedules", map[string]any{"account_id": itsAccount, "frequency": "daily", "time": "18:00", "destination": map[string]any{"type": "pix", "key_type": "cnpj", "key": "11222333000181"}}, 201)
	if _, err := st.svc.SetMerchantStatus(ctx, tenant, closing, payments.MerchantClosed, "encerrou", "ops:ana"); err != nil {
		t.Fatal(err)
	}
	if x := st.standing(closing); x["status"] != "ended" || x["ended_reason"] != "merchant_closed" {
		t.Fatalf("a closed merchant's: %v", x)
	}
}

// A phone sets one up with somebody's finger on it, and only for its own shop. When the phone goes,
// so does what it set up: whoever has the phone may have said where the money goes.
func TestAPhonesStandingPayout(t *testing.T) {
	st := newStack(t)
	owner, _ := enrolledPhone(t, st)
	merchant := owner.merchant
	body := map[string]any{"account_id": owner.account, "frequency": "daily", "time": "18:00", "destination": map[string]any{"type": "pix", "key_type": "email", "key": "ladrao@example.com"}}
	if c, out := owner.do("POST", "/v1/payout-schedules", body); c != http.StatusForbidden || out["code"] != "step_up_required" {
		t.Fatalf("without a finger: %d %v", c, out)
	}
	other, itsAccount := st.merchant(st.key)
	theirs := map[string]any{"account_id": itsAccount, "frequency": "daily", "time": "18:00", "destination": body["destination"]}
	if c, out := owner.confirmed("POST", "/v1/payout-schedules", theirs); c < 400 || c >= 500 {
		t.Fatalf("another shop's money: %d %v", c, out)
	}
	_, p := st.call("POST", "/v1/payout-schedules", theirs, 201)
	if c, out := owner.do("POST", "/v1/payout-schedules/"+str(p["id"])+"/cancel", nil); c < 400 || c >= 500 {
		t.Fatalf("another shop's standing payout: %d %v", c, out)
	}
	if c, out := owner.do("GET", "/v1/payout-schedules?merchant_id="+other, nil); c < 400 || c >= 500 {
		t.Fatalf("another shop's list: %d %v", c, out)
	}

	c, p := owner.confirmed("POST", "/v1/payout-schedules", body)
	if c != 201 || p["created_by"] != "device:"+owner.deviceID {
		t.Fatalf("with a finger: %d %v", c, p)
	}
	if actor, proof := st.ordered("payout_schedule.create", str(p["id"])); actor != "device:"+owner.deviceID || !strings.Contains(string(proof), owner.device.PubHex) {
		t.Errorf("set up by %s: %s", actor, proof)
	}
	if c, l := owner.do("GET", "/v1/payout-schedules", nil); c != 200 || len(l["data"].([]any)) != 1 || l["data"].([]any)[0].(map[string]any)["id"] != p["id"] {
		t.Fatalf("its own shop's: %d %v", c, l)
	}
	// It is no money leaving, so any phone of the shop ends it, as it is.
	if c, x := owner.do("POST", "/v1/payout-schedules/"+str(p["id"])+"/cancel", nil); c != 200 || x["ended_reason"] != "canceled" {
		t.Fatalf("canceled from the phone: %d %v", c, x)
	}

	// The partner stops the phone.
	if c, p = owner.confirmed("POST", "/v1/payout-schedules", body); c != 201 {
		t.Fatalf("again: %d %v", c, p)
	}
	st.delivered()
	st.call("POST", "/v1/merchants/"+merchant+"/devices/"+owner.deviceID+"/revoke", map[string]any{"reason": "perdido"}, 200)
	if x := st.standing(merchant); x["id"] != p["id"] || x["ended_reason"] != "device_revoked" {
		t.Fatalf("what a stopped phone set up: %v", x)
	}
	if ev := st.delivered(); len(ev["payout_schedule.ended"]) != 1 || ev["payout_schedule.ended"][0]["reason"] != "device_revoked" || len(ev["device.revoked"]) != 1 {
		t.Fatalf("the partner heard %v", ev)
	}

	// A phone whose key was copied: two journals, both signed by it.
	forked, root := enrolledPhone(t, st)
	if c, p = forked.confirmed("POST", "/v1/payout-schedules", map[string]any{"account_id": forked.account, "frequency": "daily", "time": "18:00", "destination": body["destination"]}); c != 201 {
		t.Fatalf("before the fork: %d %v", c, p)
	}
	st.call("POST", "/v1/payout-schedules", map[string]any{"account_id": owner.account, "frequency": "daily", "time": "18:00", "destination": body["destination"]}, 201)
	for _, kind := range []string{"session_start", "session_end"} {
		if c, out := forked.do("POST", "/v1/terminal/journal", map[string]any{"entries": []any{journalEntry(t, forked.device, root.PubHex, 1, nil, kind, nil)}}); c != 200 {
			t.Fatalf("its journal: %d %v", c, out)
		}
	}
	if x := st.standing(forked.merchant); x["id"] != p["id"] || x["ended_reason"] != "device_revoked" {
		t.Fatalf("what a phone with two journals set up: %v", x)
	}
	if x := st.standing(merchant); x["status"] != "active" {
		t.Fatalf("what the partner set up for another merchant: %v", x)
	}
}
