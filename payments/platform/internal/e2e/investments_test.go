package e2e

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/api"
	"github.com/monolito123/Gooners/payments/platform/internal/brokerage"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
)

// What a person sees before an order at B3: its price, what it comes to, and why it cannot go in.
func TestBeforeAnOrder(t *testing.T) {
	broker := brokerage.NewMemory()
	st := newStack(t, func(d *payments.Deps) { d.Broker = broker })
	merchant, account := st.merchant(st.key)
	st.paidPix(map[string]any{"merchant_id": merchant, "amount": 9000_00})
	quote := func(ticker, query string, want int) map[string]any {
		t.Helper()
		_, q := st.call("GET", "/v1/investments/quotes/"+ticker+query, nil, want)
		return q
	}
	order := func(ticker, side string, quantity int64, want int) map[string]any {
		t.Helper()
		_, o := st.call("POST", "/v1/investments/orders", map[string]any{"merchant_id": merchant, "ticker": ticker, "side": side, "quantity": quantity}, want)
		return o
	}
	profile := func(answers ...int) {
		t.Helper()
		st.call("PUT", "/v1/investments/profile", map[string]any{"merchant_id": merchant, "answers": map[string]any{"horizon": answers[0], "tolerance": answers[1], "experience": answers[2]}}, 200)
	}
	code := func(p map[string]any, want string) {
		t.Helper()
		if p["code"] != want {
			t.Fatalf("%v, want %s", p, want)
		}
	}

	// Why an order cannot go in, each with what to do about it.
	code(order("PETR4", "buy", 150, 404), "investor_profile_missing")
	_, missing := st.call("GET", "/v1/investments/profile?merchant_id="+merchant, nil, 404)
	code(missing, "investor_profile_missing")
	profile(0, 0, 0)
	code(order("PETR4", "buy", 150, 409), "investor_profile_unsuitable")
	profile(2, 2, 1)
	for _, ticker := range []string{"ZZZZ3", "NOPE"} { // one nobody trades, and one that cannot be
		code(order(ticker, "buy", 1, 422), "unlisted_instrument")
		code(quote(ticker, "", 422), "unlisted_instrument")
	}
	for _, query := range []string{"?quantity=0", "?quantity=-1", "?quantity=1000001", "?quantity=abc", "?quantity=1.5", "?side=hold&quantity=1"} {
		code(quote("PETR4", query, 422), "invalid_request")
	}

	// The estimate is what the order then comes to, and what it takes from the wallet meanwhile.
	if q := quote("PETR4", "", 200); q["estimate"] != nil || q["market_open"] != true || q["opens_at"] != nil || len(str(q["at"])) != len("2026-12-23T17:32:00Z") {
		t.Fatalf("a price alone: %v", q)
	}
	buy := quote("PETR4", "?quantity=150", 200)["estimate"].(map[string]any)
	if buy["side"] != "buy" || num(buy["quantity"]) != 150 || num(buy["gross"]) != 5775_00 || num(buy["fees"]) != 1_74 || num(buy["total"]) != 5776_74 || num(buy["set_aside"]) != 5892_24 {
		t.Fatalf("buying 150: %v", buy)
	}
	start := st.wallet(account)
	broker.Next(brokerage.LoseAnswer)
	if o := order("PETR4", "buy", 150, 201); o["status"] != "processing" || num(o["total"]) != num(buy["set_aside"]) || start-st.wallet(account) != num(buy["set_aside"]) {
		t.Fatalf("set aside: %v, want %v", o, buy["set_aside"])
	}
	if o := order("PETR4", "buy", 100, 422); o["code"] != "insufficient_funds" {
		t.Fatalf("with the money set aside: %v", o)
	}
	st.exec(`UPDATE investment_orders SET asked_at = asked_at - interval '5 minutes', updated_at = updated_at - interval '5 minutes'`)
	if n, err := st.svc.ResumeInvestments(t.Context()); err != nil || n != 1 {
		t.Fatalf("resumed %d: %v", n, err)
	}
	_, pf := st.call("GET", "/v1/investments/positions?merchant_id="+merchant, nil, 200)
	first := pf["orders"].([]any)[0].(map[string]any)
	if pf["available"] != true || first["status"] != "executed" || first["settles_on"] != buy["settles_on"] {
		t.Fatalf("positions: %v, estimated %v", pf, buy)
	}
	sell := quote("PETR4", "?side=sell&quantity=50", 200)["estimate"].(map[string]any)
	if o := order("PETR4", "sell", 50, 201); num(o["total"]) != num(sell["total"]) || num(o["total"]) != 1924_42 || sell["set_aside"] != nil || o["settles_on"] != sell["settles_on"] {
		t.Fatalf("selling 50: %v, estimated %v", o, sell)
	}

	// A unit trades in hundreds, its rest on the fractional market, and a code may hold a digit:
	// the broker refuses what does not fit its lots.
	for ticker, quantity := range map[string]int64{"KLBN11": 150, "B3SA3": 3} {
		if o := order(ticker, "buy", quantity, 201); o["status"] != "executed" || num(o["quantity"]) != quantity {
			t.Fatalf("%s: %v", ticker, o)
		}
	}

	// Outside B3's session, production says when it opens, and what an order would come to then.
	saturday := time.Date(2026, 10, 31, 15, 0, 0, 0, time.UTC)
	closed := *st
	closed.api = production(t, st, saturday, broker)
	_, q := closed.call("GET", "/v1/investments/quotes/PETR4?quantity=1", nil, 200)
	if e := q["estimate"].(map[string]any); q["market_open"] != false || q["opens_at"] != "2026-11-03T13:00:00Z" || e["settles_on"] != "2026-11-05" { // Monday is a holiday
		t.Fatalf("on a Saturday: %v", q)
	}
	_, o := closed.call("POST", "/v1/investments/orders", map[string]any{"merchant_id": merchant, "ticker": "PETR4", "side": "buy", "quantity": 1}, 409)
	if code(o, "market_closed"); o["detail"] != "B3 is closed: it opens at 2026-11-03T13:00:00Z" {
		t.Fatalf("an order on a Saturday: %v", o)
	}

	// A platform without a broker still lists what there is.
	closed.api = production(t, st, saturday, nil)
	if _, pf := closed.call("GET", "/v1/investments/positions?merchant_id="+merchant, nil, 200); pf["available"] != false || len(pf["positions"].([]any)) != 3 {
		t.Fatalf("without a broker: %v", pf)
	}
	_, p := closed.call("GET", "/v1/investments/quotes/PETR4", nil, 503)
	code(p, "not_configured")
	st.verifyLedger("shares")
}

// production is the address of the same platform as it runs outside the sandbox, at a time.
func production(t *testing.T, st *stack, now time.Time, broker brokerage.Broker) string {
	t.Helper()
	svc := payments.New(payments.Config{Env: "production", Now: func() time.Time { return now }}, payments.Deps{Pool: st.pool, Ledger: st.ledger, Vault: st.vault, Broker: broker})
	srv := httptest.NewServer(api.New(api.Config{Env: "sandbox"}, svc, st.pool, nil).Handler())
	t.Cleanup(srv.Close)
	return srv.URL
}
