package e2e

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/exchange"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/pkg/apipix"
)

// pixCharge is a Pix payment waiting for its customer, and its charge's txid.
func (st *stack) pixCharge(merchant string, amount int64) (id, txid string) {
	st.t.Helper()
	_, pi := st.call("POST", "/v1/payment-intents", map[string]any{"merchant_id": merchant, "amount": amount, "payment_method_types": []string{"pix"}}, 201)
	_, conf := st.call("POST", "/v1/payment-intents/"+str(pi["id"])+"/confirm", map[string]any{"payment_method_type": "pix"}, 200)
	return str(pi["id"]), str(conf["next_action"].(map[string]any)["txid"])
}

// charge is the state of a charge at the PSP.
func (st *stack) charge(txid string) string {
	st.t.Helper()
	cob, err := st.pix.GetCob(context.Background(), txid)
	if err != nil {
		st.t.Fatal(err)
	}
	return cob.Status
}

// late are the Pix that arrived after a payment had ended, as cause:status.
func (st *stack) late(id string) string {
	st.t.Helper()
	var out []string
	list, _ := st.intent(id)["late_payments"].([]any)
	for _, p := range list {
		p := p.(map[string]any)
		out = append(out, str(p["cause"])+":"+str(p["status"]))
	}
	return strings.Join(out, " ")
}

// lateReturn is the path of the devolução the platform asks for when a Pix goes back.
func lateReturn(e2e, end string) string {
	return "/sim/devolucao/" + e2e + "/" + strings.ToLower(ids.FromSeed("pxr", []byte(e2e))[4:]) + "/" + end
}

// A canceled Pix charge can no longer be paid. When the bank could not be told, or the customer's
// payment was already under way, the money goes back to the customer by itself.
func TestCanceledPixCharges(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	merchant, account, _ := st.tiered(cnpj("112223330001"), "A")

	id, txid := st.pixCharge(merchant, 5000)
	p := st.intent(id)
	expires, err := time.Parse(time.RFC3339, str(p["next_action"].(map[string]any)["expires_at"]))
	if left := time.Until(expires); err != nil || left < 29*time.Minute || left > 30*time.Minute {
		t.Fatalf("the charge ends in %v (%v)", left, err)
	}
	if _, p := st.call("POST", "/v1/payment-intents/"+id+"/cancel", map[string]any{"reason": "bored"}, 422); p["code"] != "invalid_request" {
		t.Fatalf("an unknown reason: %v", p)
	}
	_, p = st.call("POST", "/v1/payment-intents/"+id+"/cancel", map[string]any{"reason": "abandoned"}, 200)
	if p["status"] != "canceled" || p["cancellation_reason"] != "abandoned" || p["next_action"] != nil || st.charge(txid) != apipix.CobRemovidaUsuario {
		t.Fatalf("canceled: %v; at the PSP %s", p, st.charge(txid))
	}
	if ev := st.delivered()["payment_intent.canceled"]; len(ev) != 1 || ev[0]["id"] != id || ev[0]["reason"] != "abandoned" || ev[0]["status"] != "canceled" {
		t.Fatalf("its webhook: %v", ev)
	}
	if n, err := st.svc.CloseCharges(ctx, time.Now()); n != 0 || err != nil {
		t.Fatalf("a charge that ended is closed again: %d %v", n, err)
	}

	// Its payment was under way when the charge was removed.
	e2e := str(st.pspControl("/sim/pagar/" + txid + "?tarde=true")["endToEndId"])
	if st.late(id) != "canceled:pending" || st.wallet(account) != 0 || st.ledgerBalance(ledger.AccPixInTransit) != 5000 {
		t.Fatalf("a late Pix: %q, wallet %d, in transit %d", st.late(id), st.wallet(account), st.ledgerBalance(ledger.AccPixInTransit))
	}
	st.pspControl(lateReturn(e2e, "liquidar"))
	if st.late(id) != "canceled:returned" || st.ledgerBalance(ledger.AccPixInTransit) != 0 || st.ledgerBalance(ledger.AccSafeguardingReserve) != 0 {
		t.Fatalf("returned: %q, in transit %d", st.late(id), st.ledgerBalance(ledger.AccPixInTransit))
	}
	if ev := st.delivered()["payment_intent.late_payment"]; len(ev) != 1 || ev[0]["id"] != id || num(ev[0]["amount"]) != 5000 || ev[0]["cause"] != "canceled" || ev[0]["end_to_end_id"] != e2e {
		t.Fatalf("its webhook: %v", ev)
	}

	// The bank does not answer: the merchant is not kept waiting, and the charge ends later.
	id, txid = st.pixCharge(merchant, 6000)
	st.pspControl("/sim/parar/PATCH/4")
	if _, p := st.call("POST", "/v1/payment-intents/"+id+"/cancel", nil, 200); p["status"] != "canceled" || p["cancellation_reason"] != nil || st.charge(txid) != apipix.CobAtiva {
		t.Fatalf("canceled without the PSP: %v; there %s", p, st.charge(txid))
	}
	if n, err := st.svc.CloseCharges(ctx, time.Now()); n != 1 || err != nil || st.charge(txid) != apipix.CobRemovidaUsuario {
		t.Fatalf("closed later: %d %v %s", n, err, st.charge(txid))
	}
	if n, err := st.svc.CloseCharges(ctx, time.Now()); n != 0 || err != nil {
		t.Fatalf("closed twice: %d %v", n, err)
	}

	// The same, and the customer pays before the charge is closed.
	id, txid = st.pixCharge(merchant, 7000)
	st.pspControl("/sim/parar/PATCH/4")
	st.call("POST", "/v1/payment-intents/"+id+"/cancel", nil, 200)
	e2e = str(st.pspControl("/sim/pagar/" + txid)["endToEndId"])
	if n, err := st.svc.CloseCharges(ctx, time.Now()); n != 1 || err != nil || st.intent(id)["status"] != "canceled" {
		t.Fatalf("closed after it was paid: %d %v %v", n, err, st.intent(id)["status"])
	}
	st.pspControl(lateReturn(e2e, "liquidar"))
	if st.late(id) != "canceled:returned" || st.wallet(account) != 0 {
		t.Fatalf("paid after the cancellation: %q, wallet %d", st.late(id), st.wallet(account))
	}

	// The customer had paid, and the notification was lost: that is a sale, not a cancellation.
	id, txid = st.pixCharge(merchant, 8000)
	st.pspControl("/sim/pagar/" + txid + "?webhook=false")
	if _, p := st.call("POST", "/v1/payment-intents/"+id+"/cancel", nil, 409); p["code"] != "already_paid" {
		t.Fatalf("canceling what was paid: %v", p)
	}
	if p := st.intent(id); p["status"] != "captured" || num(p["amount_captured"]) != 8000 || p["receipt"] == nil || st.wallet(account) == 0 {
		t.Fatalf("the sale: %v, wallet %d", p, st.wallet(account))
	}
	st.verify("canceled pix charges")
}

// A charge nobody pays ends with its time; one that was paid at the last moment is a sale.
func TestPixChargesExpire(t *testing.T) {
	ck := &clock{}
	st := newStack(t, func(c *payments.Config) { c.Now = ck.now })
	ctx := context.Background()
	merchant, account, _ := st.tiered(cnpj("112223330001"), "A")
	unpaid, txid := st.pixCharge(merchant, 5000)
	paid, paidTx := st.pixCharge(merchant, 6000)
	st.pspControl("/sim/pagar/" + paidTx + "?webhook=false")
	if n, err := st.svc.CloseCharges(ctx, ck.now()); n != 0 || err != nil {
		t.Fatalf("closed before their time: %d %v", n, err)
	}

	ck.advance(31 * time.Minute)
	st.pspControl("/sim/parar/PATCH/8")
	if n, err := st.svc.CloseCharges(ctx, ck.now()); n != 0 || err == nil || st.intent(unpaid)["status"] != "requires_action" {
		t.Fatalf("closed without the PSP: %d %v", n, err) // nobody knows whether they were paid
	}
	st.exec(`UPDATE payment_intents SET pix_expires_at = now() - interval '11 minutes' WHERE id = $1`, unpaid)
	if m := st.metric("goonerspay_pix_charges_overdue"); !strings.HasSuffix(m, " 1") {
		t.Fatalf("its alarm: %q", m)
	}
	if n, err := st.svc.CloseCharges(ctx, ck.now()); n != 2 || err != nil {
		t.Fatalf("closed: %d %v", n, err)
	}
	if p := st.intent(unpaid); p["status"] != "canceled" || p["cancellation_reason"] != "expired" || st.charge(txid) != apipix.CobRemovidaUsuario {
		t.Fatalf("nobody paid: %v", p)
	}
	if p := st.intent(paid); p["status"] != "captured" || st.wallet(account) == 0 {
		t.Fatalf("paid at the last moment: %v, wallet %d", p, st.wallet(account))
	}
	evs := st.delivered()
	if ev := evs["payment_intent.canceled"]; len(ev) != 1 || ev[0]["id"] != unpaid || ev[0]["reason"] != "expired" {
		t.Fatalf("webhooks: %v", evs)
	}
	st.verify("expired pix charges")
}

// The jobs that run every minute do all of this by themselves, and look back over the days the
// platform was down for.
func TestPixJobs(t *testing.T) {
	ck := &clock{}
	st := newStack(t, func(c *payments.Config) { c.Now = ck.now })
	ctx := context.Background()
	merchant, account, _ := st.tiered(cnpj("112223330001"), "A")
	unpaid, _ := st.pixCharge(merchant, 1000)
	sold, soldTx := st.pixCharge(merchant, 2000)
	st.pspControl("/sim/pagar/" + soldTx + "?webhook=false")
	st.pspControl("/sim/pagar/" + soldTx + "?webhook=false&tarde=true")
	taken, e2e := st.paidPix(map[string]any{"merchant_id": merchant, "amount": 3000})
	st.pspControl("/sim/med/" + e2e + "?webhook=false")

	// The answer to the charge's creation is lost, and lost again: the charge is there all the same.
	st.pspControl("/sim/perder/PUT/1")
	_, twice := st.pixCharge(merchant, 4000)
	if st.charge(twice) != apipix.CobAtiva {
		t.Fatal("no charge at the PSP")
	}

	y, m, d := time.Now().In(payments.BRT).Date()
	noon := time.Date(y, m, d+3, 12, 0, 0, 0, payments.BRT)
	ck.offset.Store(int64(time.Until(noon)))
	st.exec(`INSERT INTO pix_cursor (read_to) VALUES (now() - interval '1 minute')`)
	st.svc.RunPeriodic(ctx, "replica-a")
	if u, s, m := st.intent(unpaid), st.intent(sold), st.intent(taken); u["cancellation_reason"] != "expired" || s["status"] != "captured" || m["status"] != "refunded" || st.late(sold) != "paid_twice:pending" {
		t.Fatalf("unpaid %v, sold %v (late %q), taken back %v", u["status"], s["status"], st.late(sold), m["status"])
	}
	var days string
	if err := st.pool.QueryRow(ctx, `SELECT string_agg(source, ' ' ORDER BY source) FROM recon_runs WHERE tenant_id = $1 AND kind = 'pix_daily'`, tenant).Scan(&days); err != nil {
		t.Fatal(err)
	}
	if want := time.Date(y, m, d, 0, 0, 0, 0, payments.BRT).Format("2006-01-02") + " " + time.Date(y, m, d+1, 0, 0, 0, 0, payments.BRT).Format("2006-01-02") + " " + time.Date(y, m, d+2, 0, 0, 0, 0, payments.BRT).Format("2006-01-02"); days != want {
		t.Fatalf("days reconciled: %s, want %s", days, want)
	}
	again := str(st.intent(sold)["late_payments"].([]any)[0].(map[string]any)["end_to_end_id"]) // either one: both came in the same second
	st.pspControl(lateReturn(again, "liquidar") + "?webhook=false")
	st.exec(`UPDATE pix_returns SET updated_at = now() - interval '2 minutes'`)
	st.svc.RunPeriodic(ctx, "replica-a")
	if st.late(sold) != "paid_twice:returned" || st.wallet(account) != 2000 { // this plan charges nothing for a Pix
		t.Fatalf("late %q, wallet %d", st.late(sold), st.wallet(account))
	}
	st.verifyLedger("the pix jobs")
}

// A second Pix for a sale already paid goes back to the customer, whatever happens on the way; if
// it cannot, its money waits in suspense for an operator.
func TestPixPaidTwice(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	merchant, account, _ := st.tiered(cnpj("112223330001"), "A")
	id, txid := st.pixCharge(merchant, 5000)
	st.pspControl("/sim/pagar/" + txid)
	sale := st.wallet(account)
	again := func() string { return str(st.pspControl("/sim/pagar/" + txid + "?tarde=true")["endToEndId"]) }

	// The bank carries the return out, but its answer is lost: it is found there, not made again.
	st.pspControl("/sim/perder/PUT/4")
	e2e := again()
	if st.late(id) != "paid_twice:pending" || st.wallet(account) != sale {
		t.Fatalf("a second Pix: %q, wallet %d → %d", st.late(id), sale, st.wallet(account))
	}
	st.exec(`UPDATE pix_returns SET updated_at = now() - interval '2 minutes', created_at = now() - interval '31 minutes'`)
	if m := st.metric("goonerspay_pix_returns_unanswered"); !strings.HasSuffix(m, " 1") {
		t.Fatalf("its alarm: %q", m)
	}
	if n, err := st.svc.ResumePixReturns(ctx); n != 0 || err != nil { // on its way
		t.Fatalf("resumed: %d %v", n, err)
	}
	if p, err := st.pix.GetPix(ctx, e2e); err != nil || len(p.Devolucoes) != 1 {
		t.Fatalf("returned %d times (%v)", len(p.Devolucoes), err)
	}
	st.pspControl(lateReturn(e2e, "liquidar") + "?webhook=false")
	st.exec(`UPDATE pix_returns SET updated_at = now() - interval '2 minutes'`)
	if n, err := st.svc.ResumePixReturns(ctx); n != 1 || err != nil || st.late(id) != "paid_twice:returned" {
		t.Fatalf("ended: %d %v %q", n, err, st.late(id))
	}

	// The bank is down when the money should go back.
	st.pspControl("/sim/parar/PUT/4")
	e2e = again()
	if p, _ := st.pix.GetPix(ctx, e2e); len(p.Devolucoes) != 0 {
		t.Fatal("returned by a PSP that was down")
	}
	st.exec(`UPDATE pix_returns SET updated_at = now() - interval '2 minutes'`)
	if n, err := st.svc.ResumePixReturns(ctx); n != 0 || err != nil {
		t.Fatalf("resumed: %d %v", n, err)
	}
	// The customer's account is closed: nobody can be paid back.
	st.pspControl(lateReturn(e2e, "recusar"))
	if st.late(id) != "paid_twice:returned paid_twice:failed" || st.ledgerBalance(ledger.AccReconSuspense) != 5000 || st.ledgerBalance(ledger.AccPixInTransit) != 0 {
		t.Fatalf("not returned: %q, suspense %d, in transit %d", st.late(id), st.ledgerBalance(ledger.AccReconSuspense), st.ledgerBalance(ledger.AccPixInTransit))
	}
	ex, err := st.svc.OpenExceptions(ctx, tenant)
	if err != nil || len(ex) != 1 || ex[0]["kind"] != "pix_not_returned" || ex[0]["reference"] != id || !strings.Contains(str(ex[0]["detail"]), e2e) {
		t.Fatalf("exceptions: %v %v", ex, err)
	}
	st.verifyLedger("a Pix that could not be returned")
	if err := st.svc.AllocateSuspense(ctx, tenant, 5000, ledger.MerchantWallet(merchant), "the customer took a second one", "ops:ana"); err != nil {
		t.Fatal(err)
	}
	if st.wallet(account) != sale+5000 || num(st.intent(id)["amount_captured"]) != 5000 || st.intent(id)["status"] != "captured" {
		t.Fatalf("allocated: wallet %d → %d, payment %v", sale, st.wallet(account), st.intent(id))
	}
	if evs := st.delivered(); len(evs["payment_intent.late_payment"]) != 2 || len(evs["payment_intent.captured"]) != 1 {
		t.Fatalf("webhooks: %v", evs)
	}
	st.verify("pix paid twice")
}

// The PSP's list of received Pix tells about those whose notification never came, within a
// minute; the reconciliation of the day finds nothing left to do.
func TestLostPixNotifications(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	merchant, account, _ := st.tiered(cnpj("112223330001"), "A")
	sold, soldTx := st.pixCharge(merchant, 5000)
	ended, endedTx := st.pixCharge(merchant, 6000)
	st.call("POST", "/v1/payment-intents/"+ended+"/cancel", nil, 200)
	st.pspControl("/sim/pagar/" + soldTx + "?webhook=false")
	st.pspControl("/sim/pagar/" + endedTx + "?webhook=false&tarde=true")

	if n, err := st.svc.FindLostPix(ctx, time.Now()); n != 0 || err != nil { // their notifications may be on the way
		t.Fatalf("too early: %d %v", n, err)
	}
	soon := time.Now().Add(20 * time.Second)
	st.pspControl("/sim/parar/GET/4")
	if n, err := st.svc.FindLostPix(ctx, soon); n != 0 || err == nil {
		t.Fatalf("while the PSP is down: %d %v", n, err)
	}
	if n, err := st.svc.FindLostPix(ctx, soon); n != 2 || err != nil {
		t.Fatalf("found: %d %v", n, err)
	}
	if n, err := st.svc.FindLostPix(ctx, soon.Add(time.Minute)); n != 0 || err != nil {
		t.Fatalf("found again: %d %v", n, err)
	}
	if st.intent(sold)["status"] != "captured" || st.late(ended) != "canceled:pending" || st.wallet(account) == 0 {
		t.Fatalf("sale %v, late %q, wallet %d", st.intent(sold)["status"], st.late(ended), st.wallet(account))
	}
	// The platform was down for two days: it catches up with the last one, in steps.
	st.exec(`UPDATE pix_cursor SET read_to = now() - interval '2 days'`)
	third, thirdTx := st.pixCharge(merchant, 7000)
	st.pspControl("/sim/pagar/" + thirdTx + "?webhook=false")
	if n, err := st.svc.FindLostPix(ctx, soon.Add(time.Minute)); n != 1 || err != nil || st.intent(third)["status"] != "captured" {
		t.Fatalf("after an outage: %d %v", n, err)
	}

	run, err := st.svc.ReconcilePix(ctx, tenant, time.Now())
	if err != nil || run.Status != "balanced" || run.Summary["healed"] != 0 || run.Summary["returned"] != 1 || run.Summary["returned_total"] != int64(6000) || run.Summary["psp_total"] != int64(18000) {
		t.Fatalf("reconciliation: %+v %v", run, err)
	}
	// Paid just before midnight and booked after it: the next day's list does not have it, the PSP does.
	st.exec(`UPDATE journals SET posted_at = posted_at + interval '1 day' WHERE type = 'pix_received' AND reference = $1`, sold)
	if run, err := st.svc.ReconcilePix(ctx, tenant, time.Now().AddDate(0, 0, 1)); err != nil || run.Status != "balanced" {
		t.Fatalf("across midnight: %+v %v", run, err)
	}
	// Nobody at the PSP has heard of this one.
	st.exec(`UPDATE journals SET idempotency_key = 'pix:E9999999920261222000000000000000' WHERE type = 'pix_received' AND reference = $1`, sold)
	if run, err := st.svc.ReconcilePix(ctx, tenant, time.Now().AddDate(0, 0, 1)); err != nil || len(run.Exceptions) != 1 || run.Exceptions[0].Kind != "not_at_psp" || run.Exceptions[0].Reference != sold {
		t.Fatalf("a credit the PSP does not know: %+v %v", run, err)
	}
}

// A bank takes a Pix back weeks after it was paid. When that notification is lost, the daily look
// at every Pix with a return finds it; a return made at the PSP by hand goes to operations.
func TestLostPixReturns(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	merchant, account, _ := st.tiered(cnpj("112223330001"), "A")
	taken, takenE2E := st.paidPix(map[string]any{"merchant_id": merchant, "amount": 5000})
	manual, manualE2E := st.paidPix(map[string]any{"merchant_id": merchant, "amount": 3000})
	refunded, refundedE2E := st.paidPix(map[string]any{"merchant_id": merchant, "amount": 2000})
	_, r := st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": refunded}, 201)
	st.pspControl(devolucao(refundedE2E, r, "liquidar") + "?webhook=false")
	st.pspControl("/sim/med/" + takenE2E + "?webhook=false")
	if _, err := st.pix.Devolver(ctx, manualE2E, "balcao1", apipix.DevolucaoRequest{Valor: "10.00", Natureza: apipix.NaturezaOriginal}); err != nil {
		t.Fatal(err)
	}
	st.pspControl("/sim/devolucao/" + manualE2E + "/balcao1/liquidar")
	before := st.wallet(account)

	if n, err := st.svc.FindLostReturns(ctx, time.Now().Add(time.Minute)); n != 3 || err != nil {
		t.Fatalf("found: %d %v", n, err)
	}
	if st.intent(taken)["status"] != "refunded" || st.wallet(account) != before-5000 {
		t.Fatalf("taken back: %v, wallet %d → %d", st.intent(taken)["status"], before, st.wallet(account))
	}
	if _, r := st.call("GET", "/v1/refunds/"+str(r["id"]), nil, 200); r["status"] != "succeeded" {
		t.Fatalf("the refund: %v", r)
	}
	ex, err := st.svc.OpenExceptions(ctx, tenant)
	if err != nil || len(ex) != 1 || ex[0]["kind"] != "unmatched_refund" || ex[0]["reference"] != manual || !strings.Contains(str(ex[0]["detail"]), "balcao1") || st.ledgerBalance(ledger.AccReconSuspense) != -1000 {
		t.Fatalf("made by hand: %v %v, suspense %d", ex, err, st.ledgerBalance(ledger.AccReconSuspense))
	}
	st.verifyLedger("lost pix returns")

	// Settled by an operator, it is not raised again.
	reserve := st.ledgerBalance(ledger.AccSafeguardingReserve)
	if err := st.svc.AllocateSuspense(ctx, tenant, -1000, ledger.MerchantWallet(merchant), "the merchant asked the bank for it", "ops:ana"); err != nil {
		t.Fatal(err)
	}
	if err := st.svc.ResolveException(ctx, tenant, ex[0]["id"].(int64), "charged to the merchant", "ops:ana"); err != nil {
		t.Fatal(err)
	}
	if st.wallet(account) != before-6000 || st.ledgerBalance(ledger.AccReconSuspense) != 0 || st.ledgerBalance(ledger.AccSafeguardingReserve) != reserve-1000 {
		t.Fatalf("charged: wallet %d → %d, suspense %d, reserve %d → %d", before, st.wallet(account), st.ledgerBalance(ledger.AccReconSuspense), reserve, st.ledgerBalance(ledger.AccSafeguardingReserve))
	}
	if n, err := st.svc.FindLostReturns(ctx, time.Now().Add(time.Minute)); n != 0 || err != nil {
		t.Fatalf("found again: %d %v", n, err)
	}
	if ex, _ := st.svc.OpenExceptions(ctx, tenant); len(ex) != 0 {
		t.Fatalf("raised again: %v", ex)
	}
	st.verifyLedger("a return made by hand")
}

// A crypto payment that was canceled no longer takes coins at the quoted price: what still
// arrives waits for operations, like coins sent after the quote's end.
func TestCanceledCryptoCharge(t *testing.T) {
	venue := exchange.NewMemory("simex")
	st := newStack(t, func(d *payments.Deps) { d.Exchanges = &exchange.Router{Venues: []exchange.Exchange{venue}} })
	ctx := context.Background()
	merchant, account, _ := st.tiered(cnpj("112223330001"), "A")
	charge := func() (string, map[string]any) {
		_, pi := st.call("POST", "/v1/payment-intents", map[string]any{"merchant_id": merchant, "amount": 10000, "channel": "crypto"}, 201)
		_, conf := st.call("POST", "/v1/payment-intents/"+str(pi["id"])+"/confirm", map[string]any{"payment_method_type": "crypto", "asset": "USDT", "network": "tron"}, 200)
		return str(pi["id"]), conf["next_action"].(map[string]any)
	}
	id, _ := charge()
	other, _ := charge() // keeps the platform looking for deposits
	st.call("POST", "/v1/payment-intents/"+id+"/cancel", map[string]any{"reason": "requested_by_customer"}, 200)
	var network, address, memo, status string
	var units int64
	read := func() {
		t.Helper()
		if err := st.pool.QueryRow(ctx, `SELECT network, address, memo, units, status FROM crypto_charges WHERE payment_intent_id = $1`, id).Scan(&network, &address, &memo, &units, &status); err != nil {
			t.Fatal(err)
		}
	}
	read()
	if status != "expired" {
		t.Fatalf("the quote of a canceled payment is %s", status)
	}
	venue.SimulateDeposit("USDT", network, address, memo, units)
	if n, err := st.svc.PollCryptoDeposits(ctx); n != 0 || err != nil {
		t.Fatalf("settled: %d %v", n, err)
	}
	read()
	if status != "late" || st.intent(id)["status"] != "canceled" || st.wallet(account) != 0 || st.intent(other)["status"] != "requires_action" {
		t.Fatalf("coins after the cancellation: %s, payment %v, wallet %d", status, st.intent(id)["status"], st.wallet(account))
	}
	st.verify("a canceled crypto charge")
}
