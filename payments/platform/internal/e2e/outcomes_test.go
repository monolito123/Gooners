package e2e

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/brokerage"
	"github.com/monolito123/Gooners/payments/platform/internal/exchange"
	"github.com/monolito123/Gooners/payments/platform/internal/fx"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
)

// What a venue was asked for has one outcome, also when its answer never comes (docs/09 §2.1). The
// sandbox's exchange, currency provider and broker lose answers and questions here, refuse, do half
// of it and take their time. Whatever they do, nothing may happen twice, no money may come back
// that has left, and the venues must hold what the books say.

// venues is a stack whose venues misbehave when told to, with a merchant who has R$ 8.712,90.
type venues struct {
	*stack
	ck                          *clock
	exchange                    *exchange.Memory
	fx                          *fx.Memory
	broker                      *brokerage.Memory
	merchant, account, terminal string
}

func newVenues(t *testing.T, opts ...any) *venues {
	t.Helper()
	v := &venues{ck: &clock{}, exchange: exchange.NewMemory("simex"), fx: fx.NewMemory(), broker: brokerage.NewMemory()}
	v.exchange.Now, v.fx.Now = v.ck.now, v.ck.now
	v.stack = newStack(t, append([]any{func(c *payments.Config) { c.RiskMode, c.Now = payments.RiskShadow, v.ck.now }, func(d *payments.Deps) {
		d.Exchanges, d.FX, d.Broker = &exchange.Router{Venues: []exchange.Exchange{v.exchange}}, v.fx, v.broker
	}}, opts...)...)
	v.merchant, v.account, v.terminal = v.tiered(cnpj("112223330001"), "A")
	v.fund()
	return v
}

// fund takes a card sale of R$ 9.000,00.
func (v *venues) fund() {
	v.t.Helper()
	_, pi := v.call("POST", "/v1/payment-intents", map[string]any{"merchant_id": v.merchant, "amount": 9000_00, "channel": "card_present"}, 201)
	if r := v.tap(str(pi["id"]), v.terminal, "4111111111111111", visaAID, "credit"); r["status"] != "approved" {
		v.t.Fatalf("a card sale to fund the wallet: %v", r)
	}
	v.delivered()
}

// later lets time pass: for the platform's clock, and for the rows its jobs look at.
func (v *venues) later(d time.Duration) {
	v.t.Helper()
	v.ck.advance(d)
	for _, table := range []string{"conversions", "asset_transfers", "crypto_charges", "crypto_deposits", "investment_orders"} {
		v.exec(`UPDATE `+table+` SET updated_at = updated_at - $1::interval`, d)
	}
}

// job runs a periodic job and checks how many it ended.
func (v *venues) job(step string, run func(context.Context) (int, error), want int) {
	v.t.Helper()
	if n, err := run(context.Background()); err != nil || n != want {
		v.t.Fatalf("%s: the job ended %d, want %d (%v)", step, n, want, err)
	}
}

// balanced checks the books, and that each venue holds what they say.
func (v *venues) balanced(step string) {
	v.t.Helper()
	v.verify(step)
	run, err := v.svc.ReconcileCustody(context.Background(), v.ck.now())
	if err != nil || run.Status != "balanced" {
		v.t.Fatalf("%s: the venues and the books: %v %+v", step, err, run)
	}
}

func (v *venues) wallet() int64 { v.t.Helper(); return v.stack.wallet(v.account) }
func (v *venues) holds(asset string) int64 {
	v.t.Helper()
	return holding(v.t, v.stack, v.merchant, asset)
}
func (v *venues) get(path string) map[string]any {
	v.t.Helper()
	_, out := v.call("GET", path, nil, 200)
	return out
}

// told checks that the merchant was told of one event of a type about id, and returns it.
func (v *venues) told(typ, id string) map[string]any {
	v.t.Helper()
	ev := v.delivered()
	if len(ev[typ]) != 1 || ev[typ][0]["id"] != id {
		v.t.Fatalf("want one %s about %s: %v", typ, id, ev)
	}
	return ev[typ][0]
}

// atOnce makes the same request twice at the same moment, and returns both answers' statuses.
func (v *venues) atOnce(key, path string, body any) (codes [2]int, answers [2]map[string]any) {
	v.t.Helper()
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			k := key
			if key == "" {
				k = fmt.Sprintf("at-once-%d-%d", i, time.Now().UnixNano())
			}
			codes[i], answers[i] = v.callWithKey(k, "POST", path, body, 0)
		}()
	}
	wg.Wait()
	return codes, answers
}

func (v *venues) quoteFor(side, asset, amount string, brl int64) map[string]any {
	v.t.Helper()
	body := map[string]any{"merchant_id": v.merchant, "side": side, "asset": asset}
	if amount != "" {
		body["amount"] = amount
	} else {
		body["brl_amount"] = brl
	}
	_, q := v.call("POST", "/v1/conversions", body, 201)
	return q
}

func (v *venues) execute(q map[string]any) map[string]any {
	v.t.Helper()
	_, c := v.call("POST", "/v1/conversions/"+str(q["id"])+"/execute", nil, 200)
	return c
}

func (v *venues) conversion(q map[string]any) map[string]any {
	v.t.Helper()
	return v.get("/v1/conversions/" + str(q["id"]))
}

// Conversions: at an exchange and at the currency provider.
func TestConversionOutcomes(t *testing.T) {
	v := newVenues(t)

	// The exchange bought the bitcoin, and its answer was lost: the reais are set aside, nobody is
	// told anything yet, and asking again changes nothing. A minute later the platform finds out.
	before, q := v.wallet(), v.quoteFor("buy", "BTC", "", 350_00)
	id := str(q["id"])
	v.exchange.Next(exchange.LoseAnswer)
	if c := v.execute(q); c["status"] != "processing" || v.wallet() != before-num(q["total"]) || v.holds("BTC") != 0 {
		t.Fatalf("no answer: %v, wallet %d, BTC %d", c, v.wallet(), v.holds("BTC"))
	}
	if c := v.execute(q); c["status"] != "processing" {
		t.Fatalf("asked again: %v", c)
	}
	v.job("a moment later", v.svc.ResumeConversions, 0)
	v.verify("a conversion without an answer")
	v.later(61 * time.Second)
	v.job("a minute later", v.svc.ResumeConversions, 1)
	if c := v.conversion(q); c["status"] != "executed" || c["partial"] != false || num(c["asset_units"]) != num(q["asset_units"]) || num(c["total"]) != num(q["total"]) ||
		v.wallet() != before-num(q["total"]) || v.holds("BTC") != num(q["asset_units"]) || v.exchange.Orders(id) != 1 {
		t.Fatalf("found out: %v, wallet %d, BTC %d, orders %d", c, v.wallet(), v.holds("BTC"), v.exchange.Orders(id))
	}
	v.told("conversion.executed", id)
	v.balanced("an answer that was lost")

	// The question never arrived. That is certain only once it can no longer be on its way.
	before, q = v.wallet(), v.quoteFor("buy", "BTC", "", 350_00)
	id = str(q["id"])
	v.exchange.Next(exchange.LoseAsking)
	v.execute(q)
	v.later(61 * time.Second)
	v.job("it may still arrive", v.svc.ResumeConversions, 0)
	if c := v.conversion(q); c["status"] != "processing" || v.wallet() == before {
		t.Fatalf("given back too early: %v", c)
	}
	v.later(61 * time.Second)
	v.job("it never arrived", v.svc.ResumeConversions, 1)
	if c := v.conversion(q); c["status"] != "failed" || c["failure_reason"] != "not_received" || v.wallet() != before || v.exchange.Orders(id) != 0 {
		t.Fatalf("never arrived: %v, wallet %d, want %d", c, v.wallet(), before)
	}
	if e := v.told("conversion.failed", id); e["reason"] != "not_received" {
		t.Fatalf("%v", e)
	}
	if c := v.execute(q); c["status"] != "failed" || v.exchange.Orders(id) != 0 {
		t.Fatalf("a failed conversion is not tried again: %v", c)
	}
	v.balanced("a question that was lost")

	// Refused: the money is back before the request is answered.
	before, q = v.wallet(), v.quoteFor("buy", "BTC", "", 350_00)
	v.exchange.Next(exchange.Refuse)
	if c := v.execute(q); c["status"] != "failed" || c["failure_reason"] != "refused" || v.wallet() != before {
		t.Fatalf("refused: %v, wallet %d, want %d", c, v.wallet(), before)
	}
	v.told("conversion.failed", str(q["id"]))

	// Half of it: the merchant pays for half, and keeps the rest of the reais.
	before, coins := v.wallet(), v.holds("BTC")
	q = v.quoteFor("buy", "BTC", "", 350_00)
	v.exchange.Next(exchange.Half)
	c := v.execute(q)
	if c["status"] != "executed" || c["partial"] != true || num(c["asset_units"]) >= num(q["asset_units"]) || num(c["asset_units"]) < num(q["asset_units"])/2 ||
		v.wallet() != before-num(c["total"]) || v.holds("BTC") != coins+num(c["asset_units"]) || num(c["total"]) != num(c["brl_units"])+num(c["fee"]) {
		t.Fatalf("half a purchase: %v of %v", c, q)
	}
	if e := v.told("conversion.executed", str(q["id"])); e["partial"] != true || num(e["total"]) != num(c["total"]) {
		t.Fatalf("%v", e)
	}
	v.balanced("half a purchase")
	before, coins = v.wallet(), v.holds("BTC")
	q = v.quoteFor("sell", "BTC", "0.0008", 0)
	v.exchange.Next(exchange.Half)
	if c = v.execute(q); c["partial"] != true || num(c["asset_units"]) != 40_000 || v.wallet() != before+num(c["total"]) || v.holds("BTC") != coins-40_000 {
		t.Fatalf("half a sale: %v, wallet %d → %d, BTC %d → %d", c, before, v.wallet(), coins, v.holds("BTC"))
	}
	v.balanced("half a sale")

	// The venue takes its fee out of the coins: the merchant has all that was quoted.
	v.exchange.FeeInCoins = true
	coins = v.holds("BTC")
	q = v.quoteFor("buy", "BTC", "", 777_77)
	if c = v.execute(q); c["partial"] != false || num(c["asset_units"]) != num(q["asset_units"]) || v.holds("BTC") != coins+num(q["asset_units"]) {
		t.Fatalf("a fee in the coins: %v of %v", c, q)
	}
	v.exchange.FeeInCoins = false
	v.balanced("a fee in the coins")

	// The platform stops while it writes down what the venue did, before and in the middle.
	for what, stop := range map[string][3]string{
		"before the answer is kept": {"UPDATE", "conversions", "WHEN (NEW.fill IS NOT NULL)"},
		"halfway through the books": {"INSERT", "journals", "WHEN (NEW.idempotency_key LIKE 'conv_brl:%')"},
	} {
		before, coins, q = v.wallet(), v.holds("BTC"), v.quoteFor("sell", "BTC", "0.0003", 0)
		end := v.interruptions(stop[0], stop[1], stop[2])
		if c = v.execute(q); c["status"] != "processing" || v.wallet() != before || v.holds("BTC") != coins-30_000 {
			t.Fatalf("stopped %s: %v", what, c)
		}
		end()
		v.later(61 * time.Second)
		v.job("stopped "+what, v.svc.ResumeConversions, 1)
		if c = v.conversion(q); c["status"] != "executed" || v.wallet() != before+num(q["total"]) || v.holds("BTC") != coins-30_000 || v.exchange.Orders(str(q["id"])) != 1 {
			t.Fatalf("after a stop %s: %v, orders %d", what, c, v.exchange.Orders(str(q["id"])))
		}
		v.balanced("stopped " + what)
	}

	// A quote that ran out, or whose market moved, trades nothing, and says so every time.
	before = v.wallet()
	q = v.quoteFor("buy", "BTC", "", 350_00)
	v.later(31 * time.Second)
	moved := v.quoteFor("buy", "BTC", "", 350_00)
	v.exchange.SetMid("BTC", "BRL", "360000")
	for range 2 {
		for _, q := range []map[string]any{q, moved} {
			if _, r := v.call("POST", "/v1/conversions/"+str(q["id"])+"/execute", nil, 410); r["code"] != "expired" {
				t.Fatalf("%v", r)
			}
		}
	}
	if v.conversion(q)["status"] != "expired" || v.conversion(moved)["status"] != "expired" || v.wallet() != before {
		t.Fatalf("ended quotes: %v, %v", v.conversion(q), v.conversion(moved))
	}
	v.exchange.SetMid("BTC", "BRL", "350000")
	if _, r := v.call("POST", "/v1/conversions/"+str(v.quoteFor("buy", "BTC", "", 1_000_000_00)["id"])+"/execute", nil, 422); r["code"] != "insufficient_funds" {
		t.Fatalf("%v", r)
	}

	// Two requests at the same moment trade once.
	before, q = v.wallet(), v.quoteFor("buy", "BTC", "", 350_00)
	if codes, _ := v.atOnce("", "/v1/conversions/"+str(q["id"])+"/execute", nil); codes != [2]int{200, 200} {
		t.Fatalf("two at once: %v", codes)
	}
	if v.conversion(q)["status"] != "executed" || v.exchange.Orders(str(q["id"])) != 1 || v.wallet() != before-num(q["total"]) {
		t.Fatalf("two at once: %v, orders %d", v.conversion(q), v.exchange.Orders(str(q["id"])))
	}

	// Dollars: the provider takes the same request again without doing it twice, so a question that
	// was lost is asked once more, with the quote the merchant accepted.
	for _, trouble := range []fx.Trouble{fx.LoseAnswer, fx.LoseAsking} {
		before, coins, q = v.wallet(), v.holds("USD"), v.quoteFor("buy", "USD", "", 108_00)
		v.fx.Next(trouble)
		if c = v.execute(q); c["status"] != "processing" || v.wallet() != before-num(q["total"]) || v.holds("USD") != coins {
			t.Fatalf("%s: %v", trouble, c)
		}
		v.later(61 * time.Second)
		v.job(string(trouble), v.svc.ResumeConversions, 1)
		if c = v.conversion(q); c["status"] != "executed" || v.holds("USD") != coins+num(q["asset_units"]) || v.wallet() != before-num(q["total"]) {
			t.Fatalf("%s, a minute later: %v", trouble, c)
		}
		v.balanced("dollars, " + string(trouble))
	}
	before, coins, q = v.wallet(), v.holds("USD"), v.quoteFor("sell", "USD", "5.00", 0)
	v.fx.Next(fx.Refuse)
	if c = v.execute(q); c["status"] != "failed" || c["failure_reason"] != "refused" || v.wallet() != before || v.holds("USD") != coins {
		t.Fatalf("dollars refused: %v", c)
	}
	v.balanced("dollars refused")
}

// Crypto sent out of the platform.
func TestWithdrawalOutcomes(t *testing.T) {
	v := newVenues(t)
	v.execute(v.quoteFor("buy", "BTC", "", 2000_00))
	v.delivered()
	const fee = 10_000 // BTC on bitcoin, in units
	order := map[string]any{"merchant_id": v.merchant, "asset": "BTC", "network": "bitcoin", "address": "bc1qar0srrr7xfkvy5l643lydnw9re59gtzzwf5mdq", "amount": "0.0005", "memo": "linha\x01um"}
	send := func(want string, ts ...exchange.Trouble) map[string]any {
		t.Helper()
		v.exchange.Next(ts...)
		_, w := v.call("POST", "/v1/crypto/withdrawals", order, 201)
		if w["status"] != want {
			t.Fatalf("%v: %v, want %s", ts, w, want)
		}
		return w
	}
	read := func(w map[string]any) map[string]any {
		t.Helper()
		return v.get("/v1/crypto/withdrawals/" + str(w["id"]))
	}

	before := v.holds("BTC")
	w := send("sent")
	if w["txid"] == nil || w["created_at"] == nil || w["failure_reason"] != nil || v.holds("BTC") != before-50_000-fee {
		t.Fatalf("sent: %v", w)
	}
	if e := v.told("crypto.withdrawal.sent", str(w["id"])); e["txid"] != w["txid"] || e["amount"] != "0.00050000" {
		t.Fatalf("%v", e)
	}
	v.balanced("a withdrawal")

	// Sent, and the answer was lost: it is not given back, and it is found.
	before = v.holds("BTC")
	w = send("processing", exchange.LoseAnswer)
	if w["txid"] != nil || v.holds("BTC") != before-50_000-fee {
		t.Fatalf("no answer: %v", w)
	}
	v.job("a moment later", v.svc.ResumeOutgoing, 0)
	v.later(61 * time.Second)
	v.job("a minute later", v.svc.ResumeOutgoing, 1)
	if r := read(w); r["status"] != "sent" || r["txid"] == nil || v.holds("BTC") != before-50_000-fee || v.exchange.Withdrawals(str(w["id"])) != 1 {
		t.Fatalf("found out: %v, sent %d times", r, v.exchange.Withdrawals(str(w["id"])))
	}
	v.told("crypto.withdrawal.sent", str(w["id"]))
	v.balanced("an answer that was lost")

	// Never arrived, refused, and a network that asks for too much: the coins and the fee are back.
	before = v.holds("BTC")
	w = send("processing", exchange.LoseAsking)
	v.later(61 * time.Second)
	v.job("it may still arrive", v.svc.ResumeOutgoing, 0)
	v.later(61 * time.Second)
	v.job("it never arrived", v.svc.ResumeOutgoing, 1)
	if r := read(w); r["status"] != "failed" || r["failure_reason"] != "not_received" || v.holds("BTC") != before {
		t.Fatalf("never arrived: %v", r)
	}
	if e := v.told("crypto.withdrawal.failed", str(w["id"])); e["reason"] != "not_received" {
		t.Fatalf("%v", e)
	}
	if w = send("failed", exchange.Refuse); w["failure_reason"] != "refused" || v.holds("BTC") != before {
		t.Fatalf("refused: %v", w)
	}
	if w = send("failed", exchange.Dear); w["failure_reason"] != "network_fee" || v.holds("BTC") != before || v.exchange.Withdrawals(str(w["id"])) != 0 {
		t.Fatalf("a dear network: %v", w)
	}
	v.delivered()
	v.balanced("withdrawals that were not sent")

	// The venue has a person approve it, and charges another fee than the merchant paid.
	for _, charged := range []int64{4_000, 17_000} {
		before = v.holds("BTC")
		w = send("processing", exchange.Hold)
		v.later(61 * time.Second)
		v.job("not approved yet", v.svc.ResumeOutgoing, 0)
		v.exchange.Decide(str(w["id"]), exchange.Sent, charged)
		v.later(61 * time.Second)
		v.job("approved", v.svc.ResumeOutgoing, 1)
		if r := read(w); r["status"] != "sent" || r["txid"] == nil || v.holds("BTC") != before-50_000-fee {
			t.Fatalf("approved: %v", r)
		}
		v.balanced(fmt.Sprintf("a network fee of %d", charged))
	}
	before = v.holds("BTC")
	w = send("processing", exchange.Hold)
	v.exchange.Decide(str(w["id"]), exchange.Failed, 0)
	v.later(61 * time.Second)
	v.job("not approved", v.svc.ResumeOutgoing, 1)
	if r := read(w); r["status"] != "failed" || r["failure_reason"] != "refused" || v.holds("BTC") != before {
		t.Fatalf("not approved: %v", r)
	}
	v.balanced("a withdrawal the venue canceled")

	// The platform stops right after the venue took it.
	before = v.holds("BTC")
	end := v.interruptions("UPDATE", "asset_transfers", "WHEN (NEW.venue_ref IS NOT NULL)")
	w = send("processing")
	end()
	v.later(61 * time.Second)
	v.job("after a stop", v.svc.ResumeOutgoing, 1)
	if r := read(w); r["status"] != "sent" || v.holds("BTC") != before-50_000-fee || v.exchange.Withdrawals(str(w["id"])) != 1 {
		t.Fatalf("after a stop: %v", r)
	}

	// The same Idempotency-Key is the same withdrawal, also when the first answer was not kept.
	before = v.holds("BTC")
	_, w = v.callWithKey("envio-0001", "POST", "/v1/crypto/withdrawals", order, 201)
	v.exec(`DELETE FROM idempotency_keys`)
	if _, r := v.callWithKey("envio-0001", "POST", "/v1/crypto/withdrawals", order, 201); r["id"] != w["id"] || r["status"] != "sent" || v.holds("BTC") != before-50_000-fee {
		t.Fatalf("the same key: %v, %v", w, r)
	}
	v.exec(`DELETE FROM idempotency_keys`)
	other := map[string]any{"merchant_id": v.merchant, "asset": "BTC", "network": "bitcoin", "address": order["address"], "amount": "0.0006"}
	v.callWithKey("envio-0001", "POST", "/v1/crypto/withdrawals", other, 422)
	v.balanced("the same key again")

	// Two calls with one key at the same moment, past the API's own lock: the coins leave once.
	before = v.holds("BTC")
	var wg sync.WaitGroup
	var both [2]*payments.CryptoWithdrawal
	var errs [2]error
	for i := range both {
		wg.Add(1)
		go func() {
			defer wg.Done()
			both[i], errs[i] = v.svc.WithdrawCrypto(context.Background(), tenant, payments.CryptoWithdrawalRequest{MerchantID: v.merchant, Asset: "BTC", Network: "bitcoin",
				Address: str(order["address"]), Amount: "0.0005", Key: "envio-0002", By: payments.Order{Actor: "api:test"}})
		}()
	}
	wg.Wait()
	if errs != [2]error{} || both[0].ID != both[1].ID || v.exchange.Withdrawals(both[0].ID) != 1 || v.holds("BTC") != before-50_000-fee {
		t.Fatalf("two at once: %v %+v", errs, both)
	}
	other["amount"] = "9"
	if _, r := v.call("POST", "/v1/crypto/withdrawals", other, 422); r["code"] != "insufficient_funds" {
		t.Fatalf("more than there is: %v", r)
	}

	// Another merchant's phone does not see it.
	p, _ := enrolledPhone(t, v.stack)
	p.login(t)
	if code, _ := p.do("GET", "/v1/crypto/withdrawals/"+str(w["id"]), nil); code != 404 {
		t.Fatalf("another merchant's withdrawal: HTTP %d", code)
	}
	v.call("GET", "/v1/crypto/withdrawals/cw_nope", nil, 404)
}

// Payments to banks abroad, the ones that come back, and money that names no merchant.
func TestPaymentAbroadOutcomes(t *testing.T) {
	v := newVenues(t)
	ctx := t.Context()
	v.call("POST", "/v1/sandbox/international/credits", map[string]any{"merchant_id": v.merchant, "currency": "USD", "amount": "2000.00", "payer": "Client LLC"}, 200)
	v.delivered()
	const fee = 5_00
	order := map[string]any{"merchant_id": v.merchant, "currency": "USD", "amount": "50.00", "reference": "Invoice 7",
		"beneficiary": map[string]any{"name": "Acme Inc", "type": "business", "country": "US", "routing_number": "026009593", "account_number": "12345678"}}
	pay := func(want string, ts ...fx.Trouble) map[string]any {
		t.Helper()
		v.fx.Next(ts...)
		_, p := v.call("POST", "/v1/international/payouts", order, 201)
		if p["status"] != want {
			t.Fatalf("%v: %v, want %s", ts, p, want)
		}
		return p
	}
	read := func(p map[string]any) map[string]any {
		t.Helper()
		return v.get("/v1/international/payouts/" + str(p["id"]))
	}

	before := v.holds("USD")
	p := pay("sent")
	v.told("international.payout.sent", str(p["id"]))
	if v.holds("USD") != before-50_00-fee {
		t.Fatalf("sent: %v", p)
	}
	v.balanced("a payment abroad")

	// Its answer was lost; it never arrived; it was refused.
	before = v.holds("USD")
	p = pay("processing", fx.LoseAnswer)
	v.later(61 * time.Second)
	v.job("a minute later", v.svc.ResumeOutgoing, 1)
	if r := read(p); r["status"] != "sent" || v.holds("USD") != before-50_00-fee {
		t.Fatalf("found out: %v", r)
	}
	before = v.holds("USD")
	p = pay("processing", fx.LoseAsking)
	v.later(61 * time.Second)
	v.job("it may still arrive", v.svc.ResumeOutgoing, 0)
	v.later(61 * time.Second)
	v.job("it never arrived", v.svc.ResumeOutgoing, 1)
	if r := read(p); r["status"] != "failed" || r["failure_reason"] != "not_received" || v.holds("USD") != before {
		t.Fatalf("never arrived: %v", r)
	}
	if p = pay("failed", fx.Refuse); p["failure_reason"] != "refused" || v.holds("USD") != before {
		t.Fatalf("refused: %v", p)
	}
	v.balanced("payments abroad that were not made")

	// The provider takes a day over it and charges for it: its fee is the platform's.
	p = pay("processing", fx.Hold)
	v.later(24 * time.Hour)
	v.job("still on its way", v.svc.ResumeOutgoing, 0)
	v.fx.Decide(str(p["id"]), fx.Sent, 3_10)
	v.later(11 * time.Minute)
	v.job("it arrived", v.svc.ResumeOutgoing, 1)
	if r := read(p); r["status"] != "sent" || r["fee"] != "5.00" || v.holds("USD") != before-50_00-fee {
		t.Fatalf("arrived: %v", r)
	}
	v.balanced("the provider's own fee")
	v.delivered()

	// The beneficiary's bank sends one back days later: whoever sees it first, the provider's status
	// or its statement, the merchant has the money and the fee again, once.
	for _, first := range []string{"status", "statement"} {
		before = v.holds("USD")
		p = pay("sent")
		v.fx.Decide(str(p["id"]), fx.Failed, 0)
		v.later(7 * time.Hour)
		credits := func(ctx context.Context) (int, error) {
			return v.svc.PollFXCredits(ctx, v.ck.now().Add(-14*24*time.Hour))
		}
		if first == "status" {
			v.job("returned", v.svc.FindReturnedPayouts, 1)
			v.job("its credit", credits, 0)
		} else {
			v.job("its credit", credits, 0)
			v.job("returned", v.svc.FindReturnedPayouts, 0)
		}
		v.job("once", credits, 0)
		if r := read(p); r["status"] != "failed" || r["failure_reason"] != "returned" || v.holds("USD") != before {
			t.Fatalf("returned, %s first: %v, USD %d, want %d", first, r, v.holds("USD"), before)
		}
		ev := v.delivered()
		if e := ev["international.payout.failed"]; len(e) != 1 || e[0]["reason"] != "returned" || len(ev["international.credit.received"]) != 0 {
			t.Fatalf("returned, %s first: %v", first, ev)
		}
		v.balanced("returned, " + first + " first")
	}

	// The money is back on the statement, and the provider still calls the payment sent: the platform
	// waits a day for it to say so, and then leaves the credit to operations.
	before = v.holds("USD")
	p = pay("sent")
	v.fx.Decide(str(p["id"]), fx.Failed, 0)
	v.fx.Decide(str(p["id"]), fx.Sent, 0)
	statement := func(ctx context.Context) (int, error) {
		return v.svc.PollFXCredits(ctx, v.ck.now().Add(-14*24*time.Hour))
	}
	if _, err := statement(ctx); err == nil || !strings.Contains(err.Error(), "seems to have come back") {
		t.Fatalf("a return the provider does not know of: %v", err)
	}
	v.later(25 * time.Hour)
	v.job("a day later", statement, 0)
	es, err := v.svc.OpenExceptions(ctx, payments.PlatformTenant)
	if err != nil || len(es) != 1 || es[0]["kind"] != "unapplied_fx_credit" || !strings.HasPrefix(str(es[0]["reference"]), "memfx/TRANSFER-") || v.holds("USD") != before-50_00-fee {
		t.Fatalf("left to operations: %v %v", es, err)
	}
	if err := v.svc.DecideCredit(ctx, "memfx", strings.TrimPrefix(str(es[0]["reference"]), "memfx/"), "credited", v.merchant, "o banco confirmou a devolução", "ana"); err != nil || v.holds("USD") != before-fee {
		t.Fatalf("given back by hand: %v, USD %d", err, v.holds("USD"))
	}
	v.balanced("a return decided by hand")
	v.delivered()

	// What is refused before anything moves.
	for name, change := range map[string]map[string]any{
		"a long reference": {"reference": strings.Repeat("x", 36)}, "nothing": {"amount": "0"}, "more than there is": {"amount": "90000.00"}, "a currency nobody pays": {"currency": "JPY"},
	} {
		wrong := maps.Clone(order)
		maps.Copy(wrong, change)
		if v.call("POST", "/v1/international/payouts", wrong, 422); v.holds("USD") != before-fee {
			t.Fatalf("%s: moved money", name)
		}
	}

	// The same key again, and another merchant's payment.
	_, p = v.callWithKey("pagto-0001", "POST", "/v1/international/payouts", order, 201)
	v.exec(`DELETE FROM idempotency_keys`)
	if _, r := v.callWithKey("pagto-0001", "POST", "/v1/international/payouts", order, 201); r["id"] != p["id"] {
		t.Fatalf("the same key: %v, %v", p, r)
	}
	ph, _ := enrolledPhone(t, v.stack)
	ph.login(t)
	if code, _ := ph.do("GET", "/v1/international/payouts/"+str(p["id"]), nil); code != 404 {
		t.Fatalf("another merchant's payment: HTTP %d", code)
	}
	v.call("GET", "/v1/crypto/withdrawals/"+str(p["id"]), nil, 404) // it is a payment, not a withdrawal

	// Money with a reference nobody has is raised once, and decided by a person.
	open := func(kind string) (refs []string) {
		t.Helper()
		es, err := v.svc.OpenExceptions(ctx, payments.PlatformTenant)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range es {
			if e["kind"] == kind {
				refs = append(refs, str(e["reference"]))
			}
		}
		return refs
	}
	mine, stray := v.fx.SimulateCredit("USD", "loja do ze", "Client LLC", 70_00), v.fx.SimulateCredit("EUR", "", "", 12_34)
	for range 2 {
		if n, err := v.svc.PollFXCredits(ctx, v.ck.now().Add(-14*24*time.Hour)); n != 0 || err != nil {
			t.Fatalf("credits for nobody: %d %v", n, err)
		}
	}
	if refs := open("unapplied_fx_credit"); !slices.Equal(refs, []string{"memfx/" + mine.ID, "memfx/" + stray.ID}) && !slices.Equal(refs, []string{"memfx/" + stray.ID, "memfx/" + mine.ID}) {
		t.Fatalf("raised: %v", refs)
	}
	v.verify("credits for nobody")
	run, err := v.svc.ReconcileCustody(ctx, v.ck.now())
	if err != nil || len(run.Exceptions) != 2 || run.Exceptions[0].Kind != "unapplied_fx_credit" || run.Exceptions[1].Kind != "unapplied_fx_credit" || len(open("unapplied_fx_credit")) != 2 {
		t.Fatalf("the night's comparison knows them: %v %+v", err, run)
	}
	before = v.holds("USD")
	for name, err := range map[string]error{
		"nobody named": v.svc.DecideCredit(ctx, "memfx", mine.ID, "credited", "", "nota", "ana"),
		"no reason":    v.svc.DecideCredit(ctx, "memfx", mine.ID, "returned", "", "", "ana"),
		"no such act":  v.svc.DecideCredit(ctx, "memfx", mine.ID, "kept", v.merchant, "nota", "ana"),
	} {
		if !errors.Is(err, payments.ErrInvalid) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if err := v.svc.DecideCredit(ctx, "memfx", mine.ID, "credited", v.merchant, "o pagador confirmou a loja", "ana"); err != nil || v.holds("USD") != before+70_00 {
		t.Fatalf("credited: %v, USD %d", err, v.holds("USD"))
	}
	if err := v.svc.DecideCredit(ctx, "memfx", mine.ID, "returned", "", "engano", "ana"); !errors.Is(err, payments.ErrConflict) {
		t.Fatalf("decided twice: %v", err)
	}
	if ev := v.delivered(); len(ev["international.credit.received"]) != 1 {
		t.Fatalf("%v", ev)
	}
	v.fx.Fund("EUR", -12_34) // the operator sent it back at the provider
	if err := v.svc.DecideCredit(ctx, "memfx", stray.ID, "returned", "", "sem identificação", "ana"); err != nil || len(open("unapplied_fx_credit")) != 0 {
		t.Fatalf("returned: %v, open %v", err, open("unapplied_fx_credit"))
	}
	if err := v.svc.DecideCredit(ctx, "memfx", stray.ID, "credited", v.merchant, "engano", "ana"); !errors.Is(err, payments.ErrConflict) {
		t.Fatalf("credited after it was returned: %v", err)
	}
	if err := v.svc.DecideCredit(ctx, "memfx", "nope", "returned", "", "nota", "ana"); !errors.Is(err, payments.ErrNotFound) {
		t.Fatalf("an unknown credit: %v", err)
	}
	v.balanced("credits decided")
}

// Payments made in crypto: late confirmations, replaced transactions, sales that fail, and coins
// nobody waited for.
func TestCryptoPaymentOutcomes(t *testing.T) {
	v := newVenues(t)
	ctx := t.Context()
	type due struct {
		network, address, memo string
		units                  int64
	}
	open := func(amount int64) (string, due) {
		t.Helper()
		id, _ := charge(t, v.stack, v.merchant, amount, nil)
		var d due
		if err := v.pool.QueryRow(ctx, `SELECT network, address, memo, units FROM crypto_charges WHERE payment_intent_id = $1`, id).Scan(&d.network, &d.address, &d.memo, &d.units); err != nil {
			t.Fatal(err)
		}
		return id, d
	}
	is := func(step, id, payment, chargeStatus string) map[string]any {
		t.Helper()
		pi := v.intent(id)
		if a, _ := pi["latest_attempt"].(map[string]any); pi["status"] != payment || a["status"] != chargeStatus {
			t.Fatalf("%s: %v, want %s and %s", step, pi, payment, chargeStatus)
		}
		return pi
	}
	const net = 98_50 // of R$ 100,00

	// Paid in time, confirmed after the quote ran out: the price stands. Nobody can cancel it.
	before := v.wallet()
	id, d := open(100_00)
	x := v.exchange.SimulateUnconfirmed("USDT", d.network, d.address, d.memo, d.units)
	v.job("not confirmed", v.svc.PollCryptoDeposits, 0)
	pi := is("not confirmed", id, "processing", "confirming")
	if pi["latest_attempt"].(map[string]any)["txid"] != x.TxID || pi["next_action"] != nil {
		t.Fatalf("not confirmed: %v", pi)
	}
	if e := v.delivered()["payment_intent.processing"]; len(e) != 1 || e[0]["reason"] != "confirming" {
		t.Fatalf("%v", e)
	}
	v.call("POST", "/v1/payment-intents/"+id+"/cancel", map[string]any{"reason": "requested_by_customer"}, 409)
	v.later(40 * time.Minute)
	v.job("still not confirmed", v.svc.PollCryptoDeposits, 0)
	expire := func(ctx context.Context) (int, error) { return v.svc.ExpireCryptoCharges(ctx, v.ck.now()) }
	v.job("its quote does not end", expire, 0)
	v.exchange.Confirm(x.ID, false)
	v.job("confirmed", v.svc.PollCryptoDeposits, 1)
	is("confirmed", id, "captured", "paid")
	if v.wallet() != before+net {
		t.Fatalf("confirmed late: %d, want %d more", v.wallet()-before, net)
	}
	v.balanced("a late confirmation")

	// The customer's wallet replaced the transaction with one that pays a higher fee.
	id, d = open(100_00)
	x = v.exchange.SimulateUnconfirmed("USDT", d.network, d.address, d.memo, d.units)
	v.job("not confirmed", v.svc.PollCryptoDeposits, 0)
	v.later(20 * time.Minute)
	x = v.exchange.Confirm(x.ID, true)
	v.job("replaced", v.svc.PollCryptoDeposits, 1)
	if pi = is("replaced", id, "captured", "paid"); pi["latest_attempt"].(map[string]any)["txid"] != x.TxID {
		t.Fatalf("the transaction that arrived is %s: %v", x.TxID, pi)
	}
	v.balanced("a replaced transaction")

	// One the network never confirms is given up after three days.
	id, d = open(100_00)
	v.exchange.SimulateUnconfirmed("USDT", d.network, d.address, d.memo, d.units)
	v.job("not confirmed", v.svc.PollCryptoDeposits, 0)
	v.later(71 * time.Hour)
	v.job("two days", expire, 0)
	v.later(3 * time.Hour)
	v.job("three days", expire, 1)
	is("given up", id, "canceled", "expired")
	v.delivered()

	// The coins arrived and the sale fails: refused, never received, or without an answer. The
	// payment goes on until they are sold, once, at the price the customer paid.
	for _, tc := range []struct {
		name          string
		trouble       exchange.Trouble
		after         time.Duration
		orders, again int
	}{
		{"refused", exchange.Refuse, 61 * time.Second, 0, 1},
		{"no answer", exchange.LoseAnswer, 61 * time.Second, 1, 0},
		{"never received", exchange.LoseAsking, 122 * time.Second, 0, 1},
	} {
		before = v.wallet()
		id, _ = open(100_00)
		v.exchange.Next(tc.trouble)
		v.call("POST", "/v1/sandbox/crypto/payments/"+id, nil, 200)
		is(tc.name, id, "processing", "selling")
		if v.wallet() != before {
			t.Fatalf("%s: the merchant was credited", tc.name)
		}
		v.verify("a sale, " + tc.name)
		v.job(tc.name+", a moment later", v.svc.ResumeCryptoSales, 0)
		v.job("its quote does not end", expire, 0)
		v.later(tc.after)
		v.job(tc.name+", later", v.svc.ResumeCryptoSales, 1)
		if pi = is(tc.name, id, "captured", "paid"); pi["receipt"] == nil || v.wallet() != before+net || v.exchange.Orders(id) != tc.orders || v.exchange.Orders(id+"-2") != tc.again {
			t.Fatalf("%s: wallet %+d, orders %d and %d, %v", tc.name, v.wallet()-before, v.exchange.Orders(id), v.exchange.Orders(id+"-2"), pi)
		}
		if ev := v.delivered(); len(ev["payment_intent.captured"]) != 1 {
			t.Fatalf("%s: %v", tc.name, ev)
		}
		v.balanced("a sale, " + tc.name)
	}

	// Half of the coins sell: the merchant is credited in full, and the platform keeps the rest.
	before = v.wallet()
	id, _ = open(100_00)
	v.exchange.Next(exchange.Half)
	v.call("POST", "/v1/sandbox/crypto/payments/"+id, nil, 200)
	is("half", id, "captured", "paid")
	if v.wallet() != before+net {
		t.Fatalf("half: %d", v.wallet()-before)
	}
	v.balanced("half a sale")

	// Too little to sell at the venue: paid all the same.
	before = v.wallet()
	id, _ = open(5_00)
	v.call("POST", "/v1/sandbox/crypto/payments/"+id, nil, 200)
	is("too little to sell", id, "captured", "paid")
	if v.wallet() != before+4_93 || v.exchange.Orders(id) != 0 {
		t.Fatalf("too little to sell: %d", v.wallet()-before)
	}
	v.balanced("too little to sell")

	// The platform stops before it books the deposit, and before it credits the merchant.
	for what, stop := range map[string]struct {
		when, charge string
		job          func(context.Context) (int, error)
	}{
		"before the deposit": {"WHEN (NEW.type = 'crypto_deposit')", "confirming", v.svc.ResumeDeposits},
		"before the credit":  {"WHEN (NEW.type = 'crypto_settle')", "selling", v.svc.ResumeCryptoSales},
	} {
		before = v.wallet()
		id, _ = open(100_00)
		end := v.interruptions("INSERT", "journals", stop.when)
		v.call("POST", "/v1/sandbox/crypto/payments/"+id, nil, 200)
		is(what, id, "processing", stop.charge)
		end()
		v.later(61 * time.Second)
		v.job("stopped "+what, stop.job, 1)
		is("stopped "+what, id, "captured", "paid")
		if v.wallet() != before+net || v.exchange.Orders(id) != 1 {
			t.Fatalf("stopped %s: %d, orders %d", what, v.wallet()-before, v.exchange.Orders(id))
		}
		v.balanced("stopped " + what)
	}
	v.delivered()

	// The venue cannot be read when the quote runs out: the payment waits, for it was made in time.
	before = v.wallet()
	id, d = open(100_00)
	v.exchange.Down(true)
	v.exchange.SimulateDeposit("USDT", d.network, d.address, d.memo, d.units)
	v.later(16 * time.Minute)
	v.job("unreadable", v.svc.PollCryptoDeposits, 0)
	v.job("unreadable", expire, 0)
	is("unreadable", id, "requires_action", "pending")
	v.exchange.Down(false)
	v.job("readable", v.svc.PollCryptoDeposits, 1)
	is("readable", id, "captured", "paid")
	if v.wallet() != before+net {
		t.Fatalf("readable: %d", v.wallet()-before)
	}

	// Nobody pays: the quote ends with a reading after its time, and the payment is canceled. The
	// coins that come after all are operations', and the merchant's when the customer agrees.
	id, d = open(100_00)
	v.later(16 * time.Minute)
	v.job("not read since", expire, 0)
	v.job("nothing came", v.svc.PollCryptoDeposits, 0)
	v.job("not paid", expire, 1)
	is("not paid", id, "canceled", "expired")
	v.delivered()
	late := v.exchange.SimulateDeposit("USDT", d.network, d.address, d.memo, d.units)
	stray := v.exchange.SimulateDeposit("USDT", d.network, d.address, d.memo, 1_234_567)
	for range 2 {
		v.job("too late", v.svc.PollCryptoDeposits, 0)
	}
	is("too late", id, "canceled", "late")
	raised := func() (refs []string) {
		t.Helper()
		es, err := v.svc.OpenExceptions(ctx, payments.PlatformTenant)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range es {
			refs = append(refs, str(e["kind"])+" "+str(e["reference"]))
		}
		slices.Sort(refs)
		return refs
	}
	want := []string{"unapplied_crypto_deposit simex/" + late.ID, "unapplied_crypto_deposit simex/" + stray.ID}
	slices.Sort(want)
	if got := raised(); !slices.Equal(got, want) {
		t.Fatalf("raised: %v, want %v", got, want)
	}
	for name, err := range map[string]error{
		"nobody named": v.svc.DecideDeposit(ctx, "simex", stray.ID, "credited", "", "nota", "ana"),
		"no reason":    v.svc.DecideDeposit(ctx, "simex", stray.ID, "returned", "", "", "ana"),
		"no such act":  v.svc.DecideDeposit(ctx, "simex", stray.ID, "kept", v.merchant, "nota", "ana"),
	} {
		if !errors.Is(err, payments.ErrInvalid) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	coins := v.holds("USDT")
	if err := v.svc.DecideDeposit(ctx, "simex", late.ID, "credited", "", "o cliente concordou", "ana"); err != nil || v.holds("USDT") != coins+d.units {
		t.Fatalf("credited: %v, USDT %d", err, v.holds("USDT"))
	}
	if ev := v.delivered(); len(ev["crypto.deposit.credited"]) != 1 || ev["crypto.deposit.credited"][0]["txid"] != late.TxID {
		t.Fatalf("%v", ev)
	}
	if err := v.svc.DecideDeposit(ctx, "simex", late.ID, "returned", "", "engano", "ana"); !errors.Is(err, payments.ErrConflict) {
		t.Fatalf("decided twice: %v", err)
	}
	v.exchange.Fund("USDT", -1_234_567) // the operator sent it back at the venue
	if err := v.svc.DecideDeposit(ctx, "simex", stray.ID, "returned", "", "devolvido ao remetente", "ana"); err != nil {
		t.Fatal(err)
	}
	if got := raised(); len(got) != 0 {
		t.Fatalf("still open: %v", got)
	}
	v.balanced("deposits decided")

	// Compliance releases a held payment, and the venue refuses the sale: the job makes it. The
	// platform had stopped while it was being held.
	before = v.wallet()
	id, _ = open(100_00)
	end := v.interruptions("INSERT", "journals", "WHEN (NEW.type = 'compliance_hold')")
	v.call("POST", "/v1/sandbox/crypto/payments/"+id, map[string]any{"from": "TSanctionedTestAddressForSandbox12"}, 200)
	is("being held", id, "processing", "confirming")
	var deposit string
	if err := v.pool.QueryRow(ctx, `SELECT deposit_id FROM crypto_deposits WHERE matched_to = $1`, id).Scan(&deposit); err != nil {
		t.Fatal(err)
	}
	if err := v.svc.DecideDeposit(ctx, "simex", deposit, "credited", v.merchant, "nota", "ana"); !errors.Is(err, payments.ErrConflict) {
		t.Fatalf("decided before it was screened: %v", err)
	}
	end()
	v.later(61 * time.Second)
	v.job("held", v.svc.ResumeDeposits, 1)
	is("held", id, "processing", "held")
	if err := v.svc.DecideDeposit(ctx, "simex", deposit, "returned", "", "nota", "ana"); !errors.Is(err, payments.ErrConflict) {
		t.Fatalf("decided while compliance holds it: %v", err)
	}
	v.balanced("held")
	v.later(4 * 24 * time.Hour)
	v.job("a held payment does not end", expire, 0)
	var held string
	for _, c := range openCases(t, v.stack) {
		if c["payment_intent_id"] == id {
			held = str(c["id"])
		}
	}
	v.exchange.Next(exchange.Refuse)
	v.callAs(v.complianceKey(), "POST", "/v1/compliance/cases/"+held+"/decision", map[string]any{"action": "release", "note": "endereço parecido, não é o da lista"}, 200)
	is("released", id, "processing", "selling")
	v.later(61 * time.Second)
	v.job("released", v.svc.ResumeCryptoSales, 1)
	is("sold", id, "captured", "paid")
	if v.wallet() != before+net {
		t.Fatalf("released: %d", v.wallet()-before)
	}
	if err := v.svc.DecideDeposit(ctx, "simex", deposit, "returned", "", "nota", "ana"); !errors.Is(err, payments.ErrConflict) {
		t.Fatalf("decided after it paid a sale: %v", err)
	}
	v.balanced("released, refused, and sold")
}

// jumpy is a broker whose prices move while an order is on its way.
type jumpy struct {
	*brokerage.Memory
	to string
}

func (j *jumpy) Place(ctx context.Context, o brokerage.Order) (brokerage.Execution, error) {
	if j.to != "" {
		j.SetPrice("PETR4", j.to)
	}
	return j.Memory.Place(ctx, o)
}

// Orders at B3.
func TestInvestmentOutcomes(t *testing.T) {
	market := &jumpy{Memory: brokerage.NewMemory()}
	v := newVenues(t, func(d *payments.Deps) { d.Broker = market })
	v.fund()
	ctx := t.Context()
	v.call("PUT", "/v1/investments/profile", map[string]any{"merchant_id": v.merchant, "answers": map[string]any{"horizon": 2, "tolerance": 2, "experience": 1}}, 200)
	ask := func(side string, quantity int64) map[string]any {
		return map[string]any{"merchant_id": v.merchant, "ticker": "PETR4", "side": side, "quantity": quantity}
	}
	place := func(side string, quantity int64, want string, ts ...brokerage.Trouble) map[string]any {
		t.Helper()
		market.Next(ts...)
		_, o := v.call("POST", "/v1/investments/orders", ask(side, quantity), 201)
		if o["status"] != want {
			t.Fatalf("%s %d %v: %v, want %s", side, quantity, ts, o, want)
		}
		return o
	}
	position := func() (quantity, cost int64) {
		t.Helper()
		ps := v.get("/v1/investments/positions?merchant_id=" + v.merchant)["positions"].([]any)
		if len(ps) == 0 {
			return 0, 0
		}
		p := ps[0].(map[string]any)
		return num(p["quantity"]), num(p["cost"])
	}
	order := func(o map[string]any) map[string]any {
		t.Helper()
		for _, x := range v.get("/v1/investments/positions?merchant_id=" + v.merchant)["orders"].([]any) {
			if x := x.(map[string]any); x["id"] == o["id"] {
				return x
			}
		}
		t.Fatalf("no order %v", o["id"])
		return nil
	}
	has := func(step string, wallet, quantity, cost int64) {
		t.Helper()
		if q, c := position(); v.wallet() != wallet || q != quantity || c != cost {
			t.Fatalf("%s: wallet %d, want %d; %d shares, want %d; cost %d, want %d", step, v.wallet(), wallet, q, quantity, c, cost)
		}
		v.verify(step)
	}

	// The whole lot was bought and the answer lost. The fraction is not placed, for nobody knows
	// what became of the lot. What the order may cost is set aside meanwhile.
	start := v.wallet()
	o := place("buy", 150, "processing", brokerage.LoseAnswer)
	if num(o["total"]) <= 5775_00 || num(o["total"]) > 5775_00*103/100 || o["partial"] != false || o["price"] != nil {
		t.Fatalf("no answer: %v", o)
	}
	has("no answer", start-num(o["total"]), 0, 0)
	v.job("a moment later", v.svc.ResumeInvestments, 0)
	v.later(61 * time.Second)
	v.job("a minute later", v.svc.ResumeInvestments, 1)
	o = order(o)
	cost := int64(3850_00) + brokerage.Fees(3850_00)
	if o["status"] != "executed" || o["partial"] != true || num(o["quantity"]) != 100 || num(o["total"]) != cost || o["price"] != "38.5000" || len(o["legs"].([]any)) != 1 || market.Orders() != 1 {
		t.Fatalf("found out: %v, %d orders", o, market.Orders())
	}
	has("found out", start-cost, 100, cost)
	if e := v.told("investment.order.executed", str(o["id"])); num(e["quantity"]) != 100 || e["partial"] != true {
		t.Fatalf("%v", e)
	}

	// Refused, and never received: the wallet has it all again.
	before := v.wallet()
	if _, r := v.call("POST", "/v1/investments/orders", ask("buy", 100_000), 422); r["code"] != "insufficient_funds" {
		t.Fatalf("more than the wallet has: %v", r)
	}
	o = place("buy", 10, "failed", brokerage.Refuse)
	if o["failure_reason"] != "refused" || num(o["total"]) != 0 {
		t.Fatalf("refused: %v", o)
	}
	has("refused", before, 100, cost)
	if e := v.told("investment.order.failed", str(o["id"])); e["reason"] != "refused" {
		t.Fatalf("%v", e)
	}
	o = place("buy", 10, "processing", brokerage.LoseAsking)
	v.later(61 * time.Second)
	v.job("it may still arrive", v.svc.ResumeInvestments, 0)
	v.later(61 * time.Second)
	v.job("it never arrived", v.svc.ResumeInvestments, 1)
	if o = order(o); o["status"] != "failed" || o["failure_reason"] != "not_received" {
		t.Fatalf("never arrived: %v", o)
	}
	has("never arrived", before, 100, cost)
	v.delivered()

	// The market jumps while a purchase is on its way: what is missing leaves the wallet too, and
	// what the wallet does not have the merchant owes.
	market.to = "50.00"
	o = place("buy", 40, "executed")
	more := int64(2000_00) + brokerage.Fees(2000_00)
	if num(o["total"]) != more || o["price"] != "50.0000" {
		t.Fatalf("a jump: %v", o)
	}
	has("a jump", before-more, 140, cost+more)
	before, cost, market.to = before-more, cost+more, ""

	// Sales: the shares leave the position when the order is placed, and come back when it fails.
	place("sell", 40, "failed", brokerage.Refuse)
	has("a refused sale", before, 140, cost)
	o = place("sell", 101, "executed", brokerage.None, brokerage.Refuse)
	if o["partial"] != true || num(o["quantity"]) != 100 {
		t.Fatalf("one part of a sale: %v", o)
	}
	sold := num(o["total"])
	kept := cost*101/140/101 + cost - cost*101/140 // the share that did not sell, and the 39 that stayed
	has("one part of a sale", before, 40, kept)
	o = place("buy", 100, "executed")
	before, cost = before-num(o["total"]), kept+num(o["total"])
	has("bought again", before, 140, cost)
	v.delivered()
	o = place("sell", 140, "processing", brokerage.None, brokerage.LoseAnswer)
	has("a sale without an answer", before, 0, 0)
	if _, r := v.call("POST", "/v1/investments/orders", ask("sell", 1), 422); r["code"] != "insufficient_funds" {
		t.Fatalf("the shares were sold twice: %v", r)
	}
	v.later(61 * time.Second)
	v.job("a sale's answer", v.svc.ResumeInvestments, 1)
	if o = order(o); o["status"] != "executed" || o["partial"] != false || num(o["quantity"]) != 140 || len(o["legs"].([]any)) != 2 {
		t.Fatalf("sold: %v", o)
	}
	has("sold", before, 0, 0)
	if n, err := v.svc.SettleInvestments(ctx, v.ck.now().AddDate(0, 0, 7)); err != nil || n != 5 {
		t.Fatalf("settled %d: %v", n, err)
	}
	has("settled", before+sold+num(o["total"]), 0, 0)

	// The platform stops while it books a purchase.
	before = v.wallet()
	end := v.interruptions("INSERT", "journals", "WHEN (NEW.idempotency_key LIKE 'invest_buy:%')")
	o = place("buy", 10, "processing")
	end()
	v.later(61 * time.Second)
	v.job("stopped halfway", v.svc.ResumeInvestments, 1)
	o = order(o)
	has("stopped halfway", before-num(o["total"]), 10, num(o["total"]))

	// The same Idempotency-Key is the same order, also at the same moment.
	before, orders := v.wallet(), market.Orders()
	codes, two := v.atOnce("ordem-0001", "/v1/investments/orders", ask("buy", 5))
	for i := range codes {
		if codes[i] != 201 && codes[i] != 409 { // 409: the first is still being answered
			t.Fatalf("two at once: %v %v", codes, two)
		}
	}
	v.exec(`DELETE FROM idempotency_keys`)
	_, o = v.callWithKey("ordem-0001", "POST", "/v1/investments/orders", ask("buy", 5), 201)
	if o["status"] != "executed" || market.Orders() != orders+1 {
		t.Fatalf("the same key: %v, %d orders", o, market.Orders()-orders)
	}
	has("the same key", before-num(o["total"]), 15, 0+num(o["total"])+func() int64 { _, c := position(); return c - num(o["total"]) }())
	v.exec(`DELETE FROM idempotency_keys`)
	v.callWithKey("ordem-0001", "POST", "/v1/investments/orders", ask("buy", 6), 422)

	// A purchase that cost more than was set aside, with nothing left in the wallet.
	left := v.wallet()
	v.execute(v.quoteFor("buy", "USDT", "", (left-400_00)*100/102))
	left = v.wallet()
	market.to = "90.00"
	o = place("buy", 7, "executed")
	if num(o["total"]) <= left {
		t.Fatalf("the jump must cost more than the wallet has: %v of %d", o["total"], left)
	}
	if owed := v.ledgerBalance(ledger.MerchantRecoverable(v.merchant)); v.wallet() != 0 || owed != num(o["total"])-left {
		t.Fatalf("owed %d, want %d; wallet %d", owed, num(o["total"])-left, v.wallet())
	}
	v.verify("a purchase the wallet could not pay")
}

// What no job can find out, a person does: the platform lists it, counts it, and books what they say.
func TestOperatorsSettleOutcomes(t *testing.T) {
	v := newVenues(t, func(c *payments.Config) { c.PlatformDocument = "22222222000191" }) // for the tax report
	ctx := t.Context()
	v.execute(v.quoteFor("buy", "BTC", "", 1000_00))
	v.call("POST", "/v1/sandbox/international/credits", map[string]any{"merchant_id": v.merchant, "currency": "USD", "amount": "500.00", "payer": "Client LLC"}, 200)
	v.call("PUT", "/v1/investments/profile", map[string]any{"merchant_id": v.merchant, "answers": map[string]any{"horizon": 2, "tolerance": 2, "experience": 1}}, 200)

	const address = "bc1qar0srrr7xfkvy5l643lydnw9re59gtzzwf5mdq"
	q := v.quoteFor("buy", "BTC", "", 350_00)
	v.exchange.Next(exchange.LoseAnswer)
	v.execute(q)
	lost := v.quoteFor("buy", "BTC", "", 200_00)
	v.exchange.Next(exchange.LoseAsking)
	v.execute(lost)
	v.exchange.Next(exchange.LoseAnswer)
	_, w := v.call("POST", "/v1/crypto/withdrawals", map[string]any{"merchant_id": v.merchant, "asset": "BTC", "network": "bitcoin", "address": address, "amount": "0.0005"}, 201)
	v.fx.Next(fx.LoseAnswer)
	_, p := v.call("POST", "/v1/international/payouts", map[string]any{"merchant_id": v.merchant, "currency": "USD", "amount": "50.00",
		"beneficiary": map[string]any{"name": "Acme Inc", "type": "business", "country": "US", "routing_number": "026009593", "account_number": "12345678"}}, 201)
	sale, _ := charge(t, v.stack, v.merchant, 100_00, nil)
	v.exchange.Next(exchange.LoseAnswer)
	v.call("POST", "/v1/sandbox/crypto/payments/"+sale, nil, 200)
	v.broker.Next(brokerage.None, brokerage.LoseAnswer)
	_, o := v.call("POST", "/v1/investments/orders", map[string]any{"merchant_id": v.merchant, "ticker": "MXRF11", "side": "buy", "quantity": 3}, 201)
	if o["status"] == "processing" {
		t.Fatalf("one part, executed: %v", o)
	}
	_, o = v.call("POST", "/v1/investments/orders", map[string]any{"merchant_id": v.merchant, "ticker": "MXRF11", "side": "buy", "quantity": 4}, 201)
	v.delivered()

	verdict := func(id string) payments.Verdict {
		return payments.Verdict{ID: id, Done: true, Ref: "REF-1", Note: "visto na conta da corretora", Actor: "ana"}
	}
	settle := func(x payments.Verdict, want string) {
		t.Helper()
		if got, err := v.svc.SettleOutcome(ctx, x); err != nil || got != want {
			t.Fatalf("%+v: %q, want %q (%v)", x, got, want, err)
		}
	}
	refused := func(name string, x payments.Verdict, want error) {
		t.Helper()
		if got, err := v.svc.SettleOutcome(ctx, x); !errors.Is(err, want) {
			t.Fatalf("%s: %q %v, want %v", name, got, err, want)
		}
	}

	// A moment after asking, the jobs are still at it.
	x := verdict(str(lost["id"]))
	x.Done = false
	refused("too early", x, payments.ErrConflict)
	if l, err := v.svc.OpenOutcomes(ctx); err != nil || len(l) != 0 {
		t.Fatalf("too early to bother a person: %v %v", l, err)
	}
	if m := v.metric("goonerspay_outcomes_unknown{"); m != "" {
		t.Fatalf("%q", m)
	}

	// Forty minutes later nobody has found out: the venues' APIs are down.
	v.later(40 * time.Minute)
	v.exec(`UPDATE conversions SET asked_at = asked_at - interval '40 minutes'`)
	v.exec(`UPDATE asset_transfers SET created_at = created_at - interval '40 minutes'`)
	v.exec(`UPDATE crypto_deposits SET resolved_at = resolved_at - interval '40 minutes'`)
	v.exec(`UPDATE investment_orders SET asked_at = asked_at - interval '40 minutes'`)
	l, err := v.svc.OpenOutcomes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	list := map[string]payments.OpenOutcome{}
	for _, x := range l {
		list[x.ID] = x
	}
	for id, want := range map[string][3]string{
		str(q["id"]):    {"conversion", "simex", str(q["id"])},
		str(lost["id"]): {"conversion", "simex", str(lost["id"])},
		str(w["id"]):    {"crypto_withdrawal", "simex", str(w["id"])},
		str(p["id"]):    {"international_payout", "memfx", str(p["id"])},
		sale:            {"crypto_sale", "simex", sale},
		str(o["id"]):    {"investment_order", "membroker", str(o["id"]) + "-0: 4 MXRF11"},
	} {
		if x := list[id]; x.Kind != want[0] || x.Venue != want[1] || !slices.Contains(x.LookFor, want[2]) || x.Merchant != v.merchant || x.What == "" {
			t.Fatalf("%s: %+v, want %v", id, x, want)
		}
	}
	if len(list) != 6 {
		t.Fatalf("%d in the list: %v", len(list), l)
	}
	for kind, n := range map[string]string{"conversion": "2", "crypto_withdrawal": "1", "international_payout": "1", "crypto_sale": "1", "investment_order": "1"} {
		if m := v.metric(`goonerspay_outcomes_unknown{kind="` + kind + `"}`); !strings.HasSuffix(m, " "+n) {
			t.Fatalf("%s: %q, want %s", kind, m, n)
		}
	}
	// The night's comparison says that open outcomes can explain a difference.
	run, err := v.svc.ReconcileCustody(ctx, v.ck.now())
	if err != nil || run.Status != "exceptions" || !strings.Contains(run.Exceptions[0].Detail, "have no outcome yet") {
		t.Fatalf("%v %+v", err, run)
	}

	// The month's tax report leaves out what has no outcome, and says so; last month's too, for the
	// first hours of a month.
	left := func() string {
		t.Helper()
		var l []string
		for _, at := range []time.Time{v.ck.now().Add(-3 * time.Hour), v.ck.now()} {
			rep, err := v.svc.BuildDeCripto(ctx, at)
			if err != nil {
				t.Fatal(err)
			}
			l = append(l, rep.Warnings...)
		}
		return strings.Join(l, "\n")
	}
	for _, id := range []string{str(q["id"]), str(lost["id"]), str(w["id"])} {
		if l := left(); !strings.Contains(l, id+" has no outcome yet") {
			t.Fatalf("%s is not in the report's warnings:\n%s", id, l)
		}
	}

	// What a verdict must say.
	x = verdict(str(q["id"]))
	refused("nothing said", x, payments.ErrInvalid)
	x.Executed, x.Reais = "50", 1
	refused("more than was ordered", x, payments.ErrInvalid)
	x.Note = ""
	refused("no note", x, payments.ErrInvalid)
	x = verdict(str(w["id"]))
	x.Ref = ""
	refused("no reference", x, payments.ErrInvalid)
	refused("something else", verdict("rf_01"), payments.ErrInvalid)
	refused("nothing we know", verdict("cv_01"), payments.ErrNotFound)

	// What the venues did, as the operator reads it there.
	fill, err := v.exchange.FindOrder(ctx, exchange.Order{ClientID: str(q["id"])})
	if err != nil {
		t.Fatal(err)
	}
	coins := v.holds("BTC")
	x = verdict(str(q["id"]))
	x.Ref, x.Executed, x.Reais, x.Fee = fill.OrderID, fmt.Sprintf("0.%08d", fill.BaseUnits), fill.QuoteUnits, fmt.Sprintf("%d.%02d", fill.FeeUnits/100, fill.FeeUnits%100)
	settle(x, "executed")
	if v.holds("BTC") != coins+num(q["asset_units"]) {
		t.Fatalf("BTC %d → %d, want %v more", coins, v.holds("BTC"), q["asset_units"])
	}
	refused("decided twice", x, payments.ErrConflict)
	before := v.wallet()
	x = verdict(str(lost["id"]))
	x.Done = false
	settle(x, "failed")
	if c := v.conversion(lost); c["failure_reason"] != "canceled" || v.wallet() != before+num(lost["total"]) {
		t.Fatalf("given back: %v, wallet %d → %d", c, before, v.wallet())
	}
	x = verdict(str(q["id"]))
	x.ID, x.Executed, x.Reais, x.Fee = sale, "18", 100_00, "100.00"
	refused("a fee as large as the trade", x, payments.ErrInvalid)
	x.Fee, x.Executed = "1", "1000"
	refused("more than was sold", x, payments.ErrInvalid)
	x = verdict(str(w["id"]))
	x.Fee = "-1"
	refused("a fee that is none", x, payments.ErrInvalid)
	x = verdict(str(o["id"]))
	x.Executed, x.Reais = "5", 1
	refused("more shares than were ordered", x, payments.ErrInvalid)
	sent, err := v.exchange.FindWithdrawal(ctx, exchange.Withdrawal{ClientID: str(w["id"])})
	if err != nil {
		t.Fatal(err)
	}
	x = verdict(str(w["id"]))
	x.Ref, x.TxID, x.Fee = sent.ID, sent.TxID, "0.0001"
	settle(x, "sent")
	if r := v.get("/v1/crypto/withdrawals/" + str(w["id"])); r["txid"] != sent.TxID {
		t.Fatalf("%v", r)
	}
	paid, err := v.fx.FindPayment(ctx, fx.Payment{ClientID: str(p["id"])})
	if err != nil {
		t.Fatal(err)
	}
	x = verdict(str(p["id"]))
	x.Ref = paid.ID
	settle(x, "sent")
	refused("sent twice", x, payments.ErrConflict)
	// A second payment, which the provider never made; first the operator copies the wrong number.
	v.fx.Next(fx.LoseAsking)
	_, p = v.call("POST", "/v1/international/payouts", map[string]any{"merchant_id": v.merchant, "currency": "USD", "amount": "50.00",
		"beneficiary": map[string]any{"name": "Acme Inc", "type": "business", "country": "US", "routing_number": "026009593", "account_number": "12345678"}}, 201)
	v.later(3 * time.Minute)
	usd := v.holds("USD")
	x = verdict(str(p["id"]))
	x.Ref = paid.ID
	refused("another payment's number", x, payments.ErrConflict)
	x.Done = false
	settle(x, "failed")
	if v.holds("USD") != usd+55_00 {
		t.Fatalf("given back: USD %d → %d", usd, v.holds("USD"))
	}
	if fill, err = v.exchange.FindOrder(ctx, exchange.Order{ClientID: sale}); err != nil {
		t.Fatal(err)
	}
	x = verdict(sale)
	x.Ref, x.Executed, x.Reais, x.Fee = fill.OrderID, fmt.Sprintf("%d.%06d", fill.BaseUnits/1e6, fill.BaseUnits%1e6), fill.QuoteUnits, fmt.Sprintf("%d.%02d", fill.FeeUnits/100, fill.FeeUnits%100)
	settle(x, "selling") // a job credits the merchant, for it knows the merchant's fee
	v.later(61 * time.Second)
	v.job("the sale", v.svc.ResumeCryptoSales, 1)
	if pi := v.intent(sale); pi["status"] != "captured" {
		t.Fatalf("%v", pi)
	}
	// The sale of a payment that the venue never made: the coins are offered again.
	again, _ := charge(t, v.stack, v.merchant, 100_00, nil)
	v.exchange.Next(exchange.LoseAsking)
	v.call("POST", "/v1/sandbox/crypto/payments/"+again, nil, 200)
	v.later(3 * time.Minute)
	x = verdict(again)
	x.Done = false
	settle(x, "selling")
	refused("nothing is asked now", x, payments.ErrConflict)
	v.later(61 * time.Second)
	if n, err := v.svc.ResumeCryptoSales(ctx); n != 1 || v.intent(again)["status"] != "captured" || v.exchange.Orders(again+"-2") != 1 {
		t.Fatalf("offered again: %d %v, %v", n, err, v.intent(again))
	}
	x = verdict(str(o["id"]))
	x.Part, x.Executed, x.Reais, x.Fee = 2, "4", 39_20, "0.02"
	refused("a part it does not have", x, payments.ErrInvalid)
	x.Part = 1
	settle(x, "executed")

	if l, err = v.svc.OpenOutcomes(ctx); err != nil || len(l) != 0 {
		t.Fatalf("still open: %v %v", l, err)
	}
	if l := left(); l != "" {
		t.Fatalf("the tax report still warns: %s", l)
	}
	var n int
	if err := v.pool.QueryRow(ctx, `SELECT count(*) FROM ops_audit WHERE action IN ('outcome.done', 'outcome.failed') AND actor = 'ana'`).Scan(&n); err != nil || n != 9 {
		t.Fatalf("%d in the audit trail: %v", n, err)
	}
	v.balanced("settled by operators")
}
