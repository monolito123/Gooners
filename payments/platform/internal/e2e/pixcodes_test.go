package e2e

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/pkg/apipix"
	"github.com/monolito123/Gooners/payments/platform/pkg/brcode"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// pays has a customer pay a static code with this txid, or the platform's key itself without one.
func (st *stack) pays(txid, valor string) (e2e string) {
	st.t.Helper()
	return str(st.pspControl("/sim/pix", map[string]any{"txid": txid, "valor": valor})["endToEndId"])
}

// quietly is pays when the bank's notification is lost.
func (st *stack) quietly(txid, valor string) (e2e string) {
	st.t.Helper()
	return str(st.pspControl("/sim/pix?webhook=false", map[string]any{"txid": txid, "valor": valor})["endToEndId"])
}

// salesBy are a merchant's sales paid with one static code, the last one first.
func (st *stack) salesBy(merchant, txid string) (out []map[string]any) {
	st.t.Helper()
	_, list := st.call("GET", "/v1/payment-intents?merchant_id="+merchant+"&txid="+url.QueryEscape(txid), nil, 200)
	for _, p := range list["data"].([]any) {
		out = append(out, p.(map[string]any))
	}
	return out
}

// Static Pix codes (docs/05 §2.3): a phone makes them without a connection, or the shop prints one
// for its counter. Every Pix to one is a sale of its shop, whatever amount was paid.
func TestStaticPixCodes(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	_, m := st.call("POST", "/v1/merchants", map[string]any{
		"legal": map[string]any{"document": map[string]any{"type": "cnpj", "number": cnpj("112223330001")}, "legal_name": "Padaria Ltda", "trade_name": "Padaria São João & Filhos", "mcc": "5462", "city": "São José do Rio Preto"},
		"plan":  map[string]any{"CreditBps": 319, "DebitBps": 137, "InstallmentBps": 499, "PixBps": 100, "Tier": "A", "Instant": true},
	}, 201)
	merchant, account := str(m["id"]), str(m["account_id"])
	other, _, _ := st.tiered(cnpj("223334440001"), "A")

	_, c := st.call("GET", "/v1/merchants/"+merchant+"/pix-code", nil, 200)
	counter := str(c["txid_prefix"])
	if len(counter) != 12 || c["key"] != platformPixKey || c["merchant_name"] != "Padaria Sao Joao & Filhos" || c["merchant_city"] != "Sao Jose do Rio" || c["description"] != "Padaria Sao Joao & Filhos" || num(c["max_amount"]) != 100_000_000 {
		t.Fatalf("what the codes are made of: %v", c)
	}
	if p, err := brcode.Decode(str(c["br_code"])); err != nil || p.Dynamic || p.Key != platformPixKey || p.TxID != counter || p.Amount != "" || p.Description != c["description"] || p.MerchantName != c["merchant_name"] {
		t.Fatalf("the counter's code: %+v %v", p, err)
	}
	if _, o := st.call("GET", "/v1/merchants/"+other+"/pix-code", nil, 200); o["txid_prefix"] == counter {
		t.Fatal("two shops have one code")
	}

	// Two customers read the code on the counter.
	first, second := st.pays(counter, "45.00"), st.pays(counter, "45.00")
	sales := st.salesBy(merchant, counter)
	if len(sales) != 2 || st.wallet(account) != 2*4455 {
		t.Fatalf("at the counter: %v, wallet %d", sales, st.wallet(account))
	}
	for i, e2e := range []string{second, first} {
		p := sales[i]
		if a, _ := p["latest_attempt"].(map[string]any); p["status"] != "captured" || p["channel"] != "pix" || num(p["amount"]) != 4500 || num(p["amount_captured"]) != 4500 || p["receipt"] == nil ||
			a["type"] != "pix" || a["txid"] != counter || a["static_code"] != true || a["end_to_end_id"] != e2e {
			t.Fatalf("a sale at the counter: %v", p)
		}
	}
	if evs := st.delivered()["payment_intent.captured"]; len(evs) != 2 || evs[0]["merchant_id"] != merchant || num(evs[0]["amount"]) != 4500 {
		t.Fatalf("webhooks: %v", evs)
	}

	// A phone without a connection makes a code for one sale. Its bank tells the platform.
	one := counter + "7K3M9QZ2AB"
	code := func(p brcode.Payload) string {
		t.Helper()
		p.MerchantName, p.MerchantCity, p.Description = str(c["merchant_name"]), str(c["merchant_city"]), str(c["description"])
		s, err := brcode.Encode(p)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	_, paid := st.call("POST", "/v1/sandbox/pix/payments", map[string]any{"br_code": code(brcode.Payload{Key: platformPixKey, Amount: "129.90", TxID: one})}, 200)
	if got := st.salesBy(merchant, strings.ToLower(one)); paid["status"] != "captured" || num(paid["amount"]) != 12990 || len(got) != 1 || got[0]["id"] != paid["id"] || len(st.salesBy(other, one)) != 0 {
		t.Fatalf("one sale: %v, by its txid %v", paid, got)
	}
	if _, typed := st.call("POST", "/v1/sandbox/pix/payments", map[string]any{"br_code": c["br_code"], "amount": 1250}, 200); num(typed["amount"]) != 1250 {
		t.Fatalf("an amount the customer typed: %v", typed)
	}
	for what, x := range map[string]map[string]any{
		"no amount":        {"br_code": c["br_code"]},
		"another amount":   {"br_code": code(brcode.Payload{Key: platformPixKey, Amount: "129.90", TxID: one}), "amount": 1},
		"not a code":       {"br_code": "129.90"},
		"another key":      {"br_code": code(brcode.Payload{Key: "loja@example.com", Amount: "1.00", TxID: one})},
		"a dynamic charge": {"br_code": code(brcode.Payload{Dynamic: true, URL: "pix.example.com/v2/1"})},
	} {
		if status, p := st.call("POST", "/v1/sandbox/pix/payments", x, 422); p["code"] != "invalid_request" {
			t.Fatalf("%s: %d %v", what, status, p)
		}
	}
	st.call("POST", "/v1/sandbox/pix/payments", map[string]any{"br_code": code(brcode.Payload{Key: platformPixKey, Amount: "1.00", TxID: "GP00000000000000000000"})}, 404)

	// Somebody makes a code of their own with the same txid and pays one centavo: it stays with the
	// shop, and nobody can have the sale's money returned by paying it twice.
	before := st.wallet(account)
	cheap := st.pays(one, "0.01")
	if got := st.salesBy(merchant, one); len(got) != 2 || num(got[0]["amount"]) != 1 || st.wallet(account) != before+1 {
		t.Fatalf("another Pix with the same txid: %v, wallet %d → %d", got, before, st.wallet(account))
	}
	if p, err := st.pix.GetPix(ctx, cheap); err != nil || len(p.Devolucoes) != 0 {
		t.Fatalf("sent back: %v %v", p, err)
	}

	// The shop gives one back, and the bank of another customer takes theirs.
	firstSale, secondSale := str(sales[1]["id"]), str(sales[0]["id"])
	_, r := st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": firstSale}, 201)
	st.pspControl(devolucao(first, r, "liquidar"))
	if _, r := st.call("GET", "/v1/refunds/"+str(r["id"]), nil, 200); r["status"] != "succeeded" || r["method"] != "pix_return" || st.intent(firstSale)["status"] != "refunded" {
		t.Fatalf("given back: %v, sale %v", r, st.intent(firstSale))
	}
	st.pspControl("/sim/med/" + second)
	if p := st.intent(secondSale); p["status"] != "refunded" || num(p["amount_refunded"]) != 4500 {
		t.Fatalf("taken back: %v", p)
	}

	// The notification is lost: the bank's list has the Pix, and the day's reconciliation the last one.
	lost := counter + "AAAAAAAAAA"
	st.quietly(lost, "10.00")
	if n, err := st.svc.FindLostPix(ctx, time.Now().Add(20*time.Second)); n != 1 || err != nil || len(st.salesBy(merchant, lost)) != 1 {
		t.Fatalf("found: %d %v", n, err)
	}
	st.quietly(lost, "11.00")
	run, err := st.svc.ReconcilePix(ctx, tenant, time.Now())
	if err != nil || run.Status != "balanced" || run.Summary["healed"] != 1 || run.Summary["healed_total"] != int64(1100) || run.Summary["unidentified"] != 0 || run.Summary["psp_total"] != int64(4500+4500+12990+1250+1+1000+1100) {
		t.Fatalf("reconciliation: %+v %v", run, err)
	}
	if run, err := st.svc.ReconcilePix(ctx, tenant, time.Now()); err != nil || run.Status != "balanced" || run.Summary["healed"] != 0 {
		t.Fatalf("reconciled again: %+v %v", run, err)
	}

	// The bank tells about the same two again and again, all at once: one sale, and one that waits.
	mine, nobodys := st.quietly(lost, "12.00"), st.quietly("", "13.00")
	var wg sync.WaitGroup
	for range 6 {
		for _, e2e := range []string{mine, nobodys} {
			wg.Go(func() {
				if err := st.svc.OnPix(ctx, apipix.Pix{EndToEndID: e2e}); err != nil {
					t.Errorf("%s at once: %v", e2e, err)
				}
			})
		}
	}
	wg.Wait()
	if got := st.salesBy(merchant, lost); len(got) != 3 || num(got[0]["amount"]) != 1200 || len(st.waiting()) != 1 || st.own(ledger.AccReconSuspense) != 1300 {
		t.Fatalf("told many times: %v, waiting %v", got, st.waiting())
	}

	// A shop that may not be paid out still sells; one that has not been approved has no code.
	if _, err := st.svc.SetMerchantStatus(ctx, tenant, merchant, payments.MerchantRestricted, "documents", "ops:ana"); err != nil {
		t.Fatal(err)
	}
	before = st.wallet(account)
	st.pays(counter, "7.00")
	if st.wallet(account) != before+693 {
		t.Fatalf("a restricted shop: wallet %d → %d", before, st.wallet(account))
	}
	if status, p := st.call("GET", "/v1/merchants/"+merchant+"/pix-code", nil, 0); status != 403 && status != 409 {
		t.Fatalf("a code for a restricted shop: %d %v", status, p)
	}
	if ex, _ := st.svc.OpenExceptions(ctx, tenant); len(ex) != 0 {
		t.Fatalf("exceptions: %v", ex)
	}
	st.verify("static pix codes")
}

// held is a Pix that waits, or waited, for operations.
type held struct {
	outcome  string
	returned int64
	sale     string
}

func (st *stack) held(e2e string) (h held) {
	st.t.Helper()
	if err := st.pool.QueryRow(context.Background(), `SELECT COALESCE(outcome, 'waits'), returned, COALESCE(payment_intent_id, '') FROM unidentified_pix WHERE end_to_end_id = $1`, e2e).
		Scan(&h.outcome, &h.returned, &h.sale); err != nil {
		st.t.Fatalf("pix %s: %v", e2e, err)
	}
	return h
}

// own is a balance in the platform's own books.
func (st *stack) own(account string) int64 {
	st.t.Helper()
	b, err := st.ledger.Balance(context.Background(), payments.PlatformTenant, account)
	if err != nil {
		st.t.Fatal(err)
	}
	return b
}

// waiting are the reasons why Pix wait for operations, by end-to-end ID.
func (st *stack) waiting() map[string]string {
	st.t.Helper()
	list, err := st.svc.OpenExceptions(context.Background(), payments.PlatformTenant)
	if err != nil {
		st.t.Fatal(err)
	}
	out := map[string]string{}
	for _, x := range list {
		if x["kind"] != "unidentified_pix" {
			st.t.Fatalf("exception: %v", x)
		}
		out[str(x["reference"])] = str(x["detail"])
	}
	return out
}

// A Pix nobody can place is booked in the platform's own books and waits there until operations say
// whose it is: a shop's, the payer's, or the platform's.
func TestUnidentifiedPix(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	merchant, account, _ := st.tiered(cnpj("112223330001"), "A")
	closed, _, _ := st.tiered(cnpj("223334440001"), "A")
	code := func(m string) string {
		_, c := st.call("GET", "/v1/merchants/"+m+"/pix-code", nil, 200)
		return str(c["txid_prefix"])
	}
	shop, gone := code(merchant), code(closed)
	if _, err := st.svc.SetMerchantStatus(ctx, tenant, closed, payments.MerchantClosed, "the owner asked for it", "ops:ana"); err != nil {
		t.Fatal(err)
	}
	decide := func(e2e, as, to string) {
		t.Helper()
		if err := st.svc.DecidePix(ctx, e2e, as, to, "the payer called", "ops:ana"); err != nil {
			t.Fatalf("%s %s: %v", e2e, as, err)
		}
	}

	noTxID, unknown, late, large := st.pays("", "20.00"), st.pays("NAOEXISTE", "30.00"), st.pays(gone+"0123456789", "40.00"), st.pays(shop+"0123456789", "1000000.01")
	for e2e, why := range map[string]string{noTxID: "no txid", unknown: `"NAOEXISTE"`, late: closed + ", which is closed", large: "more than the R$\u00a01.000.000,00"} {
		if got := st.waiting()[e2e]; !strings.Contains(got, why) || st.held(e2e) != (held{outcome: "waits"}) {
			t.Fatalf("%s waits because %q: %+v", why, got, st.held(e2e))
		}
	}
	total := int64(2000 + 3000 + 4000 + 100_000_001)
	if len(st.waiting()) != 4 || st.wallet(account) != 0 || st.own(ledger.AccReconSuspense) != total || st.own(ledger.AccSettlementBank) != total {
		t.Fatalf("waiting %v, wallet %d, suspense %d", st.waiting(), st.wallet(account), st.own(ledger.AccReconSuspense))
	}
	if m := st.metric(`goonerspay_recon_exceptions_open{kind="unidentified_pix"}`); !strings.HasSuffix(m, " 4") {
		t.Fatalf("their alarm: %q", m)
	}
	// The partner is not told, and its reconciliation only counts them.
	if ex, _ := st.svc.OpenExceptions(ctx, tenant); len(ex) != 0 || st.delivered()["payment_intent.captured"] != nil {
		t.Fatalf("the partner sees %v", ex)
	}
	if run, err := st.svc.ReconcilePix(ctx, tenant, time.Now()); err != nil || run.Status != "balanced" || run.Summary["unidentified"] != 4 || len(st.waiting()) != 4 {
		t.Fatalf("reconciliation: %+v %v", run, err)
	}

	for what, err := range map[string]error{
		"as nothing":  st.svc.DecidePix(ctx, noTxID, "kept", "", "x", "ops:ana"),
		"no reason":   st.svc.DecidePix(ctx, noTxID, payments.DepositReturned, "", "", "ops:ana"),
		"no merchant": st.svc.DecidePix(ctx, noTxID, payments.DepositCredited, "", "x", "ops:ana"),
	} {
		if !errors.Is(err, payments.ErrInvalid) {
			t.Fatalf("%s: %v", what, err)
		}
	}
	if err := st.svc.DecidePix(ctx, noTxID, payments.DepositCredited, closed, "x", "ops:ana"); err == nil {
		t.Fatal("credited to a closed shop")
	}
	if err := st.svc.DecidePix(ctx, "E0", payments.PixOwn, "", "x", "ops:ana"); !errors.Is(err, payments.ErrNotFound) {
		t.Fatalf("an unknown Pix: %v", err)
	}

	// Credited: the money leaves the platform's books as it enters the merchant's, or nothing moves.
	resume := st.interruptions("INSERT", "payment_intents", "")
	if err := st.svc.DecidePix(ctx, large, payments.DepositCredited, merchant, "the shop sold a car", "ops:ana"); err == nil {
		t.Fatal("credited although the database refused the sale")
	}
	resume()
	if st.held(large).outcome != "waits" || st.own(ledger.AccReconSuspense) != total || st.wallet(account) != 0 {
		t.Fatalf("half credited: %+v, suspense %d, wallet %d", st.held(large), st.own(ledger.AccReconSuspense), st.wallet(account))
	}
	decide(large, payments.DepositCredited, merchant)
	decide(noTxID, payments.DepositCredited, merchant)
	if err := st.svc.DecidePix(ctx, noTxID, payments.DepositReturned, "", "x", "ops:ana"); !errors.Is(err, payments.ErrConflict) {
		t.Fatalf("decided twice: %v", err)
	}
	total -= 100_000_001 + 2000
	if st.wallet(account) != 100_000_001+2000 || st.own(ledger.AccReconSuspense) != total || len(st.waiting()) != 2 {
		t.Fatalf("credited: wallet %d, suspense %d, waiting %v", st.wallet(account), st.own(ledger.AccReconSuspense), st.waiting())
	}
	// The shop's phone finds the sale it was waiting for by its code; the other one names none.
	if got := st.salesBy(merchant, shop+"0123456789"); len(got) != 1 || got[0]["id"] != st.held(large).sale || got[0]["receipt"] == nil {
		t.Fatalf("the sale by its code: %v", got)
	}
	if a, _ := st.intent(st.held(noTxID).sale)["latest_attempt"].(map[string]any); a["end_to_end_id"] != noTxID || a["txid"] != nil || a["static_code"] != nil {
		t.Fatalf("the sale without a code: %v", a)
	}
	if evs := st.delivered()["payment_intent.captured"]; len(evs) != 2 {
		t.Fatalf("webhooks: %v", evs)
	}
	var trail string
	if err := st.pool.QueryRow(ctx, `SELECT string_agg(actor || ' ' || action || ' ' || target, ', ' ORDER BY seq) FROM ops_audit WHERE action LIKE 'pix.%'`).Scan(&trail); err != nil {
		t.Fatal(err)
	}
	if trail != "ops:ana pix.credited "+large+", ops:ana pix.credited "+noTxID {
		t.Fatalf("the audit trail: %s", trail)
	}

	// Returned: the payer's account is closed, so it waits again; the second attempt gets there.
	again := func(e2e string, n int) string {
		return "/sim/devolucao/" + e2e + "/" + strings.ToLower(ids.FromSeed("pxr", fmt.Appendf(nil, "%s:%d", e2e, n))[4:]) + "/liquidar"
	}
	decide(unknown, payments.DepositReturned, "")
	if st.held(unknown).outcome != "returned" || st.own(ledger.AccPixInTransit) != 3000 || len(st.waiting()) != 1 {
		t.Fatalf("on its way back: %+v, in transit %d", st.held(unknown), st.own(ledger.AccPixInTransit))
	}
	st.pspControl(lateReturn(unknown, "recusar"))
	if st.held(unknown).outcome != "waits" || st.own(ledger.AccPixInTransit) != 0 || st.own(ledger.AccReconSuspense) != total || !strings.Contains(st.waiting()[unknown], "returned_by_payer_bank") {
		t.Fatalf("not returned: %+v, suspense %d, waiting %v", st.held(unknown), st.own(ledger.AccReconSuspense), st.waiting())
	}
	decide(unknown, payments.DepositReturned, "")
	st.pspControl(again(unknown, 1))
	total -= 3000
	if st.held(unknown).outcome != "returned" || st.own(ledger.AccPixInTransit) != 0 || st.own(ledger.AccSafeguardingReserve) != 0 || st.own(ledger.AccReconSuspense) != total {
		t.Fatalf("returned: %+v, in transit %d, suspense %d", st.held(unknown), st.own(ledger.AccPixInTransit), st.own(ledger.AccReconSuspense))
	}

	// The platform's own transfer between its accounts: nobody is owed it. What it takes back later
	// is its own as well.
	decide(late, payments.PixOwn, "")
	if _, err := st.pix.Devolver(ctx, late, "propria", apipix.DevolucaoRequest{Valor: "5.00", Natureza: apipix.NaturezaOriginal}); err != nil {
		t.Fatal(err)
	}
	st.pspControl("/sim/devolucao/" + late + "/propria/liquidar")
	if n, err := st.svc.FindLostReturns(ctx, time.Now().Add(time.Minute)); n != 0 || err != nil {
		t.Fatalf("returns of the platform's own money: %d %v", n, err)
	}
	if st.own(ledger.AccReconSuspense) != 0 || st.own(ledger.AccSettlementBank) != 0 || len(st.waiting()) != 0 || st.held(late) != (held{outcome: "own"}) {
		t.Fatalf("own money: suspense %d, bank %d, %+v", st.own(ledger.AccReconSuspense), st.own(ledger.AccSettlementBank), st.held(late))
	}
	st.verify("unidentified pix")
}

// What the bank gives back while a Pix waits for operations is no longer theirs to place, nor a
// return of the shop it is credited to.
func TestUnidentifiedPixReturnedElsewhere(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	merchant, account, _ := st.tiered(cnpj("112223330001"), "A")
	byHand := func(e2e, id, valor, query string) {
		t.Helper()
		if _, err := st.pix.Devolver(ctx, e2e, id, apipix.DevolucaoRequest{Valor: valor, Natureza: apipix.NaturezaOriginal}); err != nil {
			t.Fatal(err)
		}
		st.pspControl("/sim/devolucao/" + e2e + "/" + id + "/liquidar" + query)
	}
	books := func(step string, suspense int64) {
		t.Helper()
		if got := st.own(ledger.AccReconSuspense); got != suspense || st.own(ledger.AccSettlementBank) != suspense {
			t.Fatalf("%s: suspense %d (want %d), bank %d", step, got, suspense, st.own(ledger.AccSettlementBank))
		}
		st.verifyLedger(step)
	}

	// All of it goes back, by the payer's bank or in the PSP's own screens: nothing is left to decide.
	med, screens := st.pays("", "20.00"), st.pays("", "30.00")
	st.pspControl("/sim/med/" + med)
	byHand(screens, "tela1", "30.00", "")
	if st.held(med) != (held{outcome: "returned", returned: 2000}) || st.held(screens) != (held{outcome: "returned", returned: 3000}) || len(st.waiting()) != 0 {
		t.Fatalf("taken back: %+v, %+v, waiting %v", st.held(med), st.held(screens), st.waiting())
	}
	books("taken back", 0)

	// A part of it goes back, and its notification is lost; the rest is a merchant's.
	part := st.pays("", "50.00")
	byHand(part, "tela2", "10.00", "?webhook=false")
	if n, err := st.svc.FindLostReturns(ctx, time.Now().Add(time.Minute)); n != 1 || err != nil || st.held(part) != (held{outcome: "waits", returned: 1000}) {
		t.Fatalf("a part: %d %v %+v", n, err, st.held(part))
	}
	books("a part", 4000)
	if err := st.svc.DecidePix(ctx, part, payments.DepositCredited, merchant, "the shop's invoice", "ops:ana"); err != nil {
		t.Fatal(err)
	}
	if n, err := st.svc.FindLostReturns(ctx, time.Now().Add(time.Minute)); n != 0 || err != nil {
		t.Fatalf("a return booked before: %d %v", n, err)
	}
	sale := st.intent(st.held(part).sale)
	if st.wallet(account) != 4000 || num(sale["amount_captured"]) != 4000 || num(sale["amount_refunded"]) != 0 || sale["status"] != "captured" {
		t.Fatalf("the rest: wallet %d, sale %v", st.wallet(account), sale)
	}
	books("the rest", 0)
	// From now on it is the merchant's: what the bank takes back of it, the merchant pays.
	st.pspControl("/sim/med/"+part, map[string]any{"valor": "40.00"})
	if sale := st.intent(st.held(part).sale); st.wallet(account) != 0 || sale["status"] != "refunded" {
		t.Fatalf("taken back from the merchant: wallet %d, sale %v", st.wallet(account), sale)
	}

	// Operations ask for a return while the PSP is down, and somebody returned a part by hand: theirs
	// is refused, as less is left. That stops no other work.
	both := st.pays("", "60.00")
	st.pspControl("/sim/parar/PUT/4")
	if err := st.svc.DecidePix(ctx, both, payments.DepositReturned, "", "the payer called", "ops:ana"); err != nil {
		t.Fatal(err)
	}
	byHand(both, "tela3", "15.00", "")
	if n, err := st.svc.FindLostReturns(ctx, time.Now().Add(time.Minute)); n != 0 || err != nil || st.held(both) != (held{outcome: "returned"}) {
		t.Fatalf("both at once: %d %v %+v", n, err, st.held(both))
	}
	st.exec(`UPDATE pix_returns SET updated_at = now() - interval '2 minutes'`)
	if n, err := st.svc.ResumePixReturns(ctx); n != 1 || err != nil || st.held(both).outcome != "waits" {
		t.Fatalf("refused: %d %v %+v", n, err, st.held(both))
	}
	if n, err := st.svc.FindLostReturns(ctx, time.Now().Add(time.Minute)); n != 1 || err != nil || st.held(both) != (held{outcome: "waits", returned: 1500}) {
		t.Fatalf("the other one: %d %v %+v", n, err, st.held(both))
	}
	books("both at once", 4500)
	if err := st.svc.DecidePix(ctx, both, payments.DepositReturned, "", "the payer called", "ops:ana"); err != nil {
		t.Fatal(err)
	}
	st.pspControl("/sim/devolucao/" + both + "/" + strings.ToLower(ids.FromSeed("pxr", []byte(both+":1"))[4:]) + "/liquidar?webhook=false")
	if n, err := st.svc.FindLostReturns(ctx, time.Now().Add(time.Minute)); n != 1 || err != nil || st.own(ledger.AccPixInTransit) != 0 {
		t.Fatalf("its lost notification: %d %v", n, err)
	}
	books("returned in two parts", 0)

	// The platform stops while it books one: the bank's notification comes again.
	resume := st.interruptions("INSERT", "recon_exceptions", "")
	stopped := st.pays("", "70.00")
	resume()
	if len(st.waiting()) != 0 {
		t.Fatal("raised although the database refused it")
	}
	books("stopped", 0)
	if n, err := st.svc.FindLostPix(ctx, time.Now().Add(20*time.Second)); n != 1 || err != nil || st.held(stopped).outcome != "waits" || len(st.waiting()) != 1 {
		t.Fatalf("found: %d %v", n, err)
	}
	books("found", 7000)
}

// An operator's command holds no signing key: the running platform signs the receipt of a sale it
// booked.
func TestSaleBookedByACommand(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	merchant, _, _ := st.tiered(cnpj("112223330001"), "A")
	e2e := st.pays("", "20.00")
	command := payments.New(payments.Config{Env: "sandbox", SignsElsewhere: true}, payments.Deps{Pool: st.pool, Ledger: st.ledger})
	if err := command.DecidePix(ctx, e2e, payments.DepositCredited, merchant, "the shop's invoice", "ops:ana"); err != nil {
		t.Fatal(err)
	}
	sale := st.held(e2e).sale
	if st.intent(sale)["receipt"] != nil {
		t.Fatal("signed without a key")
	}
	st.exec(`UPDATE payment_intents SET captured_at = captured_at - interval '2 minutes'`)
	if n, err := st.svc.IssueMissingReceipts(ctx); n != 1 || err != nil || st.intent(sale)["receipt"] == nil {
		t.Fatalf("signed by the platform: %d %v", n, err)
	}
}

// What a phone sells without the platform is in its signed journal: cash, which the day's summary
// shows apart, and the static codes it made, which are evidence of the sales they were paid with.
func TestCashSales(t *testing.T) {
	st := newStack(t)
	p, root := enrolledPhone(t, st)
	st.exec(`UPDATE devices SET created_at = now() - interval '30 days'`)
	var prev *string
	seq := int64(0)
	upload := func(want int, typ string, extra map[string]any) string {
		t.Helper()
		e := journalEntry(t, p.device, root.PubHex, seq+1, prev, typ, extra)
		if c, out := p.do("POST", "/v1/terminal/journal", map[string]any{"entries": []nostr.Event{e}}); c != want {
			t.Fatalf("%s %v: %d %v", typ, extra, c, out)
		}
		if want == 200 {
			seq, prev = seq+1, &e.ID
		}
		return e.ID
	}
	brl := func(n int64) map[string]any { return map[string]any{"value": n, "currency": "BRL", "exponent": 2} }
	at := func(d time.Duration) string { return time.Now().Add(d).Format(time.RFC3339) }

	upload(200, "cash_sale", map[string]any{"amount": brl(3000)})
	mistake := upload(200, "cash_sale", map[string]any{"amount": brl(2000)})
	upload(200, "cash_sale_voided", map[string]any{"voids": mistake})
	upload(200, "cash_sale", map[string]any{"amount": brl(500), "local_time": at(-48 * time.Hour)})   // without a connection for two days
	upload(200, "cash_sale", map[string]any{"amount": brl(70), "local_time": "1970-01-01T00:00:00Z"}) // the clock was wrong
	upload(200, "cash_sale", map[string]any{"amount": brl(1), "local_time": at(20 * time.Hour)})      // or ahead
	_, sum := st.call("GET", "/v1/merchants/"+p.merchant+"/summary", nil, 200)
	if fmt.Sprint(sum["cash"]) != "map[gross:3071 sales:3]" || num(sum["gross"]) != 0 || num(sum["sales"]) != 0 {
		t.Fatalf("today: cash %v, gross %v", sum["cash"], sum["gross"])
	}
	day := time.Now().In(payments.BRT).AddDate(0, 0, -2).Format("2006-01-02")
	if _, sum := st.call("GET", "/v1/merchants/"+p.merchant+"/summary?date="+day, nil, 200); fmt.Sprint(sum["cash"]) != "map[gross:500 sales:1]" {
		t.Fatalf("two days ago: %v", sum["cash"])
	}
	if _, sum := st.call("GET", "/v1/merchants/"+p.merchant+"/summary/period?from="+day, nil, 200); fmt.Sprint(sum["cash"]) != "map[gross:3571 sales:4]" || num(sum["gross"]) != 0 {
		t.Fatalf("three days: %v", sum["cash"])
	}
	for _, x := range []map[string]any{nil, {"amount": brl(0)}, {"amount": map[string]any{"value": 100, "currency": "USD", "exponent": 2}}} {
		upload(422, "cash_sale", x)
	}
	upload(422, "cash_sale_voided", map[string]any{"voids": "the last one"})
	upload(422, "pix_static_shown", map[string]any{"amount": brl(4500), "txid": "GP-1"})

	// The phone has no connection: it shows a code of its own, and the customer pays it.
	c, code := p.do("GET", "/v1/merchants/"+p.merchant+"/pix-code", nil)
	if c != 200 {
		t.Fatalf("the phone's codes: %d %v", c, code)
	}
	txid := str(code["txid_prefix"]) + "0000000001"
	upload(200, "pix_static_shown", map[string]any{"amount": brl(4500), "txid": txid})
	st.pays(txid, "45.00")
	c, list := p.do("GET", "/v1/payment-intents?txid="+txid, nil)
	if c != 200 || len(list["data"].([]any)) != 1 {
		t.Fatalf("the phone looks for its sale: %d %v", c, list)
	}
	_, ev := st.call("GET", "/v1/payment-intents/"+str(list["data"].([]any)[0].(map[string]any)["id"])+"/journal", nil, 200)
	if got := ev["data"].([]any); len(got) != 1 || !strings.Contains(str(got[0].(map[string]any)["content"]), txid) {
		t.Fatalf("the phone's own record of it: %v", got)
	}
	other, _, _ := st.tiered(cnpj("223334440001"), "A")
	if c, _ := p.do("GET", "/v1/merchants/"+other+"/pix-code", nil); c != 404 && c != 403 {
		t.Fatalf("another shop's code: %d", c)
	}
}
