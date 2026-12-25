package e2e

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
)

// What a merchant owes, here a chargeback larger than its balance, comes out of its next credits
// before anything else: whoever asks for the money in the minute before the job collects it gets
// nothing that is spoken for, by whatever way out, and nothing is advanced to it meanwhile.
func TestWhatAMerchantOwesComesFirst(t *testing.T) {
	ctx := context.Background()
	st := newStack(t)
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "A")
	_, other := st.merchant(st.key)
	st.call("PUT", "/v1/investments/profile", map[string]any{"merchant_id": merchant, "answers": map[string]any{"horizon": 2, "tolerance": 2, "experience": 1}}, 200)
	pix := func(amount int64) {
		t.Helper()
		st.paidPix(map[string]any{"merchant_id": merchant, "amount": amount})
	}
	owes := func() int64 { return st.ledgerBalance(ledger.MerchantRecoverable(merchant)) }
	key := map[string]any{"type": "pix", "key_type": "email", "key": "loja@example.com"}

	// The merchant takes its money out, but for R$ 30,00. Then the customer gets the sale back.
	sale, _ := st.settled(merchant, terminal, 90_000)
	st.exec(`UPDATE merchants SET plan = plan || '{"instant": false}' WHERE id = $1`, merchant)
	st.settled(merchant, terminal, 20_000) // to come in a month
	st.call("POST", "/v1/payouts", map[string]any{"quote_id": st.quote(account, st.wallet(account)-3_000, 201)["id"]}, 201)
	advance := st.quote(account, 10_000, 201)
	st.chargeback("DEBT-1", sale, "consumer_dispute", 90_000)
	debt := int64(87_000)
	if b := st.balance(account); num(b["available"]) != 0 || num(b["owed"]) != debt || num(b["instant_eligible"]) != 0 || owes() != debt {
		t.Fatalf("after the chargeback: %v, owes %d", b, owes())
	}

	// Money comes in, and somebody is quick.
	for name, out := range map[string]func(){
		"a payout": func() {
			if q := st.quote(account, 1_000, 422); !strings.Contains(str(q["detail"]), "owes") {
				t.Errorf("a payout is refused with %v", q)
			}
		},
		"a transfer": func() {
			st.call("POST", "/v1/transfers", map[string]any{"from_account": account, "to_account": other, "amount": 1_000}, 422)
		},
		"a purchase of dollars": func() {
			_, q := st.call("POST", "/v1/conversions", map[string]any{"merchant_id": merchant, "side": "buy", "asset": "USD", "brl_amount": 5_000}, 201)
			st.call("POST", "/v1/conversions/"+str(q["id"])+"/execute", nil, 422)
		},
		"a purchase of shares": func() {
			st.call("POST", "/v1/investments/orders", map[string]any{"merchant_id": merchant, "ticker": "MXRF11", "side": "buy", "quantity": 1}, 422)
		},
		"a standing payout": func() {
			_, p := st.call("POST", "/v1/payout-schedules", map[string]any{"account_id": account, "frequency": "daily", "time": "18:00", "destination": key}, 201)
			if n, err := st.svc.RunPayoutSchedules(ctx, moment(t, p["next_payout_at"])); n != 0 || err != nil {
				t.Errorf("%d payouts of money that is spoken for: %v", n, err)
			}
			if last, _ := st.standing(merchant)["last_run"].(map[string]any); last["reason"] != "below_minimum" {
				t.Errorf("the standing payout: %v", last)
			}
		},
		"an advance quoted before": func() {
			st.call("POST", "/v1/payouts", map[string]any{"quote_id": advance["id"]}, 422)
		},
	} {
		pix(10_000)
		debt -= 10_000
		if b := st.balance(account); num(b["available"]) != 0 || num(b["owed"]) != debt {
			t.Fatalf("before %s: %v, want %d owed", name, b, debt)
		}
		out()
		if b := st.balance(account); num(b["available"]) != 0 || num(b["owed"]) != debt || owes() != debt || st.ledgerBalance(ledger.MerchantWallet(merchant)) != 0 {
			t.Fatalf("after %s: %v, owes %d, want %d", name, b, owes(), debt)
		}
	}
	if b := st.balance(account); num(b["pending"]) == 0 {
		t.Fatalf("an advance was paid to a merchant that owes: %v", b)
	}

	// Once it is covered, the rest is the merchant's, at once, and advances are back.
	pix(debt + 5_000)
	if b := st.balance(account); num(b["available"]) != 5_000 || num(b["owed"]) != 0 || num(b["instant_eligible"]) == 0 {
		t.Fatalf("with the debt covered: %v", b)
	}
	if p := st.quote(account, 5_001, 201); num(p["funding"].(map[string]any)["advanced"]) == 0 {
		t.Fatalf("a payout with an advance: %v", p)
	}
	_, p := st.call("POST", "/v1/payouts", map[string]any{"quote_id": st.quote(account, 5_000, 201)["id"]}, 201)
	if p["status"] != "paid" || owes() != 0 || st.wallet(account) != 0 {
		t.Fatalf("the payout of the rest: %v, owes %d, balance %v", p, owes(), st.balance(account))
	}
	if n, err := st.svc.RecoverShortfalls(ctx); n != 0 || err != nil {
		t.Fatalf("the job still found %d debts: %v", n, err)
	}
	st.verify("collected")
}

// Many ways out at the same moment, with a debt that takes nearly all: nobody gets what is spoken for.
func TestADebtAndManyAtOnce(t *testing.T) {
	st := newStack(t)
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "A")
	_, other := st.merchant(st.key)
	sale, _ := st.settled(merchant, terminal, 90_000)
	st.call("POST", "/v1/payouts", map[string]any{"quote_id": st.quote(account, st.wallet(account), 201)["id"]}, 201)
	st.chargeback("DEBT-2", sale, "consumer_dispute", 90_000)
	st.paidPix(map[string]any{"merchant_id": merchant, "amount": 91_000})

	done := make(chan int, 8)
	for range cap(done) {
		go func() {
			c, _ := st.call("POST", "/v1/transfers", map[string]any{"from_account": account, "to_account": other, "amount": 500}, 0)
			done <- c
		}()
	}
	passed := 0
	for range cap(done) {
		select {
		case c := <-done:
			if c == 201 {
				passed++
			} else if c != 422 {
				t.Errorf("a transfer was answered %d", c)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("a transfer never ended")
		}
	}
	owes := st.ledgerBalance(ledger.MerchantRecoverable(merchant))
	if passed != 2 || owes != 0 || st.wallet(account) != 0 {
		t.Fatalf("%d transfers of R$ 5,00 passed with R$ 10,00 free; owes %d, balance %d", passed, owes, st.wallet(account))
	}
	st.verify("many at once")
}
