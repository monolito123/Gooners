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

	"github.com/monolito123/Gooners/payments/platform/internal/authswitch"
	"github.com/monolito123/Gooners/payments/platform/internal/carddata"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/metrics"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/internal/receipts"
	"github.com/monolito123/Gooners/payments/platform/internal/transparency"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// Money that goes back to a customer, and money interrupted on its way (docs/02 §4.5 and §4.6,
// runbook §4.17). Whatever stops halfway, the customer is charged for a sale or not at all, is
// refunded once or not at all, and the merchant's wallet and statement say the same.

const visaPAN = "4111111111111111"

func (st *stack) exec(sql string, args ...any) {
	st.t.Helper()
	if _, err := st.pool.Exec(context.Background(), sql, args...); err != nil {
		st.t.Fatal(err)
	}
}

// interruptions makes the database refuse one kind of write, as if the process had stopped
// right before it. The function it returns lets it through again.
func (st *stack) interruptions(event, table, when string) (end func()) {
	st.t.Helper()
	st.exec(`CREATE OR REPLACE FUNCTION stop() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'stopped'; END $$`)
	st.exec(`CREATE TRIGGER stop BEFORE ` + event + ` ON ` + table + ` FOR EACH ROW ` + when + ` EXECUTE FUNCTION stop()`)
	return func() { st.t.Helper(); st.exec(`DROP TRIGGER stop ON ` + table) }
}

// leftLongAgo makes everything halfway look as if nothing had touched it for minutes.
func (st *stack) leftLongAgo() {
	st.t.Helper()
	st.exec(`UPDATE payment_intents SET updated_at = now() - interval '3 minutes' WHERE status = 'processing'`)
	st.exec(`UPDATE authorizations SET updated_at = now() - interval '3 minutes' WHERE status IN ('received', 'sent')`)
	st.exec(`UPDATE refunds SET updated_at = now() - interval '3 minutes' WHERE status = 'pending'`)
}

func (st *stack) intent(id string) map[string]any {
	st.t.Helper()
	_, p := st.call("GET", "/v1/payment-intents/"+id, nil, 200)
	return p
}

func (st *stack) wallet(account string) int64 { return num(st.balance(account)["available"]) }

// asked counts the authorizations the card network was sent, refunds included.
func (st *stack) asked() int {
	return len(st.sim.ReceivedMTI("0100")) + len(st.sim.ReceivedMTI("0200"))
}

func (st *stack) reversals() int { return len(st.sim.ReceivedMTI("0400")) }

// authorization is the state of a payment's authorization of a kind.
func (st *stack) authorization(pi, kind string) (status string) {
	st.t.Helper()
	if err := st.pool.QueryRow(context.Background(), `SELECT status FROM authorizations WHERE payment_intent_id = $1 AND kind = $2 ORDER BY created_at DESC LIMIT 1`, pi, kind).Scan(&status); err != nil {
		st.t.Fatal(err)
	}
	return status
}

// delivered hands the waiting webhooks to the partner and returns their data by type.
func (st *stack) delivered() map[string][]map[string]any {
	st.t.Helper()
	out := map[string][]map[string]any{}
	n, err := st.dispatch.Once(context.Background())
	if err != nil {
		st.t.Fatal(err)
	}
	for range n {
		var ev struct {
			Type string         `json:"type"`
			Data map[string]any `json:"data"`
		}
		_ = json.Unmarshal((<-st.hooks).body, &ev)
		out[ev.Type] = append(out[ev.Type], ev.Data)
	}
	return out
}

func (st *stack) metric(name string) string {
	st.t.Helper()
	reg := metrics.NewRegistry()
	st.svc.RegisterMetrics(reg)
	var b bytes.Buffer
	reg.Write(context.Background(), &b)
	for _, line := range strings.Split(b.String(), "\n") {
		if strings.HasPrefix(line, name) {
			return line
		}
	}
	return ""
}

// paidPix takes a Pix payment and returns its intent and end-to-end ID.
func (st *stack) paidPix(body map[string]any) (string, string) {
	st.t.Helper()
	body["payment_method_types"] = []string{"pix"}
	_, pi := st.call("POST", "/v1/payment-intents", body, 201)
	id := str(pi["id"])
	_, conf := st.call("POST", "/v1/payment-intents/"+id+"/confirm", map[string]any{"payment_method_type": "pix"}, 200)
	st.pspControl("/sim/pagar/" + str(conf["next_action"].(map[string]any)["txid"]))
	return id, str(st.intent(id)["latest_attempt"].(map[string]any)["end_to_end_id"])
}

// devolucao is the path of a refund's devolução at the simulated PSP.
func devolucao(e2e string, refund map[string]any, end string) string {
	return "/sim/devolucao/" + e2e + "/" + strings.ToLower(str(refund["id"])[3:]) + "/" + end
}

// A card sale is canceled on the day it was made, in Brasília's time. Later the network has
// cleared it, so it is refunded.
func TestCancelOnlyOnTheDayOfTheSale(t *testing.T) {
	ck := &clock{}
	st := newStack(t, func(c *payments.Config) { c.Now = ck.now })
	y, m, d := time.Now().In(payments.BRT).Date()
	ck.offset.Store(int64(time.Until(time.Date(y, m, d, 23, 30, 0, 0, payments.BRT))))
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "A")
	same, _ := st.settled(merchant, terminal, 3000)
	late, _ := st.settled(merchant, terminal, 5000)
	st.settled(merchant, terminal, 20000)

	_, p := st.call("POST", "/v1/payment-intents/"+same+"/cancel", nil, 200)
	if p["status"] != "canceled" || st.reversals() != 1 {
		t.Fatalf("canceled on its day: %v, %d reversals", p["status"], st.reversals())
	}
	ck.advance(time.Hour) // half past midnight
	before := st.wallet(account)
	_, p = st.call("POST", "/v1/payment-intents/"+late+"/cancel", nil, 409)
	if p["code"] != "cancel_window_closed" || st.wallet(account) != before || st.reversals() != 1 || st.intent(late)["status"] != "captured" {
		t.Fatalf("canceled a day later: %v, wallet %d → %d, %d reversals", p, before, st.wallet(account), st.reversals())
	}
	_, r := st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": late, "reason": "requested_by_customer", "metadata": map[string]string{"pedido": "77"}}, 201)
	if r["status"] != "succeeded" || num(r["amount"]) != 5000 || r["reason"] != "requested_by_customer" || r["metadata"].(map[string]any)["pedido"] != "77" || st.wallet(account) != before-5000 {
		t.Fatalf("refunded instead: %v, wallet %d → %d", r, before, st.wallet(account))
	}
	st.verify("cancel window")
}

// outage is a signer that can be down.
type outage struct {
	nostr.Author
	down atomic.Bool
}

func (o *outage) SignEvent(e *nostr.Event, aux *[32]byte) error {
	if o.down.Load() {
		return errors.New("the signer is down")
	}
	return o.Author.SignEvent(e, aux)
}

// A day in which everything happens to a merchant's sales. The statement lists each sale and each
// change once, and its net is what the wallet holds.
func TestStatementCountsEveryChangeOnce(t *testing.T) {
	signer := &outage{}
	ck := &clock{}
	st := newStack(t, func(c *payments.Config) { c.Now = ck.now }, func(d *payments.Deps) {
		signer.Author = d.Receipts.Author
		d.Receipts = &receipts.Issuer{Author: signer, ClaimBase: d.Receipts.ClaimBase}
	})
	ctx := context.Background()
	y, m, d := time.Now().In(payments.BRT).Date()
	ck.offset.Store(int64(time.Until(time.Date(y, m, d, 12, 0, 0, 0, payments.BRT))))
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "A")
	var advanceFees int64
	sale := func(amount int64) string {
		id, s := st.settled(merchant, terminal, amount)
		advanceFees += num(s["advance_fee"])
		return id
	}

	sale(12990)
	canceled, _ := st.settled(merchant, terminal, 3000) // its advance fee is given back
	st.call("POST", "/v1/payment-intents/"+canceled+"/cancel", nil, 200)
	_, e2e := st.paidPix(map[string]any{"merchant_id": merchant, "amount": 2000})
	st.pspControl("/sim/med/" + e2e)
	refunded := sale(5000)
	st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": refunded, "amount": 1000}, 201)
	dispute := func(event, pi, id string, amount int64) {
		t.Helper()
		if _, err := st.svc.ApplyDisputeNotice(ctx, tenant, payments.DisputeNotice{Event: event, Scheme: "visa", NetworkCaseID: id, ReasonCode: "13.1", Category: "consumer_dispute",
			Amount: amount, PaymentIntentID: pi, EvidenceDueAt: ck.now().Add(20 * 24 * time.Hour), Source: "test:" + event}); err != nil {
			t.Fatal(err)
		}
	}
	won, lost := sale(6000), sale(4000)
	dispute(payments.NoticeOpened, won, "W-1", 6000)
	_, open := st.call("GET", "/v1/disputes?merchant_id="+merchant, nil, 200)
	st.call("POST", "/v1/disputes/"+str(open["data"].([]any)[0].(map[string]any)["id"])+"/evidence", map[string]any{"explanation": "entregue", "submit": true}, 200)
	dispute(payments.NoticeWon, won, "W-1", 0)
	dispute(payments.NoticeOpened, lost, "L-1", 4000)

	// A sale whose receipt could not be signed yet, and money of it that went back.
	signer.down.Store(true)
	late, s := st.settled(merchant, terminal, 7000)
	lateFee := num(s["advance_fee"])
	if st.intent(late)["receipt"] != nil {
		t.Fatal("a receipt without a signer")
	}
	st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": late, "amount": 700}, 201)
	ck.advance(2 * time.Minute)
	if n, err := st.svc.IssueMissingReceipts(ctx); err == nil || n != 0 {
		t.Fatalf("receipts signed by a signer that is down: %d %v", n, err)
	}
	signer.down.Store(false)

	// The screen's day: a canceled sale was never one.
	_, sum := st.call("GET", "/v1/merchants/"+merchant+"/summary", nil, 200)
	if num(sum["sales"]) != 6 || num(sum["gross"]) != 12990+2000+5000+6000+4000+7000 || num(sum["refunded"]) != 2000+1000+700 {
		t.Fatalf("the day at a glance: %v sales, gross %v, refunded %v", sum["sales"], sum["gross"], sum["refunded"])
	}

	statement := func(day time.Time) (map[string]any, transparency.Statement) {
		t.Helper()
		root, err := st.svc.CloseDay(ctx, day)
		if err != nil {
			t.Fatal(err)
		}
		_, list := st.call("GET", "/v1/settlements?merchant_id="+merchant, nil, 200)
		for _, x := range list["data"].([]any) {
			set := x.(map[string]any)
			if set["date"] != root.Date {
				continue
			}
			_, raw := st.call("GET", "/v1/settlements/"+str(set["id"])+"/statement", nil, 200)
			var out transparency.Statement
			if err := json.Unmarshal([]byte(str(raw["content"])), &struct {
				Lines       *[]transparency.Line       `json:"lines"`
				Adjustments *[]transparency.Adjustment `json:"adjustments"`
			}{&out.Lines, &out.Adjustments}); err != nil {
				t.Fatal(err)
			}
			return set, out
		}
		return nil, transparency.Statement{}
	}
	set, signed := statement(ck.now())
	if num(set["transaction_count"]) != 6 || num(set["gross"]) != 12990+3000+2000+5000+6000+4000 || num(set["refunds"]) != 3000+2000+1000 || num(set["chargebacks"]) != 4000 {
		t.Fatalf("the day's statement: %v", set)
	}
	got := map[string]int64{}
	for _, a := range signed.Adjustments {
		got[a.Type] += a.Amount
	}
	if len(signed.Adjustments) != 6 || got["reversal"] != 3000 || got["med_return"] != 2000 || got["refund"] != 1000 || got["chargeback"] != 10000 || got["chargeback_reversed"] != 6000 {
		t.Fatalf("its adjustments: %+v", signed.Adjustments)
	}
	if l := signed.Lines[1]; l.Settles != transparency.Canceled || l.Fee != 0 || l.Amount != 3000 {
		t.Fatalf("the canceled sale's line: %+v", l)
	}

	// The next day's lists what was not ready, once: the late sale and its refund, and nothing again.
	if n, err := st.svc.IssueMissingReceipts(ctx); err != nil || n != 1 {
		t.Fatalf("missing receipts: %d %v", n, err)
	}
	if n, err := st.svc.IssueMissingReceipts(ctx); err != nil || n != 0 {
		t.Fatalf("a receipt signed twice: %d %v", n, err)
	}
	receipt := st.intent(late)["receipt"].(map[string]any)
	dispute(payments.NoticeLost, lost, "L-1", 0)
	next, second := statement(ck.now().Add(24 * time.Hour))
	if num(next["transaction_count"]) != 1 || num(next["gross"]) != 7000 || num(next["refunds"]) != 700 || num(next["chargebacks"]) != 0 ||
		second.Lines[0].ReceiptEventID != receipt["nostr_event_id"] || len(second.Adjustments) != 1 || second.Adjustments[0].Date != ck.now().In(payments.BRT).Format("2006-01-02") {
		t.Fatalf("the next day's statement: %v %+v", next, second)
	}
	if third, _ := statement(ck.now().Add(48 * time.Hour)); third != nil {
		t.Fatalf("a day without changes has a statement: %v", third)
	}

	// The customers' notes and the statements list the same changes.
	st.sendNostr()
	var notes, listed []string
	for _, id := range st.receipted() {
		_, r := st.call("GET", "/v1/payment-intents/"+id+"/receipt", nil, 200)
		for _, x := range r["adjustments"].([]any) {
			var n adjustmentNote
			if err := json.Unmarshal([]byte(str(x.(map[string]any)["content"])), &n); err != nil {
				t.Fatal(err)
			}
			at, _ := time.Parse(time.RFC3339, n.ProcessedAt)
			notes = append(notes, fmt.Sprintln(r["receipt"].(map[string]any)["id"], n.Type, n.Amount.Value, at.In(payments.BRT).Format("2006-01-02")))
		}
	}
	for _, a := range append(signed.Adjustments, second.Adjustments...) {
		listed = append(listed, fmt.Sprintln(a.ReceiptEventID, a.Type, a.Amount, a.Date))
	}
	slices.Sort(notes)
	slices.Sort(listed)
	if len(notes) != 7 || !slices.Equal(notes, listed) {
		t.Fatalf("the customers' notes:\n%v\nthe statements:\n%v", notes, listed)
	}

	// What the statements say the merchant keeps is what the account holds, less the price of being
	// paid at once.
	b := st.balance(account)
	if net, holds := num(set["net"])+num(next["net"])-advanceFees-lateFee, num(b["available"])+num(b["pending"])+num(b["held"])+num(b["reserved"]); net != holds {
		t.Fatalf("the statements' net is %d and the account holds %d: %v", net, holds, b)
	}
	st.verify("statements")
}

// A refund takes the merchant's money first: without it nothing is sent to the network, so no
// customer is ever paid from an empty wallet.
func TestRefundWithoutBalance(t *testing.T) {
	st := newStack(t)
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "A")
	_, other, _ := st.tiered(cnpj("223334440001"), "A")
	card, _ := st.settled(merchant, terminal, 5000)
	pix, _ := st.paidPix(map[string]any{"merchant_id": merchant, "amount": 5000})
	st.call("POST", "/v1/transfers", map[string]any{"from_account": account, "to_account": other, "amount": st.wallet(account), "description": "bônus"}, 201)
	asked := st.asked()
	for _, id := range []string{card, pix} {
		for range 2 {
			_, p := st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": id, "amount": 5000}, 422)
			if p["code"] != "insufficient_funds" {
				t.Fatalf("a refund with an empty wallet: %v", p)
			}
		}
		if p := st.intent(id); p["status"] != "captured" || num(p["amount_refunded"]) != 0 {
			t.Fatalf("the payment after it: %v", p)
		}
	}
	var refunds int
	_ = st.pool.QueryRow(context.Background(), `SELECT count(*) FROM refunds`).Scan(&refunds)
	if st.asked() != asked || refunds != 0 {
		t.Fatalf("%d messages sent, %d refunds written down", st.asked()-asked, refunds)
	}
	for _, bad := range []map[string]any{{"amount": 0}, {"amount": -1}, {"amount": 5001}, {"amount": 100, "reason": "because"}} {
		bad["payment_intent_id"] = card
		st.call("POST", "/v1/refunds", bad, 422)
	}
	st.verify("refunds without balance")
}

// A chargeback returns the money to the cardholder by itself; a refund on top would pay twice.
func TestRefundAfterChargeback(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "A")
	st.settled(merchant, terminal, 50000)
	pi, _ := st.settled(merchant, terminal, 5000)
	d, err := st.svc.ApplyDisputeNotice(ctx, tenant, payments.DisputeNotice{Event: payments.NoticeOpened, Scheme: "visa", NetworkCaseID: "C-1", ReasonCode: "10.4", Category: "fraud",
		Amount: 3000, PaymentIntentID: pi, EvidenceDueAt: time.Now().Add(100 * time.Hour), Source: "t"})
	if err != nil {
		t.Fatal(err)
	}
	asked, before := st.asked(), st.wallet(account)
	st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": pi, "amount": 1000}, 409) // open: wait for its end
	st.call("POST", "/v1/payment-intents/"+pi+"/cancel", nil, 409)
	if _, err := st.svc.AcceptDispute(ctx, tenant, d.ID); err != nil {
		t.Fatal(err)
	}
	st.call("POST", "/v1/payment-intents/"+pi+"/cancel", nil, 409)
	st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": pi, "amount": 2001}, 422) // 3000 of the 5000 are gone
	if st.asked() != asked || st.reversals() != 0 || st.wallet(account) != before {
		t.Fatalf("money moved for a charged back sale: wallet %d → %d", before, st.wallet(account))
	}
	if _, r := st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": pi}, 201); num(r["amount"]) != 2000 || r["status"] != "succeeded" {
		t.Fatalf("the rest of the sale: %v", r)
	}
	_, p := st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": pi}, 409)
	if !strings.Contains(str(p["detail"]), "chargeback") {
		t.Fatalf("nothing is left: %v", p)
	}
	st.verify("refund after a chargeback")
}

// Whatever happens to a card refund on its way, the customer is paid once, or not at all with the
// money back in the wallet.
func TestCardRefundsArePaidOnce(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "A")
	st.settled(merchant, terminal, 50000)

	// Five at once, of a sale that has room for three.
	pi, _ := st.settled(merchant, terminal, 3000)
	asked, before := st.asked(), st.wallet(account)
	var wg sync.WaitGroup
	var paid, refused atomic.Int64
	for range 5 {
		wg.Go(func() {
			switch code, _ := st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": pi, "amount": 1000}, 0); code {
			case 201:
				paid.Add(1)
			case 422, 409:
				refused.Add(1)
			}
		})
	}
	wg.Wait()
	if paid.Load() != 3 || refused.Load() != 2 || st.asked()-asked != 3 || st.wallet(account) != before-3000 || st.intent(pi)["status"] != "refunded" {
		t.Fatalf("%d paid, %d refused, %d sent, wallet %d → %d, payment %v", paid.Load(), refused.Load(), st.asked()-asked, before, st.wallet(account), st.intent(pi)["status"])
	}

	// The same request again, after an answer that was never stored: the refund it made is found.
	pi, _ = st.settled(merchant, terminal, 5000)
	key := ids.ULID()
	body := map[string]any{"payment_intent_id": pi, "amount": 2000}
	_, first := st.callWithKey(key, "POST", "/v1/refunds", body, 201)
	st.exec(`DELETE FROM idempotency_keys WHERE key = $1`, key)
	asked, before = st.asked(), st.wallet(account)
	_, again := st.callWithKey(key, "POST", "/v1/refunds", body, 201)
	if again["id"] != first["id"] || again["status"] != "succeeded" || st.asked() != asked || st.wallet(account) != before {
		t.Fatalf("the same refund twice: %v and %v", first, again)
	}

	// Stopped before the network was asked: the money is set aside, and the refund goes on by itself.
	end := st.interruptions("INSERT", "authorizations", "")
	_, r := st.callWithKey(ids.ULID(), "POST", "/v1/refunds", map[string]any{"payment_intent_id": pi, "amount": 1500}, 201)
	end()
	if r["status"] != "pending" || st.asked() != asked || st.wallet(account) != before-1500 || st.intent(pi)["status"] != "partially_refunded" {
		t.Fatalf("an interrupted refund: %v, wallet %d → %d", r, before, st.wallet(account))
	}
	if n, err := st.svc.ResumeRefunds(ctx); err != nil || n != 0 {
		t.Fatalf("a refund that may still be running was taken over: %d %v", n, err)
	}
	st.leftLongAgo()
	st.exec(`UPDATE refunds SET created_at = now() - interval '31 minutes' WHERE status = 'pending'`)
	if m := st.metric(`goonerspay_refunds_unanswered{method="card_credit"}`); !strings.HasSuffix(m, " 1") {
		t.Fatalf("its alarm: %q", m)
	}
	if n, err := st.svc.ResumeRefunds(ctx); err != nil || n != 1 {
		t.Fatalf("resumed refunds: %d %v", n, err)
	}
	if n, err := st.svc.ResumeRefunds(ctx); err != nil || n != 0 || st.asked() != asked+1 || st.wallet(account) != before-1500 {
		t.Fatalf("resumed again: %d %v; %d sent, wallet %d", n, err, st.asked()-asked, st.wallet(account))
	}

	// The network never answers (amounts ending in 98): the refund is undone there and here.
	asked, before = st.asked(), st.wallet(account)
	reversals := st.reversals()
	_, p := st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": pi, "amount": 1098}, 422)
	st.sw.ProcessReversals(ctx)
	if p["code"] != "refund_failed" || st.asked() != asked+1 || st.reversals() != reversals+1 || st.wallet(account) != before || num(st.intent(pi)["amount_refunded"]) != 3500 {
		t.Fatalf("a refund without an answer: %v; %d reversals, wallet %d → %d", p, st.reversals()-reversals, before, st.wallet(account))
	}
	// The network refuses it.
	if _, p := st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": pi, "amount": 1057}, 422); p["code"] != "refund_failed" || st.wallet(account) != before {
		t.Fatalf("a refused refund: %v, wallet %d → %d", p, before, st.wallet(account))
	}
	evs := st.delivered()
	if len(evs["refund.succeeded"]) != 5 || len(evs["refund.failed"]) != 2 {
		t.Fatalf("webhooks: %d refunds succeeded, %d failed", len(evs["refund.succeeded"]), len(evs["refund.failed"]))
	}
	st.verify("card refunds")
}

// The same for a Pix refund, which the PSP may carry out without its answer arriving.
func TestPixRefundsArePaidOnce(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	market, marketAcc, _ := st.tiered(cnpj("112223330001"), "A")
	_, sellerAcc, _ := st.tiered(cnpj("223334440001"), "A")
	id, e2e := st.paidPix(map[string]any{"merchant_id": market, "amount": 5000, "splits": []any{
		map[string]any{"account_id": sellerAcc, "amount": 4000, "bears_fees": true}, map[string]any{"account_id": marketAcc, "amount": 1000}}})
	wallets := func(what string, m, s, refunded int64, status string) {
		t.Helper()
		p := st.intent(id)
		if gm, gs := st.wallet(marketAcc), st.wallet(sellerAcc); gm != m || gs != s || num(p["amount_refunded"]) != refunded || p["status"] != status {
			t.Fatalf("%s: marketplace %d (want %d), seller %d (want %d), refunded %v, payment %v", what, gm, m, gs, s, p["amount_refunded"], p["status"])
		}
	}
	wallets("the sale", 1000, 4000, 0, "captured")

	// The customer's bank refuses it: each share goes back to whoever paid it, and it can be tried again.
	_, r := st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": id, "amount": 5000}, 201)
	wallets("a refund on its way", 0, 0, 5000, "refunded")
	st.pspControl(devolucao(e2e, r, "recusar"))
	wallets("a refused refund", 1000, 4000, 0, "captured")

	// Carried out by the PSP, but no answer arrives: it is not called a failure, and it is asked about.
	st.pspControl("/sim/perder/PUT/4")
	_, r = st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": id, "amount": 2500}, 201)
	if r["status"] != "pending" {
		t.Fatalf("a refund without an answer: %v", r)
	}
	wallets("a refund without an answer", 500, 2000, 2500, "partially_refunded")
	st.leftLongAgo()
	if n, err := st.svc.ResumeRefunds(ctx); err != nil || n != 0 { // found at the PSP, still on its way
		t.Fatalf("resumed: %d %v", n, err)
	}
	st.pspControl(devolucao(e2e, r, "liquidar"))
	wallets("a refund that got through", 500, 2000, 2500, "partially_refunded")
	if st.ledgerBalance(ledger.AccPixInTransit) != 0 {
		t.Fatalf("still in transit: %d", st.ledgerBalance(ledger.AccPixInTransit))
	}

	// The PSP refuses to make it, having less of this Pix than the platform thinks.
	st.exec(`UPDATE payment_intents SET amount_captured = amount_captured + 100 WHERE id = $1`, id)
	st.paidPix(map[string]any{"merchant_id": market, "amount": 100})
	st.call("POST", "/v1/transfers", map[string]any{"from_account": marketAcc, "to_account": sellerAcc, "amount": 100, "description": "troco"}, 201)
	_, p := st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": id, "amount": 2501}, 422)
	if p["code"] != "refund_failed" || !strings.Contains(str(p["detail"]), "psp_refused") {
		t.Fatalf("a devolução the PSP refused: %v", p)
	}
	st.exec(`UPDATE payment_intents SET amount_captured = amount_captured - 100 WHERE id = $1`, id)
	wallets("a refund the PSP refused", 500, 2100, 2500, "partially_refunded")

	evs := st.delivered()
	if len(evs["refund.succeeded"]) != 1 || len(evs["refund.failed"]) != 2 {
		t.Fatalf("webhooks: %v", evs)
	}
	st.verifyLedger("pix refunds")
}

// slowReader holds card data up for a while, as a busy payment HSM would.
type slowReader struct {
	carddata.Decryptor
	delay atomic.Int64
}

func (s *slowReader) Decrypt(ctx context.Context, format, ksn string, ct []byte) (carddata.Card, error) {
	time.Sleep(time.Duration(s.delay.Load()))
	return s.Decryptor.Decrypt(ctx, format, ksn, ct)
}

// A phone that hangs up before the answer never learns of a sale, and its cashier charges again:
// the sale is not made, and what the bank approved is reversed.
func TestTerminalThatHungUp(t *testing.T) {
	reader := &slowReader{}
	st := newStack(t, func(d *payments.Deps) { reader.Decryptor, d.Decryptor = d.Decryptor, reader })
	st.sim.LateDelay = 300 * time.Millisecond // how long the bank takes for amounts ending in 99
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "A")
	hangUp := func(amount int64) string {
		t.Helper()
		_, pi := st.call("POST", "/v1/payment-intents", map[string]any{"merchant_id": merchant, "amount": amount}, 201)
		atc++
		body, _ := json.Marshal(st.tapBody(tapOpts{pi: str(pi["id"]), terminal: terminal, pan: visaPAN, aid: visaAID, app: "credit", atc: atc}))
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "POST", st.api+"/v1/terminal/authorizations", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+st.key)
		req.Header.Set("Content-Type", "application/json")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			t.Fatalf("answered in time: HTTP %d", resp.StatusCode)
		}
		for range 100 {
			if p := st.intent(str(pi["id"])); p["status"] == "failed" {
				if a := p["latest_attempt"].(map[string]any); a["decline_code"] != "connection_lost" || !strings.Contains(str(a["customer_message"]), "nada foi cobrado") {
					t.Fatalf("the payment nobody heard about: %v", p)
				}
				return str(pi["id"])
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("the payment stayed %v", st.intent(str(pi["id"]))["status"])
		return ""
	}

	// Gone while the bank was thinking: it approved, and is told to forget it.
	asked := st.asked()
	id := hangUp(5099)
	if st.asked() != asked+1 || st.reversals() != 1 || st.authorization(id, "purchase") != "reversed" || st.wallet(account) != 0 {
		t.Fatalf("%d authorizations, %d reversals, authorization %s, wallet %d", st.asked()-asked, st.reversals(), st.authorization(id, "purchase"), st.wallet(account))
	}
	// Gone before the bank was asked: it never is.
	reader.delay.Store(int64(300 * time.Millisecond))
	hangUp(5000)
	reader.delay.Store(0)
	if st.asked() != asked+1 || st.reversals() != 1 {
		t.Fatalf("a bank was asked for a phone that had left: %d authorizations", st.asked()-asked)
	}
	var owed int
	_ = st.pool.QueryRow(context.Background(), `SELECT count(*) FROM receivables`).Scan(&owed)
	if owed != 0 {
		t.Fatalf("%d receivables of sales that were not made", owed)
	}
	if evs := st.delivered()["payment_intent.failed"]; len(evs) != 2 || evs[0]["decline_code"] != "connection_lost" {
		t.Fatalf("webhooks: %v", evs)
	}
	// The cashier charges again.
	if _, s := st.settled(merchant, terminal, 5099); num(s["net_available"]) != st.wallet(account) {
		t.Fatalf("the sale after it: %v, wallet %d", s, st.wallet(account))
	}
	st.verify("a phone that hung up")
}

// answerStore is the switch's store on a connection that can break while an answer is written down:
// the database has it or not, and nobody is told.
type answerStore struct {
	*authswitch.PgStore
	breaks atomic.Int32 // the next answer: 1 is written, 2 is lost
}

func (s *answerStore) Complete(ctx context.Context, authID string, status authswitch.Status, rc, code, ntid string) error {
	broke := s.breaks.Swap(0)
	if broke != 2 {
		if err := s.PgStore.Complete(ctx, authID, status, rc, code, ntid); err != nil {
			return err
		}
	}
	if broke != 0 {
		return errors.New("connection reset by peer")
	}
	return nil
}

// Payments a stopped process left halfway end within minutes: nobody stays charged for a sale that
// was not made.
func TestInterruptedPayments(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "A")
	tap := func(amount int64, want int) (string, map[string]any) {
		t.Helper()
		_, pi := st.call("POST", "/v1/payment-intents", map[string]any{"merchant_id": merchant, "amount": amount}, 201)
		atc++
		_, out := st.tapWith(tapOpts{pi: str(pi["id"]), terminal: terminal, pan: visaPAN, aid: visaAID, app: "credit", atc: atc, want: want})
		return str(pi["id"]), out
	}
	finish := func(want int) {
		t.Helper()
		if n, err := st.svc.FinishInterruptedPayments(ctx); err != nil || n != want {
			t.Fatalf("%d payments ended, want %d: %v", n, want, err)
		}
	}

	// After the bank approved, before the sale was written down.
	end := st.interruptions("UPDATE", "payment_intents", "WHEN (OLD.auth_id IS NOT NULL)")
	id, _ := tap(5000, 500)
	end()
	if s := st.intent(id)["status"]; s != "processing" || st.authorization(id, "purchase") != "approved" {
		t.Fatalf("left halfway: %v, %s", s, st.authorization(id, "purchase"))
	}
	finish(0) // it may still be at work
	st.leftLongAgo()
	st.exec(`UPDATE payment_intents SET updated_at = now() - interval '6 minutes' WHERE id = $1`, id)
	if m := st.metric(`goonerspay_payments_interrupted{channel="card_present"}`); !strings.HasSuffix(m, " 1") {
		t.Fatalf("its alarm: %q", m)
	}
	finish(1)
	finish(0)
	if p := st.intent(id); p["status"] != "failed" || p["latest_attempt"].(map[string]any)["decline_code"] != "processing_error" || st.authorization(id, "purchase") != "reversed" || st.reversals() != 1 {
		t.Fatalf("a payment left halfway: %v, authorization %s, %d reversals", p, st.authorization(id, "purchase"), st.reversals())
	}

	// While the bank was being asked: nobody knows what it answered, so it is reversed.
	end = st.interruptions("UPDATE", "authorizations", "WHEN (OLD.status = 'sent')")
	id, _ = tap(5000, 500)
	end()
	if s := st.intent(id)["status"]; s != "processing" || st.authorization(id, "purchase") != "sent" {
		t.Fatalf("an authorization left open: %v, %s", s, st.authorization(id, "purchase"))
	}
	finish(0)
	st.leftLongAgo()
	finish(1)
	st.sw.ProcessReversals(ctx)
	if s := st.intent(id)["status"]; s != "failed" || st.authorization(id, "purchase") != "timed_out" || st.reversals() != 2 {
		t.Fatalf("an authorization without an outcome: %v, %s, %d reversals", s, st.authorization(id, "purchase"), st.reversals())
	}

	// The ledger refuses the sale: it is given up at once, and the cashier is told so.
	end = st.interruptions("INSERT", "journals", "")
	id, r := tap(5000, 200)
	end()
	if r["status"] != "declined" || r["decline_code"] != "processing_error" || !strings.Contains(str(r["customer_message"]), "nada foi cobrado") || r["receipt"] != nil ||
		st.intent(id)["status"] != "failed" || st.authorization(id, "purchase") != "reversed" || st.reversals() != 3 {
		t.Fatalf("a sale the ledger refused: %v, authorization %s", r, st.authorization(id, "purchase"))
	}

	// The connection to the database broke as the bank's answer was written down. The cashier charges
	// again, so an approval that nobody knows of must not stay on the customer's card.
	for broke, want := range map[int32]string{1: "reversed", 2: "timed_out"} {
		undone := st.reversals()
		st.answers.breaks.Store(broke)
		id, r = tap(5000, 200)
		if r["status"] != "declined" || r["decline_code"] != "processing_error" || !strings.Contains(str(r["customer_message"]), "nada foi cobrado") || r["receipt"] != nil || r["issuer_response"] != nil ||
			st.intent(id)["status"] != "failed" || st.authorization(id, "purchase") != want {
			t.Fatalf("an answer lost between the platform and its database: %v, authorization %s, want %s", r, st.authorization(id, "purchase"), want)
		}
		st.sw.ProcessReversals(ctx)
		if n := st.reversals() - undone; n != 1 {
			t.Fatalf("an answer lost between the platform and its database, authorization %s: %d reversals", want, n)
		}
	}
	if !strings.Contains(st.logs.String(), "connection reset by peer") {
		t.Fatal("nobody can find out why these sales were not made")
	}

	// Everything of a sale is written at once: when its webhook cannot be, neither is the sale.
	end = st.interruptions("INSERT", "webhook_deliveries", "WHEN (NEW.type = 'payment_intent.captured')")
	id, r = tap(5000, 200)
	end()
	var journals int
	_ = st.pool.QueryRow(ctx, `SELECT count(*) FROM journals WHERE type = 'card_capture'`).Scan(&journals)
	if r["status"] != "declined" || st.authorization(id, "purchase") != "reversed" || journals != 0 || st.wallet(account) != 0 {
		t.Fatalf("half a sale: %v, %d journals, wallet %d", r, journals, st.wallet(account))
	}

	// A Pix whose code was never shown can be asked for again; a crypto payment held for compliance
	// is processing too, and waits.
	_, pix := st.call("POST", "/v1/payment-intents", map[string]any{"merchant_id": merchant, "amount": 2000, "payment_method_types": []string{"pix"}}, 201)
	_, coin := st.call("POST", "/v1/payment-intents", map[string]any{"merchant_id": merchant, "amount": 10000, "channel": "crypto"}, 201)
	st.call("POST", "/v1/payment-intents/"+str(coin["id"])+"/confirm", map[string]any{"payment_method_type": "crypto", "asset": "USDT", "network": "tron"}, 200)
	st.exec(`UPDATE payment_intents SET status = 'processing' WHERE id = ANY($1)`, []string{str(pix["id"]), str(coin["id"])})
	st.leftLongAgo()
	finish(1)
	if a, b := st.intent(str(pix["id"]))["status"], st.intent(str(coin["id"]))["status"]; a != "requires_payment_method" || b != "processing" {
		t.Fatalf("the Pix is %v, the crypto payment %v", a, b)
	}
	st.call("POST", "/v1/payment-intents/"+str(pix["id"])+"/confirm", map[string]any{"payment_method_type": "pix"}, 200)
	st.verify("interrupted payments")
}

// A key answers the same request with the same response for a day. One left open by a request that
// never ended is free after two minutes, and nothing it did is done twice.
func TestIdempotencyKeyLifetime(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "A")
	st.settled(merchant, terminal, 20000)
	pi, _ := st.settled(merchant, terminal, 5000)
	key, body := ids.ULID(), map[string]any{"payment_intent_id": pi, "amount": 1000}
	_, first := st.callWithKey(key, "POST", "/v1/refunds", body, 201)
	wallet, asked := st.wallet(account), st.asked()

	open := func(age string) {
		t.Helper()
		st.exec(`UPDATE idempotency_keys SET status_code = NULL, response_body = NULL, created_at = now() - $2::interval WHERE key = $1`, key, age)
	}
	open("1 minute")
	if _, p := st.callWithKey(key, "POST", "/v1/refunds", body, 409); p["code"] != "idempotency_in_progress" {
		t.Fatalf("a request still at work: %v", p)
	}
	open("3 minutes")
	if _, r := st.callWithKey(key, "POST", "/v1/refunds", body, 201); r["id"] != first["id"] || st.wallet(account) != wallet || st.asked() != asked {
		t.Fatalf("taken over: %v, first %v", r, first)
	}
	other := map[string]any{"payment_intent_id": pi, "amount": 500}
	open("3 minutes")
	st.callWithKey(key, "POST", "/v1/refunds", other, 422) // another request never takes it over
	_, r := st.callWithKey(key, "POST", "/v1/refunds", body, 201)
	if r["id"] != first["id"] {
		t.Fatalf("after another request tried: %v", r)
	}

	// A day later the key is unknown, stored answers included.
	st.exec(`UPDATE idempotency_keys SET created_at = now() - interval '25 hours'`)
	quote := map[string]any{"merchant_id": merchant, "amount": 1234}
	st.callWithKey(key, "POST", "/v1/payment-intents", quote, 201)
	if err := st.svc.PurgeAuthState(ctx); err != nil {
		t.Fatal(err)
	}
	var left int
	_ = st.pool.QueryRow(ctx, `SELECT count(*) FROM idempotency_keys`).Scan(&left)
	if left != 1 {
		t.Fatalf("%d keys are left, want only today's", left)
	}
	if fmt.Sprint(st.wallet(account)) != fmt.Sprint(wallet) {
		t.Fatalf("wallet %d → %d", wallet, st.wallet(account))
	}

	// An answer with a secret in it is replayed too, but it is not kept in the clear.
	hook := map[string]any{"url": "https://partner.example/hook", "events": []string{"refund.succeeded"}}
	_, made := st.callWithKey(key+"-hook", "POST", "/v1/webhook-endpoints", hook, 201)
	_, again := st.callWithKey(key+"-hook", "POST", "/v1/webhook-endpoints", hook, 201)
	secret := str(made["secret"])
	if !strings.HasPrefix(secret, "whsec_") || again["secret"] != secret || again["id"] != made["id"] {
		t.Fatalf("webhook endpoint %v, replayed as %v", made, again)
	}
	var kept string
	_ = st.pool.QueryRow(ctx, `SELECT convert_from(response_body, 'UTF8') FROM idempotency_keys WHERE key = $1`, key+"-hook").Scan(&kept)
	if !strings.HasPrefix(kept, "sealed.") || strings.Contains(kept, secret) {
		t.Fatalf("the answer is kept as %q", kept)
	}
	st.verify("idempotency keys")
}
