package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/metrics"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/internal/pricing"
	"github.com/monolito123/Gooners/payments/platform/internal/risk"
)

// clock is the service's clock, moved forward by the tests.
type clock struct{ offset atomic.Int64 }

func (c *clock) now() time.Time { return time.Now().Add(time.Duration(c.offset.Load())) }

func (c *clock) advance(d time.Duration) { c.offset.Add(int64(d)) }

// tiered creates an instant merchant of a tier, with a terminal.
func (st *stack) tiered(document, tier string) (merchant, account, terminal string) {
	st.t.Helper()
	_, m := st.call("POST", "/v1/merchants", map[string]any{
		"legal": map[string]any{"document": map[string]any{"type": "cnpj", "number": document}, "legal_name": "Loja " + document, "trade_name": "Loja", "mcc": "5812", "city": "Recife"},
		"plan":  map[string]any{"CreditBps": 319, "DebitBps": 137, "InstallmentBps": 499, "PixBps": 0, "Tier": tier, "Instant": true},
	}, 201)
	_, term := st.call("POST", "/v1/terminals", map[string]any{"merchant_id": m["id"]}, 201)
	return m["id"].(string), m["account_id"].(string), term["terminal_id"].(string)
}

// settled takes a card sale and returns its settlement.
func (st *stack) settled(merchant, terminal string, amount int64) (string, map[string]any) {
	st.t.Helper()
	_, pi := st.call("POST", "/v1/payment-intents", map[string]any{"merchant_id": merchant, "amount": amount, "channel": "card_present"}, 201)
	r := st.tap(pi["id"].(string), terminal, "4111111111111111", visaAID, "credit")
	if r["status"] != "approved" {
		st.t.Fatalf("sale of %d: %v", amount, r)
	}
	return pi["id"].(string), r["settlement"].(map[string]any)
}

// verify checks the ledger's invariants and the reserve lots against the reserve accounts.
func (st *stack) verify(step string) {
	st.t.Helper()
	if v, err := st.ledger.Verify(context.Background(), ledger.DefaultVerifyOptions); err != nil || len(v) > 0 {
		st.t.Fatalf("%s: ledger invariants: %v %v", step, v, err)
	}
	reg := metrics.NewRegistry()
	st.svc.RegisterMetrics(reg)
	var b bytes.Buffer
	reg.Write(context.Background(), &b)
	for _, line := range strings.Split(b.String(), "\n") {
		if strings.HasPrefix(line, "goonerspay_reserve_mismatch_centavos{") && !strings.HasSuffix(line, " 0") {
			st.t.Fatalf("%s: the reserve lots and the reserve accounts differ: %s", step, line)
		}
	}
}

func (st *stack) quote(account string, amount int64, want int) map[string]any {
	st.t.Helper()
	_, q := st.call("POST", "/v1/payouts/quotes", map[string]any{"account_id": account, "amount": amount, "destination": map[string]any{"type": "pix", "key_type": "email", "key": "loja@example.com"}}, want)
	return q
}

// The platform never advances a merchant more than its tier allows (docs/07 §1.4): over the
// limit a sale settles on schedule, and a payout is limited to what fits.
func TestAdvanceLimits(t *testing.T) {
	ck := &clock{}
	st := newStack(t, func(c *payments.Config) {
		c.Now = ck.now
		c.Limits = pricing.Limits{"A": {ExposureDays: 30, Starting: 30_000}, "B": {ExposureDays: 15, Starting: 10_000}}
	})
	ctx := context.Background()
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "A")

	// Two sales fit in the starting limit; the third settles on schedule, and says why.
	_, s1 := st.settled(merchant, terminal, 12_990)
	_, s2 := st.settled(merchant, terminal, 12_990)
	if s1["mode"] != "instant" || s2["mode"] != "instant" || s1["limited"] != nil {
		t.Fatalf("sales within the limit: %v, %v", s1, s2)
	}
	_, s3 := st.settled(merchant, terminal, 12_990)
	if s3["mode"] != "standard" || s3["limited"] != true || num(s3["advance_fee"]) != 0 {
		t.Fatalf("a sale over the limit: %v", s3)
	}
	net := int64(12_990) - num(s3["merchant_discount"])
	left := 30_000 - 2*net
	b := st.balance(account)
	if num(b["pending"]) != net || num(b["instant_eligible"]) != left {
		t.Fatalf("balance %v: want %d pending, %d of it eligible", b, net, left)
	}
	// A payout can use what is available and nothing that would pass the limit.
	avail := num(b["available"])
	if q := st.quote(account, avail+1, 422); !strings.Contains(fmt.Sprint(q["detail"]), "limit") {
		t.Fatalf("a quote over the limit: %v", q)
	}
	st.quote(account, avail, 201)

	// A smaller sale still fits.
	if _, s := st.settled(merchant, terminal, 3_000); s["mode"] != "instant" {
		t.Fatalf("a sale that fits what is left: %v", s)
	}

	// The limit follows the merchant's sales: with 30 days of them on record, it covers them all.
	ck.advance(11 * time.Minute) // past the replica's cached volume
	if got := num(st.balance(account)["instant_eligible"]); got != net {
		t.Fatalf("with %d sold the pending %d should be eligible, not %d", 3*net, net, got)
	}

	// Two payouts quoted on the same receivable: one of them gets it.
	avail = num(st.balance(account)["available"])
	quotes := []map[string]any{st.quote(account, avail+1, 201), st.quote(account, avail+1, 201)}
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i, q := range quotes {
		wg.Go(func() {
			codes[i], _ = st.call("POST", "/v1/payouts", map[string]any{"quote_id": q["id"]}, 0)
		})
	}
	wg.Wait()
	slices.Sort(codes)
	if !slices.Equal(codes, []int{http.StatusCreated, http.StatusConflict}) {
		t.Fatalf("two payouts of the same receivable: %v", codes)
	}

	// A sale takes the room a quote counted on: the payout is refused and nothing is spent.
	if _, s := st.settled(merchant, terminal, 12_990); s["limited"] != true {
		t.Fatalf("a sale with the limit full: %v", s)
	}
	ck.advance(11 * time.Minute)
	avail = num(st.balance(account)["available"])
	q := st.quote(account, avail+1, 201)
	if _, s := st.settled(merchant, terminal, 3_000); s["mode"] != "instant" {
		t.Fatalf("a sale within the limit: %v", s)
	}
	if c, p := st.call("POST", "/v1/payouts", map[string]any{"quote_id": q["id"]}, 0); c != http.StatusConflict || !strings.Contains(fmt.Sprint(p["detail"]), "limit") {
		t.Fatalf("a payout past the limit: %d %v", c, p)
	}
	var used bool
	var pendingFree int
	_ = st.pool.QueryRow(ctx, `SELECT used FROM payout_quotes WHERE id = $1`, q["id"]).Scan(&used)
	_ = st.pool.QueryRow(ctx, `SELECT count(*) FROM receivables WHERE merchant_id = $1 AND status = 'pending' AND claim IS NULL AND advance_fee = 0`, merchant).Scan(&pendingFree)
	if used || pendingFree != 1 {
		t.Fatalf("after a refused payout: quote used %t, %d receivables free", used, pendingFree)
	}

	var claims int
	_ = st.pool.QueryRow(ctx, `SELECT count(*) FROM receivables WHERE claim IS NOT NULL`).Scan(&claims)
	if claims != 0 {
		t.Fatalf("%d claims left behind", claims)
	}
	st.verify("limits")

	// A tier that is not advanced to at all.
	if _, err := st.svc.SetMerchantTier(ctx, tenant, merchant, "D", "repeated chargebacks", "ops:ana"); err != nil {
		t.Fatal(err)
	}
	if _, s := st.settled(merchant, terminal, 1_000); s["mode"] != "standard" || s["limited"] != nil {
		t.Fatalf("a tier D sale: %v", s)
	}
	if got := num(st.balance(account)["instant_eligible"]); got != 0 {
		t.Fatalf("tier D with %d eligible", got)
	}
}

// Outside the sandbox a partner cannot choose the best tier for a new merchant: the tier decides
// how much of the platform's money it is advanced.
func TestPartnersCannotRaiseTiers(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	svc := payments.New(payments.Config{Env: "certification"}, payments.Deps{Pool: st.pool, Ledger: st.ledger})
	create := func(tier string) (*payments.Merchant, error) {
		return svc.CreateMerchant(ctx, tenant, payments.MerchantInput{LegalName: "Loja", TradeName: "Loja", Document: cnpj("112223330001"), MCC: "5812", City: "Recife",
			Plan: pricing.Plan{CreditBps: 319, DebitBps: 137, InstallmentBps: 499, Tier: tier, Instant: true}})
	}
	if _, err := create("A"); !errors.Is(err, payments.ErrInvalid) {
		t.Fatalf("a new tier A merchant: %v", err)
	}
	if m, err := create("C"); err != nil || m.RiskTier != "C" {
		t.Fatalf("a tier C merchant: %+v %v", m, err)
	}
	m, err := create("B")
	if err != nil {
		t.Fatal(err)
	}
	r, err := svc.SetMerchantTier(ctx, tenant, m.ID, "A", "two clean years at the previous acquirer", "ops:ana")
	if err != nil || r.PlanTier != "A" || r.RiskTier != "A" {
		t.Fatalf("an operator raises the tier: %+v %v", r, err)
	}
	if _, err := svc.SetMerchantTier(ctx, tenant, m.ID, "A", "again", "ops:ana"); !errors.Is(err, payments.ErrConflict) {
		t.Fatalf("the same tier again: %v", err)
	}
}

// The rolling reserve (docs/07 §1.4): part of each tier C advance is held for 90 days. It pays
// what the merchant owes when the wallet cannot, and the rest returns to the wallet.
func TestRollingReserve(t *testing.T) {
	ck := &clock{}
	st := newStack(t, func(c *payments.Config) {
		c.Now = ck.now
		c.Limits = pricing.Limits{"A": {ExposureDays: 30, Starting: 5_000_000}, "C": {ExposureDays: 3, ReserveBps: 1000, Starting: 1_000_000}}
	})
	ctx := context.Background()
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "C")
	settle := func() int {
		t.Helper()
		n, err := st.svc.SettleReserves(ctx, ck.now())
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Held at the sale.
	pi1, s1 := st.settled(merchant, terminal, 20_000)
	kept := 20_000 - num(s1["merchant_discount"])
	reserve := (kept + 5) / 10
	if s1["mode"] != "instant" || num(s1["reserve"]) != reserve || num(s1["net_available"]) != kept-num(s1["advance_fee"])-reserve {
		t.Fatalf("a tier C sale of %d net: %v", kept, s1)
	}
	b := st.balance(account)
	day := pricing.Date(ck.now()).AddDate(0, 0, 90).Format("2006-01-02")
	if num(b["reserved"]) != reserve || num(b["available"]) != num(s1["net_available"]) || fmt.Sprint(b["reserved_by_date"]) != fmt.Sprint([]any{map[string]any{"date": day, "amount": float64(reserve)}}) {
		t.Fatalf("balance %v, want %d reserved until %s", b, reserve, day)
	}
	st.verify("hold")

	// Held in a payout's advance too: the quote advances more than it pays.
	if _, err := st.pool.Exec(ctx, `UPDATE merchants SET plan = plan || '{"instant": false}' WHERE id = $1`, merchant); err != nil {
		t.Fatal(err)
	}
	_, s2 := st.settled(merchant, terminal, 20_000)
	if s2["mode"] != "standard" || s2["reserve"] != nil {
		t.Fatalf("a scheduled sale: %v", s2)
	}
	ck.advance(24 * time.Hour) // the second lot is a day younger
	avail := num(st.balance(account)["available"])
	st.quote(account, avail+kept, 422) // the whole receivable cannot be paid out: a tenth is held
	q := st.quote(account, avail+kept-reserve, 201)
	funding := q["funding"].(map[string]any)
	line := funding["advance_detail"].([]any)[0].(map[string]any)
	if num(funding["advanced"]) != kept || num(funding["reserved"]) != reserve || num(line["reserve"]) != reserve || q["risk_tier"] != "C" {
		t.Fatalf("a tier C quote: %v", q)
	}
	st.call("POST", "/v1/payouts", map[string]any{"quote_id": q["id"]}, 201)
	b = st.balance(account)
	if num(b["reserved"]) != 2*reserve || num(b["pending"]) != 0 {
		t.Fatalf("after the payout: %v", b)
	}
	st.verify("payout")

	// A chargeback the empty wallet cannot cover: the reserve pays, the oldest lot first.
	if wallet := num(b["available"]); wallet > 0 {
		st.call("POST", "/v1/payouts", map[string]any{"quote_id": st.quote(account, wallet, 201)["id"]}, 201)
	}
	rrn, code := st.authOf(pi1)
	debt := reserve + 500 // more than the first lot
	if _, err := st.svc.ApplyDisputeNotice(ctx, tenant, payments.DisputeNotice{Event: payments.NoticeOpened, Scheme: "visa", NetworkCaseID: "RES-1", ReasonCode: "13.1",
		Category: "consumer_dispute", Amount: debt, RRN: rrn, AuthCode: code, EvidenceDueAt: ck.now().Add(240 * time.Hour), Source: "test"}); err != nil {
		t.Fatal(err)
	}
	owed := st.ledgerBalance(ledger.MerchantRecoverable(merchant))
	if owed != debt {
		t.Fatalf("the merchant owes %d of %d", owed, debt)
	}
	if _, err := st.svc.RecoverShortfalls(ctx); err != nil {
		t.Fatal(err)
	}
	if n := settle(); n != 2 {
		t.Fatalf("%d lots used, want 2", n)
	}
	if owed := st.ledgerBalance(ledger.MerchantRecoverable(merchant)); owed != 0 {
		t.Fatalf("still owes %d", owed)
	}
	var lots []int64
	rows, _ := st.pool.Query(ctx, `SELECT remaining FROM reserve_lots WHERE merchant_id = $1 ORDER BY releases_on`, merchant)
	for rows.Next() {
		var n int64
		_ = rows.Scan(&n)
		lots = append(lots, n)
	}
	if !slices.Equal(lots, []int64{0, reserve - 500}) {
		t.Fatalf("lots %v after paying %d", lots, debt)
	}
	if n := settle(); n != 0 {
		t.Fatalf("%d movements with nothing owed and nothing due", n)
	}
	st.verify("use")

	// The rest is released 90 days after its advance, not before.
	ck.advance(88 * 24 * time.Hour)
	if n := settle(); n != 0 {
		t.Fatalf("%d lots released early", n)
	}
	ck.advance(2 * 24 * time.Hour)
	before := num(st.balance(account)["available"])
	if n := settle(); n != 1 {
		t.Fatalf("%d lots released", n)
	}
	b = st.balance(account)
	if num(b["reserved"]) != 0 || num(b["available"]) != before+reserve-500 || len(b["reserved_by_date"].([]any)) != 0 {
		t.Fatalf("after the release: %v", b)
	}
	st.verify("release")

	// A cancelled sale gives its reserve back with it.
	if _, err := st.pool.Exec(ctx, `UPDATE merchants SET plan = plan || '{"instant": true}' WHERE id = $1`, merchant); err != nil {
		t.Fatal(err)
	}
	before = num(st.balance(account)["available"])
	pi3, s3 := st.settled(merchant, terminal, 10_000)
	if num(s3["reserve"]) == 0 {
		t.Fatalf("no reserve: %v", s3)
	}
	st.call("POST", "/v1/payment-intents/"+pi3+"/cancel", nil, 200)
	if b := st.balance(account); num(b["reserved"]) != 0 || num(b["available"]) != before {
		t.Fatalf("after the cancellation: %v, want %d available", b, before)
	}
	st.verify("cancel")
}

// A process that stops between posting money and recording it is finished by the next periodic
// run: nothing is paid twice and nothing stays stuck.
func TestInterruptedReleases(t *testing.T) {
	ck := &clock{}
	st := newStack(t, func(c *payments.Config) {
		c.Now = ck.now
		c.Limits = pricing.Limits{"C": {ExposureDays: 3, ReserveBps: 1000, Starting: 1_000_000}}
	})
	ctx := context.Background()
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "C")
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := st.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(want int) {
		t.Helper()
		if n, err := st.svc.FinishClaims(ctx); err != nil || n != want {
			t.Fatalf("finished %d claims, want %d: %v", n, want, err)
		}
	}
	state := func(pi string) (status string, claimed bool, fee, reserve int64) {
		t.Helper()
		if err := st.pool.QueryRow(ctx, `SELECT status, claim IS NOT NULL, advance_fee, reserve FROM receivables WHERE payment_intent_id = $1`, pi).Scan(&status, &claimed, &fee, &reserve); err != nil {
			t.Fatal(err)
		}
		return
	}

	// Stopped after the advance's journal: still pending, still claimed, no reserve lot.
	pi, s := st.settled(merchant, terminal, 10_000)
	exec(`DELETE FROM reserve_lots`)
	exec(`UPDATE receivables SET status = 'pending', claim = 'advance', claimed_until = $1`, ck.now().Add(2*time.Minute))
	wallet := num(st.balance(account)["available"])
	ck.advance(60 * 24 * time.Hour) // well past its settlement date
	if n, err := st.svc.ReleaseDue(ctx, ck.now()); err != nil || n != 0 {
		t.Fatalf("a claimed receivable was released: %d %v", n, err)
	}
	finish(1)
	if status, claimed, fee, reserve := state(pi); status != "advanced" || claimed || fee != num(s["advance_fee"]) || reserve != num(s["reserve"]) {
		t.Fatalf("after recovery: %s %t %d %d", status, claimed, fee, reserve)
	}
	if n, err := st.svc.ReleaseDue(ctx, ck.now()); err != nil || n != 0 || num(st.balance(account)["available"]) != wallet {
		t.Fatalf("paid twice: %d %v", n, err)
	}
	st.verify("advance")

	// Stopped before it: the receivable is free, without a fee, and settles on schedule.
	exec(`UPDATE merchants SET plan = plan || '{"instant": false}' WHERE id = $1`, merchant)
	pi, _ = st.settled(merchant, terminal, 10_000)
	exec(`UPDATE receivables SET claim = 'advance', claimed_until = $2, advance_fee = 90, reserve = 900 WHERE payment_intent_id = $1`, pi, ck.now().Add(2*time.Minute))
	finish(0) // not before the claim lapses
	ck.advance(3 * time.Minute)
	finish(1)
	if status, claimed, fee, reserve := state(pi); status != "pending" || claimed || fee != 0 || reserve != 0 {
		t.Fatalf("a dropped claim: %s %t %d %d", status, claimed, fee, reserve)
	}
	ck.advance(45 * 24 * time.Hour)
	if n, err := st.svc.ReleaseDue(ctx, ck.now()); err != nil || n != 1 {
		t.Fatalf("the freed receivable: %d released, %v", n, err)
	}
	st.verify("dropped")

	// A cancellation that stopped after the ledger's reversal is certain, and what is left of it
	// is completed: the network's reversal, the sale's receivable and its reserve.
	exec(`UPDATE merchants SET plan = plan || '{"instant": true}' WHERE id = $1`, merchant)
	reserved := num(st.balance(account)["reserved"])
	pi, _ = st.settled(merchant, terminal, 10_000)
	authorization := func() (status string) {
		t.Helper()
		if err := st.pool.QueryRow(ctx, `SELECT status FROM authorizations WHERE payment_intent_id = $1`, pi).Scan(&status); err != nil {
			t.Fatal(err)
		}
		return
	}
	exec(`CREATE FUNCTION stop() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'stopped'; END $$`)
	exec(`CREATE TRIGGER stop BEFORE UPDATE ON authorizations FOR EACH ROW EXECUTE FUNCTION stop()`)
	if p, err := st.svc.Cancel(ctx, tenant, pi, ""); err != nil || p.Status != "canceled" {
		t.Fatalf("a cancellation interrupted at the network: %+v %v", p, err)
	}
	exec(`DROP TRIGGER stop ON authorizations`)
	if status, claimed, _, _ := state(pi); status != "advanced" || !claimed || authorization() != "approved" {
		t.Fatalf("the interrupted cancellation: receivable %s (claimed %t), authorization %s", status, claimed, authorization())
	}
	st.verifyLedger("interrupted cancellation")
	if _, err := st.svc.Cancel(ctx, tenant, pi, ""); !errors.Is(err, payments.ErrConflict) {
		t.Fatalf("a second cancellation while the first may be at work: %v", err)
	}
	// Meanwhile nothing moves its reserve.
	if n, err := st.svc.SettleReserves(ctx, ck.now().Add(91*24*time.Hour)); err != nil || n != 1 { // the first sale's lot only
		t.Fatalf("%d reserve movements during a cancellation: %v", n, err)
	}
	ck.advance(3 * time.Minute)
	finish(1)
	if _, p := st.call("GET", "/v1/payment-intents/"+pi, nil, 200); p["status"] != "canceled" {
		t.Fatalf("the cancelled sale is %v", p["status"])
	}
	if status, claimed, _, _ := state(pi); status != "reversed" || claimed || authorization() != "reversed" {
		t.Fatalf("the cancelled sale's receivable is %s (claimed %t), its authorization %s", status, claimed, authorization())
	}
	if got := num(st.balance(account)["reserved"]); got != 0 {
		t.Fatalf("reserved %d (it was %d before the sale)", got, reserved)
	}
	st.verify("resumed cancellation")

	// One refused for lack of money leaves the sale as it was.
	pi, _ = st.settled(merchant, terminal, 10_000)
	st.call("POST", "/v1/payouts", map[string]any{"quote_id": st.quote(account, num(st.balance(account)["available"]), 201)["id"]}, 201)
	if _, err := st.svc.Cancel(ctx, tenant, pi, ""); !errors.Is(err, payments.ErrFunds) {
		t.Fatalf("a cancellation the wallet cannot cover: %v", err)
	}
	var moving int
	_ = st.pool.QueryRow(ctx, `SELECT count(*) FROM reserve_lots WHERE move IS NOT NULL`).Scan(&moving)
	if status, claimed, _, _ := state(pi); status != "advanced" || claimed || moving != 0 {
		t.Fatalf("after a refused cancellation: %s, claimed %t, %d lots moving", status, claimed, moving)
	}
	st.verify("refused cancellation")

	// An interrupted movement of the reserve is posted once.
	exec(`UPDATE reserve_lots SET move = 'release', move_amount = remaining WHERE remaining > 0`)
	if n, err := st.svc.SettleReserves(ctx, ck.now()); err != nil || n != 1 {
		t.Fatalf("an interrupted movement: %d %v", n, err)
	}
	exec(`UPDATE reserve_lots SET moves = moves - 1, remaining = amount, move = 'release', move_amount = amount WHERE receivable_id = (SELECT id FROM receivables WHERE payment_intent_id = $1)`, pi) // posted, not recorded
	wallet = num(st.balance(account)["available"])
	if _, err := st.svc.SettleReserves(ctx, ck.now()); err != nil || num(st.balance(account)["available"]) != wallet {
		t.Fatalf("a movement was posted twice: %v", err)
	}
	st.verify("interrupted movement")
}

func (st *stack) verifyLedger(step string) {
	st.t.Helper()
	if v, err := st.ledger.Verify(context.Background(), ledger.DefaultVerifyOptions); err != nil || len(v) > 0 {
		st.t.Fatalf("%s: ledger invariants: %v %v", step, v, err)
	}
}

// The daily watch on merchants (docs/01 §7.3): one close to a scheme's programme, or suddenly
// different, is advanced less until an operator looks into it.
func TestMerchantMonitoring(t *testing.T) {
	// Ten in the morning in Brasília, after the hour the daily run starts.
	base := time.Now().UTC().Truncate(24 * time.Hour).Add(13 * time.Hour)
	ck := &clock{}
	ck.offset.Store(int64(time.Until(base)))
	st := newStack(t, func(c *payments.Config) {
		c.Now = ck.now
		c.Programmes = []risk.Programme{{Name: "visa_vamp", Brand: "visa", RatioBps: 1000, Count: 5}}
	})
	ctx := context.Background()
	merchant, _, terminal := st.tiered(cnpj("112223330001"), "A")
	quiet, _, quietTerminal := st.tiered(cnpj("112223330002"), "A")
	monitor := func(want int) {
		t.Helper()
		if n, err := st.svc.MonitorMerchants(ctx, ck.now()); err != nil || n != want {
			t.Fatalf("%d merchants' tiers lowered, want %d: %v", n, want, err)
		}
	}
	dispute := func(pi, id, category string) {
		t.Helper()
		if _, err := st.svc.ApplyDisputeNotice(ctx, tenant, payments.DisputeNotice{Event: payments.NoticeOpened, Scheme: "visa", NetworkCaseID: id, ReasonCode: "13.1", Category: category,
			Amount: 1_000, PaymentIntentID: pi, EvidenceDueAt: ck.now().Add(240 * time.Hour), Source: "test"}); err != nil {
			t.Fatal(err)
		}
		// The service's clock is ahead of the database's.
		if _, err := st.pool.Exec(ctx, `UPDATE disputes SET created_at = $2 WHERE network_case_id = $1`, id, ck.now()); err != nil {
			t.Fatal(err)
		}
	}
	tier := func(id string) string {
		_, m := st.call("GET", "/v1/merchants/"+id, nil, 200)
		return m["risk_tier"].(string) + " " + fmt.Sprint(m["risk_reasons"])
	}

	var sales []string
	for range 20 {
		sales = append(sales, st.sale(merchant, terminal, 5_000))
	}
	dispute(st.sale(quiet, quietTerminal, 5_000), "Q-1", "consumer_dispute")
	monitor(0) // one dispute of a small merchant is not a pattern
	if got := tier(quiet); got != "A <nil>" {
		t.Fatalf("a merchant with one dispute: %s", got)
	}

	// Three disputes in 20 sales: 15%, over a ratio of 10% though below its count.
	for i := range 3 {
		dispute(sales[i], fmt.Sprintf("D-%d", i), "consumer_dispute")
	}
	monitor(1)
	monitor(0) // the reason is open already
	if got := tier(merchant); got != "B [dispute_ratio]" {
		t.Fatalf("after three disputes: %s", got)
	}
	r, err := st.svc.MerchantRisk(ctx, tenant, merchant)
	if err != nil || r.PlanTier != "A" || r.RiskTier != "B" || len(r.Reasons) != 1 || len(r.Monitoring) != 1 ||
		r.Monitoring[0].Level != risk.WatchClose || r.Monitoring[0].RatioBps != 1500 || r.Monitoring[0].Disputes != 3 {
		t.Fatalf("the operators' view: %+v %v", r, err)
	}
	var body []byte
	if err := st.pool.QueryRow(ctx, `SELECT body FROM webhook_deliveries WHERE type = 'account.reserve.changed'`).Scan(&body); err != nil {
		t.Fatal(err)
	}
	var ev struct{ Data map[string]any }
	_ = json.Unmarshal(body, &ev)
	if obj, _ := ev.Data["object"].(map[string]any); obj["risk_tier"] != "B" && ev.Data["risk_tier"] != "B" {
		t.Fatalf("the event: %s", body)
	}

	// An operator clears it: the same disputes do not open it again, new ones do.
	if _, err := st.svc.ClearDowngrade(ctx, tenant, merchant, payments.LowerDisputeRatio, "", "ops:ana"); err == nil {
		t.Fatal("cleared without a note")
	}
	if _, err := st.svc.ClearDowngrade(ctx, tenant, merchant, payments.LowerDisputeRatio, "one supplier's faulty batch, refunded", "ops:ana"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.svc.ClearDowngrade(ctx, tenant, merchant, payments.LowerDisputeRatio, "again", "ops:ana"); !errors.Is(err, payments.ErrNotFound) {
		t.Fatalf("clearing it twice: %v", err)
	}
	if got := tier(merchant); got != "A <nil>" {
		t.Fatalf("after the operator's review: %s", got)
	}
	monitor(0)
	ck.advance(time.Hour)
	for i := 3; i < 6; i++ { // now six, and three of them confirmed fraud in a week with none before
		dispute(sales[i], fmt.Sprintf("D-%d", i), "fraud")
	}
	monitor(2)
	if got := tier(merchant); got != "C [dispute_ratio fraud_spike]" {
		t.Fatalf("after three fraud disputes more: %s", got)
	}
	if r, _ := st.svc.MerchantRisk(ctx, tenant, merchant); r.Monitoring[0].Level != risk.WatchOver || r.ReserveBps != 1000 {
		t.Fatalf("over the programme: %+v", r)
	}

	// A month of small sales, then a week of large ones.
	shifted, _, _ := st.tiered(cnpj("112223330003"), "B")
	sold := func(n int, amount int64, ago time.Duration) {
		t.Helper()
		if _, err := st.pool.Exec(ctx, `INSERT INTO payment_intents (id, tenant_id, merchant_id, status, amount, currency, channel, capture_method, amount_captured, card_brand, captured_at)
			SELECT 'pi_shift_' || $3::bigint || '_' || g, $1, $2, 'captured', $3, 'BRL', 'card_present', 'automatic', $3, 'mastercard', $4 FROM generate_series(1, $5) g`,
			tenant, shifted, amount, ck.now().Add(-ago), n); err != nil {
			t.Fatal(err)
		}
	}
	sold(20, 4_500, 12*24*time.Hour)
	sold(9, 25_000, 24*time.Hour)
	monitor(0) // nine sales are too few to say
	sold(1, 26_000, 24*time.Hour)
	monitor(1)
	if got := tier(shifted); got != "C [ticket_shift]" {
		t.Fatalf("after the ticket shift: %s", got)
	}
	if _, err := st.svc.ClearDowngrade(ctx, tenant, shifted, payments.LowerTicketShift, "now sells furniture; new MCC recorded", "ops:ana"); err != nil {
		t.Fatal(err)
	}
	ck.advance(48 * time.Hour)
	monitor(0) // accepted: the merchant's new normal

	// The daily run does it once a day.
	st.svc.RunPeriodic(ctx, "replica-a")
	st.svc.RunPeriodic(ctx, "replica-a")
	var runs int
	_ = st.pool.QueryRow(ctx, `SELECT count(*) FROM daily_jobs WHERE job = 'merchant-monitoring'`).Scan(&runs)
	if runs != 1 {
		t.Fatalf("%d daily runs", runs)
	}
	reg := metrics.NewRegistry()
	st.svc.RegisterMetrics(reg)
	var b bytes.Buffer
	reg.Write(ctx, &b)
	for _, want := range []string{`goonerspay_merchants_over_dispute_threshold{programme="visa_vamp"} 1`, `goonerspay_dispute_ratio_bps{programme="visa_vamp"}`, `goonerspay_dispute_ratio_bps{programme="card_testing"}`, "goonerspay_risk_downgrades_open 2"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("metrics lack %s", want)
		}
	}
	var actions []string
	rows, _ := st.pool.Query(ctx, `SELECT action FROM ops_audit WHERE target = $1 ORDER BY id`, merchant)
	for rows.Next() {
		var a string
		_ = rows.Scan(&a)
		actions = append(actions, a)
	}
	if want := []string{"merchant.risk_tier_lowered", "merchant.risk_reason_cleared", "merchant.risk_tier_lowered", "merchant.risk_tier_lowered"}; !slices.Equal(actions, want) {
		t.Errorf("audit trail %v", actions)
	}
}
