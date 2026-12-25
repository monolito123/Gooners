package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/mobileauth"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// chargeback brings in a dispute of a sale, as the sponsor's file would. The merchant has ten days.
func (st *stack) chargeback(caseID, pi, category string, amount int64) *payments.Dispute {
	st.t.Helper()
	d, err := st.svc.ApplyDisputeNotice(context.Background(), tenant, payments.DisputeNotice{Event: payments.NoticeOpened, Scheme: "visa", NetworkCaseID: caseID, ReasonCode: "13.1",
		Category: category, Amount: amount, PaymentIntentID: pi, EvidenceDueAt: time.Now().Add(240 * time.Hour), Source: "test"})
	if err != nil {
		st.t.Fatal(err)
	}
	return d
}

// ends brings in how a dispute ended; amount 0 is a notice that names none.
func (st *stack) ends(caseID, event string, amount int64) (*payments.Dispute, error) {
	return st.svc.ApplyDisputeNotice(context.Background(), tenant, payments.DisputeNotice{Event: event, Scheme: "visa", NetworkCaseID: caseID, Amount: amount, Source: "test"})
}

func (st *stack) dispute(id string) map[string]any {
	st.t.Helper()
	_, d := st.call("GET", "/v1/disputes/"+id, nil, 200)
	return d
}

// send makes a request whose body is no JSON and returns the answer as it is.
func (st *stack) send(key, method, path string, body []byte, header ...string) (int, []byte, http.Header) {
	st.t.Helper()
	req, _ := http.NewRequest(method, st.api+path, bytes.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if method == "POST" {
		req.Header.Set("Idempotency-Key", ids.ULID())
	}
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		st.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out, resp.Header
}

// document adds a file to a dispute.
func (st *stack) document(dispute string, content []byte, want int) map[string]any {
	st.t.Helper()
	code, b, _ := st.send(st.key, "POST", "/v1/disputes/"+dispute+"/files", content, "Content-Type", http.DetectContentType(content))
	if code != want {
		st.t.Fatalf("a file of %d bytes: HTTP %d %s, want %d", len(content), code, b, want)
	}
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

// follows subscribes a person to a merchant's messages and takes the first one, which says so.
func (st *stack) follows(merchant string) *reader {
	st.t.Helper()
	r := st.reader(st.relayURL)
	st.call("PUT", "/v1/merchants/"+merchant+"/nostr-notices", map[string]any{"npub": r.npub, "events": []string{"dispute.opened", "dispute.evidence_due_soon", "dispute.represented", "dispute.won", "dispute.lost"}}, 200)
	r.gets([2]string{"", "Loja: os avisos da loja chegam nesta conta a partir de agora, sobre contestações. Ninguém lê o que for respondido aqui."})
	return r
}

var pdf = []byte("%PDF-1.7\nnota de entrega assinada\n%%EOF\n")

// The platform answers what it saw itself: what the chip signed, the phone the card was tapped on
// and what it signed, the receipt and whether its link was opened, the refunds, and the card's
// earlier sales. It never shows the card's number.
func TestDisputeEvidence(t *testing.T) {
	st := newStack(t)
	p, root := enrolledPhone(t, st)
	tap := func(amount int64) string {
		_, pi := p.do("POST", "/v1/payment-intents", map[string]any{"amount": amount, "channel": "card_present"})
		atc++
		o := tapOpts{pi: str(pi["id"]), terminal: p.terminal, pan: visaPAN, aid: visaAID, app: "credit", atc: atc, deviceRisk: map[string]any{"score": 0.0, "model": "gp-device-1", "signals": []string{}}}
		if c, r := p.do("POST", "/v1/terminal/authorizations", st.tapBody(o)); c != 200 || r["status"] != "approved" {
			t.Fatalf("tap: %d %v", c, r)
		}
		return str(pi["id"])
	}
	tap(1500)
	disputed := tap(700)
	st.chargeback("EARLIER", disputed, "fraud", 700)
	sale := tap(4590)
	e1 := journalEntry(t, p.device, root.PubHex, 1, nil, "auth_result", map[string]any{"payment_intent_id": sale, "amount": map[string]any{"value": 4590, "currency": "BRL", "exponent": 2}, "result": "approved", "stan": "000201"})
	if c, out := p.do("POST", "/v1/terminal/journal", map[string]any{"entries": []nostr.Event{e1}}); c != 200 {
		t.Fatalf("journal: %d %v", c, out)
	}
	st.sendNostr()
	_, refund := st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": sale, "amount": 590}, 201)

	d := st.chargeback("CASE-1", sale, "consumer_dispute", 4000)
	view := st.dispute(d.ID)
	ev := view["auto_evidence"].(map[string]any)
	card := ev["card_present"].(map[string]any)
	rrn, code := st.authOf(sale)
	for k, want := range map[string]any{"entry_mode": "071", "cvm": "no_cvm", "aid": visaAID, "atc": float64(atc), "cryptogram": "A1B2C3D4E5F60708", "terminal_id": p.terminal, "rrn": rrn, "authorization_code": code} {
		if card[k] != want {
			t.Errorf("card_present.%s = %v, want %v", k, card[k], want)
		}
	}
	if chip := card["chip_data"].(map[string]any); chip["9F26"] != "A1B2C3D4E5F60708" || chip["9F37"] != "C0FFEE11" || chip["5A"] != nil || chip["57"] != nil {
		t.Errorf("the chip's data: %v", chip)
	}
	if str(card["network_transaction_id"]) == "" || str(card["statement_name"]) == "" || str(card["authorized_at"]) == "" {
		t.Errorf("the authorization: %v", card)
	}
	if dev := ev["device"].(map[string]any); dev["platform"] != "android" || dev["risk_level"] != "low" || dev["integrity"] == nil {
		t.Errorf("the phone: %v", dev)
	}
	if j := ev["journal"].([]any); len(j) != 1 || j[0].(map[string]any)["type"] != "auth_result" || j[0].(map[string]any)["event_id"] != e1.ID {
		t.Errorf("the journal: %v", j)
	}
	receipt := ev["nostr_receipt"].(map[string]any)
	if receipt["event_id"] != st.intent(sale)["receipt"].(map[string]any)["nostr_event_id"] || str(receipt["sent_at"]) == "" || receipt["opened_at"] != nil {
		t.Errorf("the receipt: %v", receipt)
	}
	back := ev["refunds"].(map[string]any)
	if item := back["items"].([]any)[0].(map[string]any); num(back["amount_refunded"]) != 590 || num(back["already_returned"]) != 0 || item["id"] != refund["id"] || str(item["rrn"]) == "" {
		t.Errorf("the refunds: %v", back)
	}
	if e := ev["earlier_sales"].(map[string]any); num(e["count"]) != 1 { // the disputed one says nothing for the shop
		t.Errorf("the card's earlier sales: %v", e)
	}
	if ev["other_disputes"] != nil || view["recommendation"] != "add_evidence" || len(view["files"].([]any)) != 0 {
		t.Errorf("the case: %v %v %v", ev["other_disputes"], view["recommendation"], view["files"])
	}
	if raw, _ := json.Marshal(view); strings.Contains(string(raw), visaPAN) || strings.Contains(string(raw), visaPAN[:6]) {
		t.Errorf("the card's number is in the evidence: %s", raw)
	}

	// What an answer would rest on depends on what the customer says.
	for category, want := range map[string]string{"fraud": "represent", "authorization": "represent", "processing_error": "add_evidence"} {
		if d := st.chargeback("CASE-"+category, tap(300), category, 300); d.Recommendation != want {
			t.Errorf("%s: %s, want %s", category, d.Recommendation, want)
		}
	}
	st.verify("evidence")
}

// Whoever opens a sale's receipt has the key in its link: the page says so, signed with that key,
// and only the first time counts.
func TestReceiptOpened(t *testing.T) {
	st := newStack(t)
	merchant, _, terminal := st.tiered(cnpj("112223330001"), "A")
	sale, _ := st.settled(merchant, terminal, 1990)
	other, _ := st.settled(merchant, terminal, 1990)
	st.sendNostr()
	receipt := func(pi string) string { return str(st.intent(pi)["receipt"].(map[string]any)["nostr_event_id"]) }
	open := func(key nostr.Keys, url, receipt string) int {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"receipt": receipt})
		auth, err := mobileauth.SignNIP98(key, "POST", url, body, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		code, _, _ := st.send("", "POST", "/c/opened", body, "Authorization", auth)
		return code
	}
	opened := func(pi string) string {
		t.Helper()
		d := st.chargeback("CASE-"+ids.ULID(), pi, "fraud", 100)
		return str(st.dispute(d.ID)["auto_evidence"].(map[string]any)["nostr_receipt"].(map[string]any)["opened_at"])
	}
	const page = "https://r.goonerspay.example/c/opened"

	stranger, _ := nostr.GenerateKeys()
	if c := open(stranger, page, receipt(sale)); c != 204 { // it is not told whether the receipt exists
		t.Fatalf("a stranger's key: HTTP %d", c)
	}
	if c := open(st.claimKey(other), page, receipt(sale)); c != 204 {
		t.Fatalf("another receipt's key: HTTP %d", c)
	}
	if c := open(st.claimKey(sale), "https://elsewhere.example/c/opened", receipt(sale)); c != 401 {
		t.Fatalf("signed for another page: HTTP %d", c)
	}
	if c, _, _ := st.send("", "POST", "/c/opened", []byte(`{"receipt":"`+receipt(sale)+`"}`)); c != 401 {
		t.Fatalf("without a signature: HTTP %d", c)
	}
	if c, _, _ := st.send("", "POST", "/c/opened", bytes.Repeat([]byte("x"), 2000)); c != 400 {
		t.Fatalf("a long body: HTTP %d", c)
	}
	if at := opened(sale); at != "" {
		t.Fatalf("opened at %s by somebody without its key", at)
	}
	if c := open(st.claimKey(sale), page, receipt(sale)); c != 204 {
		t.Fatalf("the receipt's page: HTTP %d", c)
	}
	st.exec(`UPDATE nostr_deliveries SET opened_at = opened_at - interval '1 hour' WHERE opened_at IS NOT NULL`)
	first := opened(sale)
	if c := open(st.claimKey(sale), page, receipt(sale)); c != 204 || first == "" || opened(sale) != first {
		t.Fatalf("the first time was %q, the second %q (HTTP %d)", first, opened(sale), c)
	}
	var proof nostr.Event
	var raw []byte
	if err := st.pool.QueryRow(context.Background(), `SELECT opened_proof FROM nostr_deliveries WHERE opened_at IS NOT NULL`).Scan(&raw); err != nil || json.Unmarshal(raw, &proof) != nil ||
		proof.Verify() != nil || proof.PubKey != st.claimKey(sale).PubHex {
		t.Fatalf("the proof: %v %s", err, raw)
	}
}

// A customer who got the money back and disputes the sale all the same would be paid twice. The
// platform answers for what went back already, whatever the shop does.
func TestDisputeOfMoneyAlreadyReturned(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "A")
	owner := st.follows(merchant)
	st.settled(merchant, terminal, 80_000)
	sale := func(amount int64) string { pi, _ := st.settled(merchant, terminal, amount); return pi }
	refund := func(pi string, amount int64) string {
		_, r := st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": pi, "amount": amount}, 201)
		if r["status"] != "succeeded" {
			t.Fatalf("refund: %v", r)
		}
		return str(r["id"])
	}
	st.delivered()

	// Everything had gone back: the answer goes at once, and winning brings the wallet back to where it was.
	whole := sale(5000)
	refund(whole, 5000)
	before := st.wallet(account)
	d := st.chargeback("WHOLE", whole, "consumer_dispute", 5000)
	if d.Status != payments.DisputeRepresented || *d.Represented != 5000 || d.Recommendation != "represent" || d.SubmittedAt == "" || st.wallet(account) != before-5000 {
		t.Fatalf("a refunded sale: %+v, wallet %d → %d", d, before, st.wallet(account))
	}
	answer := st.dispute(d.ID)["evidence"].(map[string]any)
	if sent := answer["auto_evidence"].(map[string]any)["refunds"].(map[string]any); num(sent["already_returned"]) != 5000 || str(sent["items"].([]any)[0].(map[string]any)["rrn"]) == "" || str(answer["explanation"]) == "" {
		t.Fatalf("the answer sent: %v", answer)
	}
	if got := st.delivered()["dispute.opened"]; len(got) != 1 || got[0]["status"] != "represented" {
		t.Fatalf("the webhook: %v", got)
	}
	st.call("POST", "/v1/disputes/"+d.ID+"/accept", nil, 409)
	if won, err := st.ends("WHOLE", payments.NoticeWon, 0); err != nil || won.Recovered != 5000 || st.wallet(account) != before {
		t.Fatalf("won: %+v %v, wallet %d", won, err, st.wallet(account))
	}
	owner.gets(
		[2]string{"dispute.opened " + d.ID, "Loja: um cliente contestou uma venda de R$ 50,00 no cartão que já tinha sido devolvida a ele. O valor saiu do seu saldo até a decisão, e nós respondemos com a prova da devolução: você não precisa fazer nada."},
		[2]string{"dispute.won " + d.ID, "Loja: a contestação de R$ 50,00 terminou a seu favor, e o valor voltou para o seu saldo."})

	// Part had gone back: the shop gives the rest up, and the part is still contested.
	part := sale(10_000)
	refund(part, 3000)
	before = st.wallet(account)
	d = st.chargeback("PART", part, "consumer_dispute", 10_000)
	if d.Status != payments.DisputeEvidenceRequired || d.Represented != nil {
		t.Fatalf("a sale refunded in part: %+v", d)
	}
	st.delivered()
	if _, got := st.call("POST", "/v1/disputes/"+d.ID+"/accept", nil, 200); got["status"] != "represented" || num(got["represented_amount"]) != 3000 {
		t.Fatalf("the rest given up: %v", got)
	}
	if got := st.delivered(); len(got["dispute.represented"]) != 1 || len(got["dispute.lost"]) != 0 {
		t.Fatalf("webhooks: %v", got)
	}
	if won, err := st.ends("PART", payments.NoticeWon, 0); err != nil || won.Recovered != 3000 || st.wallet(account) != before-7000 {
		t.Fatalf("won: %+v %v, wallet %d → %d", won, err, before, st.wallet(account))
	}
	st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": part}, 409) // 3000 refunded, 7000 charged back
	st.call("POST", "/v1/payment-intents/"+part+"/cancel", nil, 409)
	owner.gets(
		[2]string{"dispute.opened " + d.ID, "Loja: um cliente contestou uma venda de R$ 100,00 no cartão. O valor saiu do seu saldo até a decisão: mande a sua defesa até " + due(d) + ". R$ 30,00 ele já tinha recebido de volta: essa parte nós contestamos mesmo sem a sua defesa."},
		[2]string{"dispute.represented " + d.ID, "Loja: da venda contestada de R$ 100,00, R$ 70,00 ficam com o cliente. Os outros R$ 30,00 ele já tinha recebido de volta, e essa parte nós contestamos com a prova."},
		[2]string{"dispute.won " + d.ID, "Loja: a contestação de R$ 100,00 terminou, e R$ 30,00 voltaram para o seu saldo."})

	// The part that was not refunded can be disputed like any sale.
	rest := sale(10_000)
	refund(rest, 3000)
	if d := st.chargeback("REST", rest, "consumer_dispute", 7000); d.Status != payments.DisputeEvidenceRequired || d.AutoEvidence.Refunds.AlreadyReturned != 0 {
		t.Fatalf("the part not refunded: %+v", d)
	}

	// A canceled sale took nothing from the card.
	canceled := sale(2000)
	st.call("POST", "/v1/payment-intents/"+canceled+"/cancel", nil, 200)
	if d := st.chargeback("CANCELED", canceled, "processing_error", 2000); d.Status != payments.DisputeRepresented || d.AutoEvidence.Refunds.CanceledAt == "" {
		t.Fatalf("a canceled sale: %+v", d)
	}

	// The same sale charged back twice: the second time the money is gone already.
	twice := sale(4000)
	first := st.chargeback("ONCE", twice, "fraud", 4000)
	st.call("POST", "/v1/disputes/"+first.ID+"/accept", nil, 200)
	if d := st.chargeback("TWICE", twice, "fraud", 4000); d.Status != payments.DisputeRepresented || len(d.AutoEvidence.OtherDisputes) != 1 || d.AutoEvidence.OtherDisputes[0].NetworkCaseID != "ONCE" {
		t.Fatalf("a second chargeback: %+v", d)
	}

	// A refund that was under way when the chargeback came, and went through after it.
	late := sale(6000)
	id := refund(late, 6000)
	st.exec(`UPDATE refunds SET status = 'pending' WHERE id = $1`, id)
	d = st.chargeback("LATE", late, "consumer_dispute", 6000)
	if d.Status != payments.DisputeEvidenceRequired {
		t.Fatalf("a refund under way counts as paid: %+v", d)
	}
	if n, err := st.svc.SweepDisputes(ctx, time.Now()); err != nil || n != 0 {
		t.Fatalf("answered %d before the refund went through: %v", n, err)
	}
	st.exec(`UPDATE refunds SET status = 'succeeded' WHERE id = $1`, id)
	if n, err := st.svc.SweepDisputes(ctx, time.Now()); err != nil || n != 1 {
		t.Fatalf("answered %d after it: %v", n, err)
	}
	if got := st.dispute(d.ID); got["status"] != "represented" || num(got["represented_amount"]) != 6000 {
		t.Fatalf("answered: %v", got)
	}

	// The sponsor's report pays back what was won, not the whole chargeback.
	report := func(line payments.SettlementLine) []payments.ReconItem {
		t.Helper()
		run, err := st.svc.ReconcileCardReport(ctx, tenant, "SPONSOR-"+ids.ULID(), time.Now(), []payments.SettlementLine{line})
		if err != nil {
			t.Fatal(err)
		}
		return run.Exceptions
	}
	if ex := report(payments.SettlementLine{RecordType: "chargeback_reversal", Brand: "visa", Amount: 3000, Net: 3000, CaseID: "PART"}); len(ex) != 0 {
		t.Fatalf("what was won, paid: %+v", ex)
	}
	if ex := report(payments.SettlementLine{RecordType: "chargeback_reversal", Brand: "visa", Amount: 4900, Net: 4900, CaseID: "WHOLE"}); len(ex) != 1 || ex[0].Kind != "amount_mismatch" {
		t.Fatalf("less than what was won: %+v", ex)
	}
	st.verify("money already returned")
}

// due is a dispute's deadline as messages write it.
func due(d *payments.Dispute) string {
	at, _ := time.Parse(time.RFC3339, d.EvidenceDueAt)
	return at.In(payments.BRT).Format("02/01/2006 às 15:04")
}

// The shop hears when half and when four fifths of its time are gone. At the end a draft is sent as
// it is, and silence accepts.
func TestDisputeDeadlines(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "A")
	owner := st.follows(merchant)
	st.settled(merchant, terminal, 80_000)
	silent, _ := st.settled(merchant, terminal, 5000)
	draft, _ := st.settled(merchant, terminal, 6000)
	part, _ := st.settled(merchant, terminal, 9000)
	st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": part, "amount": 2000}, 201)
	st.delivered()

	ds, dd, dp := st.chargeback("SILENT", silent, "fraud", 5000), st.chargeback("DRAFT", draft, "consumer_dispute", 6000), st.chargeback("PART", part, "consumer_dispute", 9000)
	st.call("POST", "/v1/disputes/"+dd.ID+"/evidence", map[string]any{"explanation": "entregue em mãos"}, 200)
	if got := st.dispute(dd.ID); got["status"] != "evidence_required" || got["submitted_at"] != nil || got["represented_amount"] != nil {
		t.Fatalf("a draft: %v", got)
	}
	owner.gets(
		[2]string{"dispute.opened " + ds.ID, "Loja: um cliente contestou uma venda de R$ 50,00 no cartão. O valor saiu do seu saldo até a decisão: mande a sua defesa até " + due(ds) + "."},
		[2]string{"dispute.opened " + dd.ID, "Loja: um cliente contestou uma venda de R$ 60,00 no cartão. O valor saiu do seu saldo até a decisão: mande a sua defesa até " + due(dd) + "."},
		[2]string{"dispute.opened " + dp.ID, "Loja: um cliente contestou uma venda de R$ 90,00 no cartão. O valor saiu do seu saldo até a decisão: mande a sua defesa até " + due(dp) + ". R$ 20,00 ele já tinha recebido de volta: essa parte nós contestamos mesmo sem a sua defesa."})
	st.delivered()
	before := st.wallet(account)

	day := func(d float64) (ended int) { // so many days after the chargebacks
		t.Helper()
		n, err := st.svc.SweepDisputes(ctx, time.Now().Add(time.Duration(d*24*float64(time.Hour))))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	warned := func() []string {
		t.Helper()
		var ids []string
		for _, d := range st.delivered()["dispute.evidence_due_soon"] {
			ids = append(ids, str(d["id"]))
		}
		slices.Sort(ids)
		return ids
	}
	all := []string{ds.ID, dd.ID, dp.ID}
	slices.Sort(all)
	if n := day(4.9); n != 0 || warned() != nil {
		t.Fatalf("before half of the time: %d ended", n)
	}
	if n := day(5.1); n != 0 || !slices.Equal(warned(), all) {
		t.Fatalf("at half of the time: %d ended", n)
	}
	owner.gets(
		[2]string{"dispute.evidence_due_soon " + ds.ID, "Loja: a venda contestada de R$ 50,00 ainda está sem defesa, e o prazo termina em " + due(ds) + ". Sem defesa, o valor fica com o cliente."},
		[2]string{"dispute.evidence_due_soon " + dd.ID, "Loja: a defesa da venda contestada de R$ 60,00 está salva, mas ainda não foi enviada. Se você não mudar nada, ela vai como está em " + due(dd) + "."},
		[2]string{"dispute.evidence_due_soon " + dp.ID, "Loja: a venda contestada de R$ 90,00 ainda está sem defesa, e o prazo termina em " + due(dp) + ". Sem defesa, R$ 70,00 ficam com o cliente."})
	if day(5.2); warned() != nil {
		t.Fatal("reminded twice")
	}
	if got := st.metric("goonerspay_disputes_unanswered"); !strings.HasSuffix(got, " 0") {
		t.Fatalf("%q before the last reminder", got)
	}
	if day(8.1); !slices.Equal(warned(), all) {
		t.Fatal("no last reminder")
	}
	if got := st.metric("goonerspay_disputes_unanswered"); !strings.HasSuffix(got, " 3") {
		t.Fatalf("%q after the last reminder", got)
	}
	owner.gets(
		[2]string{"dispute.evidence_due_soon " + ds.ID, "Loja: último aviso: o prazo para defender a venda contestada de R$ 50,00 termina em " + due(ds) + ". Sem defesa, o valor fica com o cliente."},
		[2]string{"dispute.evidence_due_soon " + dd.ID, "Loja: a defesa da venda contestada de R$ 60,00 está salva, mas ainda não foi enviada. Se você não mudar nada, ela vai como está em " + due(dd) + "."},
		[2]string{"dispute.evidence_due_soon " + dp.ID, "Loja: último aviso: o prazo para defender a venda contestada de R$ 90,00 termina em " + due(dp) + ". Sem defesa, R$ 70,00 ficam com o cliente."})
	if n := day(9.9); n != 0 || warned() != nil {
		t.Fatalf("just before the end: %d ended", n)
	}

	if n := day(10.1); n != 3 {
		t.Fatalf("at the end: %d ended", n)
	}
	got := st.delivered()
	if len(got["dispute.lost"]) != 1 || got["dispute.lost"][0]["id"] != ds.ID || got["dispute.lost"][0]["status"] != "accepted" || len(got["dispute.represented"]) != 2 {
		t.Fatalf("webhooks: %v", got)
	}
	if d := st.dispute(dd.ID); d["status"] != "represented" || num(d["represented_amount"]) != 6000 || d["evidence"].(map[string]any)["explanation"] != "entregue em mãos" || d["evidence"].(map[string]any)["auto_evidence"] == nil {
		t.Fatalf("the draft: %v", d)
	}
	if d := st.dispute(dp.ID); d["status"] != "represented" || num(d["represented_amount"]) != 2000 {
		t.Fatalf("the part returned: %v", d)
	}
	owner.gets(
		[2]string{"dispute.lost " + ds.ID, "Loja: a contestação de R$ 50,00 terminou a favor do cliente."},
		[2]string{"dispute.represented " + dd.ID, "Loja: o prazo da contestação de R$ 60,00 terminou, e a defesa que você tinha salvo foi enviada."},
		[2]string{"dispute.represented " + dp.ID, "Loja: da venda contestada de R$ 90,00, R$ 70,00 ficam com o cliente. Os outros R$ 20,00 ele já tinha recebido de volta, e essa parte nós contestamos com a prova."})
	if n := day(11); n != 0 || st.wallet(account) != before {
		t.Fatalf("ended again: %d, wallet %d → %d", n, before, st.wallet(account))
	}

	// A platform that was down until after the last reminder's time sends that one only.
	st.delivered()
	st.chargeback("DOWN", silent, "consumer_dispute", 1)
	if day(9); len(warned()) != 0 { // the sale was charged back before, so this one was answered at once
		t.Fatal("reminded of an answered dispute")
	}
	again, _ := st.settled(merchant, terminal, 5000)
	st.chargeback("DOWN-2", again, "fraud", 5000)
	if day(9); len(warned()) != 1 {
		t.Fatal("not one reminder")
	}
	if day(9.1); warned() != nil {
		t.Fatal("reminded again")
	}
	st.verify("deadlines")
}

// The issuer can give in before anybody answered, and can give back a part.
func TestHowDisputesEnd(t *testing.T) {
	st := newStack(t)
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "A")
	st.settled(merchant, terminal, 80_000)
	sale := func() string { pi, _ := st.settled(merchant, terminal, 5000); return pi }

	a := sale()
	before := st.wallet(account)
	st.chargeback("A", a, "fraud", 5000)
	if d, err := st.ends("A", payments.NoticeWon, 0); err != nil || d.Status != payments.DisputeWon || d.Recovered != 5000 || d.Represented != nil || st.wallet(account) != before {
		t.Fatalf("withdrawn before an answer: %+v %v", d, err)
	}
	if d, err := st.ends("A", payments.NoticeWon, 0); err != nil || d.Recovered != 5000 || st.wallet(account) != before {
		t.Fatalf("the notice again: %+v %v", d, err)
	}

	b := sale()
	before = st.wallet(account)
	d := st.chargeback("B", b, "consumer_dispute", 5000)
	st.call("POST", "/v1/disputes/"+d.ID+"/evidence", map[string]any{"explanation": "entregue", "submit": true}, 200)
	if _, err := st.ends("B", payments.NoticeWon, 5001); !errors.Is(err, payments.ErrInvalid) {
		t.Fatalf("more than the chargeback took: %v", err)
	}
	won, err := st.ends("B", payments.NoticeWon, 1200)
	if err != nil || won.Recovered != 1200 || st.wallet(account) != before-3800 {
		t.Fatalf("a part won: %+v %v, wallet %d → %d", won, err, before, st.wallet(account))
	}
	if _, r := st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": b}, 201); num(r["amount"]) != 1200 {
		t.Fatalf("what is left to refund: %v", r)
	}

	// An approval that never became a sale cannot be charged back here.
	c := sale()
	st.exec(`UPDATE payment_intents SET amount_captured = 0 WHERE id = $1`, c)
	_, err = st.svc.ApplyDisputeNotice(context.Background(), tenant, payments.DisputeNotice{Event: payments.NoticeOpened, Scheme: "visa", NetworkCaseID: "C", ReasonCode: "13.1", Category: "fraud", Amount: 1, PaymentIntentID: c, EvidenceDueAt: time.Now(), Source: "test"})
	if !errors.Is(err, payments.ErrInvalid) || !strings.Contains(err.Error(), "sponsor") {
		t.Fatalf("a sale that took no money: %v", err)
	}
	st.exec(`UPDATE payment_intents SET amount_captured = 5000 WHERE id = $1`, c)
	st.verify("how disputes end")
}

// A shop's documents go with its answer. They are sealed, belong to one dispute, and are forgotten
// half a year after it ended.
func TestDisputeFiles(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	merchant, _, terminal := st.tiered(cnpj("112223330001"), "A")
	st.settled(merchant, terminal, 80_000)
	pi, _ := st.settled(merchant, terminal, 5000)
	elsewhere, _ := st.settled(merchant, terminal, 5000)
	d, other := st.chargeback("CASE", pi, "consumer_dispute", 5000), st.chargeback("OTHER", elsewhere, "consumer_dispute", 5000)
	path := "/v1/disputes/" + d.ID
	png := []byte("\x89PNG\r\n\x1a\nassinatura")

	for name, bad := range map[string][]byte{"nothing": {}, "a page": []byte("<html><script>alert(1)</script>"), "an archive": []byte("PK\x03\x04comprovante"), "text": []byte("entregue")} {
		if out := st.document(d.ID, bad, 422); out["code"] != "invalid_request" {
			t.Errorf("%s: %v", name, out)
		}
	}
	big := append(slices.Clone(pdf), bytes.Repeat([]byte("x"), payments.MaxDisputeFile-len(pdf))...)
	first := st.document(d.ID, big, 201) // the largest there may be
	if out := st.document(d.ID, append(big, 'x'), 413); !strings.Contains(str(out["detail"]), "4 MiB") {
		t.Errorf("too large: %v", out)
	}
	if code, b, _ := st.send(st.key, "POST", "/v1/disputes/"+d.ID+"/evidence", append([]byte(`{"explanation":"`), bytes.Repeat([]byte("x"), 2<<20)...)); code != 413 || !strings.Contains(string(b), "1 MiB") {
		t.Errorf("an answer as large as a file: HTTP %d %s", code, b)
	}
	slip := st.document(d.ID, pdf, 201)
	photo := st.document(d.ID, png, 201)
	if slip["object"] != "dispute_file" || slip["content_type"] != "application/pdf" || num(slip["size"]) != int64(len(pdf)) || photo["content_type"] != "image/png" {
		t.Fatalf("the files: %v %v", slip, photo)
	}
	code, got, h := st.send(st.key, "GET", path+"/files/"+str(slip["id"]), nil)
	if code != 200 || !bytes.Equal(got, pdf) || h.Get("Content-Type") != "application/pdf" || h.Get("Content-Disposition") != `attachment; filename="`+str(slip["id"])+`.pdf"` || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("read back: HTTP %d %v", code, h)
	}
	var kept int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM dispute_files WHERE sealed LIKE '%nota de entrega%' OR sealed NOT LIKE 'sealed.v1.%'`).Scan(&kept); err != nil || kept != 0 {
		t.Fatalf("%d documents in the clear (%v)", kept, err)
	}

	// Only this dispute's own files go with the answer, each once.
	foreign := st.document(other.ID, pdf, 201)
	st.call("GET", path+"/files/"+str(foreign["id"]), nil, 404)
	for _, bad := range [][]string{{str(foreign["id"])}, {"file_unknown"}, {str(slip["id"]), str(slip["id"])}} {
		st.call("POST", path+"/evidence", map[string]any{"files": bad, "explanation": "x"}, 422)
	}
	st.call("POST", path+"/evidence", map[string]any{"files": []string{}, "explanation": "  ", "use_auto_evidence": false}, 422)
	if n := len(st.dispute(d.ID)["files"].([]any)); n != 3 {
		t.Fatalf("%d files", n)
	}

	// A draft follows what is added and taken back.
	named := func(view map[string]any) (ids []string) {
		for _, f := range view["evidence"].(map[string]any)["files"].([]any) {
			ids = append(ids, str(f))
		}
		return ids
	}
	st.call("POST", path+"/evidence", map[string]any{"files": []string{str(slip["id"])}, "explanation": "entregue"}, 200)
	st.call("DELETE", path+"/files/"+str(first["id"]), nil, 204)
	st.call("DELETE", path+"/files/"+str(first["id"]), nil, 404)
	order := st.document(d.ID, png, 201)
	if got := named(st.dispute(d.ID)); !slices.Equal(got, []string{str(slip["id"]), str(order["id"])}) {
		t.Fatalf("the draft names %v", got)
	}
	st.call("DELETE", path+"/files/"+str(slip["id"]), nil, 204)
	if got := named(st.dispute(d.ID)); !slices.Equal(got, []string{str(order["id"])}) {
		t.Fatalf("the draft names %v", got)
	}
	for range 3 {
		st.document(d.ID, pdf, 201)
	}
	if out := st.document(d.ID, pdf, 409); !strings.Contains(str(out["detail"]), "5 files") {
		t.Errorf("a sixth file: %v", out)
	}

	// Left out, all of them go. Then nothing changes any more.
	_, sent := st.call("POST", path+"/evidence", map[string]any{"explanation": "entregue", "submit": true}, 200)
	if got := named(sent); len(got) != 5 || sent["status"] != "represented" {
		t.Fatalf("sent with %v", got)
	}
	st.document(d.ID, pdf, 409)
	st.call("DELETE", path+"/files/"+str(order["id"]), nil, 409)
	st.document("dp_unknown", pdf, 404)

	// Half a year after the end the documents are gone; that they were there is still known.
	if _, err := st.ends("CASE", payments.NoticeLost, 0); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(payments.DisputeFileRetention)
	if n, err := st.svc.PurgeDisputeFiles(ctx, later.Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("%d deleted too early (%v)", n, err)
	}
	if n, err := st.svc.PurgeDisputeFiles(ctx, later.Add(time.Hour)); err != nil || n != 5 {
		t.Fatalf("%d deleted (%v)", n, err)
	}
	if f := st.dispute(d.ID)["files"].([]any); len(f) != 5 || f[0].(map[string]any)["deleted"] != true || str(f[0].(map[string]any)["sha256"]) == "" {
		t.Fatalf("after the retention: %v", f)
	}
	st.call("GET", path+"/files/"+str(order["id"]), nil, 404)
	if code, _, _ := st.send(st.key, "GET", "/v1/disputes/"+other.ID+"/files/"+str(foreign["id"]), nil); code != 200 {
		t.Fatalf("an open dispute's document: HTTP %d", code)
	}
}

// Operations see which answers are still to be filed with the sponsor, and note what they filed.
func TestFilingDisputes(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	merchant, _, terminal := st.tiered(cnpj("112223330001"), "A")
	st.settled(merchant, terminal, 80_000)
	var ds []*payments.Dispute
	for i := range 3 {
		pi, _ := st.settled(merchant, terminal, 5000)
		ds = append(ds, st.chargeback(fmt.Sprintf("CASE-%d", i), pi, "consumer_dispute", 5000))
	}
	queue := func(view string) (ids []string) {
		t.Helper()
		rows, more, err := st.svc.DisputeQueue(ctx, tenant, view, "")
		if err != nil || more {
			t.Fatal(more, err)
		}
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		return ids
	}
	if got := queue("unanswered"); !slices.Equal(got, []string{ds[0].ID, ds[1].ID, ds[2].ID}) || queue("to_file") != nil {
		t.Fatalf("unanswered: %v", got)
	}
	if _, err := st.svc.FileDispute(ctx, tenant, ds[0].ID, "SP-1", "ops:ana"); !errors.Is(err, payments.ErrConflict) {
		t.Fatalf("filed without an answer: %v", err)
	}
	for _, d := range ds[:2] {
		st.call("POST", "/v1/disputes/"+d.ID+"/evidence", map[string]any{"explanation": "entregue", "submit": true}, 200)
	}
	if got := queue("to_file"); !slices.Equal(got, []string{ds[0].ID, ds[1].ID}) || len(queue("unanswered")) != 1 {
		t.Fatalf("to file: %v", got)
	}
	unfiled := func() string {
		return strings.TrimPrefix(st.metric("goonerspay_disputes_unfiled"), "goonerspay_disputes_unfiled ")
	}
	if unfiled() != "0" {
		t.Fatalf("%s late on the same day", unfiled())
	}
	st.exec(`UPDATE disputes SET submitted_at = now() - interval '25 hours' WHERE status = 'represented'`)
	if unfiled() != "2" {
		t.Fatalf("%s late a day later", unfiled())
	}
	if _, err := st.svc.FileDispute(ctx, tenant, ds[0].ID, " ", "ops:ana"); !errors.Is(err, payments.ErrInvalid) {
		t.Fatalf("filed without a reference: %v", err)
	}
	if _, err := st.svc.FileDispute(ctx, tenantB, ds[0].ID, "SP-1", "ops:ana"); !errors.Is(err, payments.ErrNotFound) {
		t.Fatalf("filed for another tenant: %v", err)
	}
	d, err := st.svc.FileDispute(ctx, tenant, ds[0].ID, "SP-1", "ops:ana")
	if err != nil || d.FiledAt == "" || unfiled() != "1" {
		t.Fatalf("filed: %+v %v", d, err)
	}
	st.exec(`UPDATE disputes SET filed_at = filed_at - interval '1 hour' WHERE filed_at IS NOT NULL`)
	filed := str(st.dispute(d.ID)["filed_at"])
	if d, err = st.svc.FileDispute(ctx, tenant, ds[0].ID, "SP-2", "ops:bia"); err != nil || d.FiledAt != filed {
		t.Fatalf("the reference corrected: %+v %v", d, err)
	}
	c, err := st.svc.GetDisputeCase(ctx, tenant, ds[0].ID)
	if err != nil || c.FiledReference != "SP-2" || c.FiledBy != "ops:bia" || c.Merchant.TradeName != "Loja" || c.Sale.Last4 != "1111" || c.Sale.Amount != 5000 || len(c.History) != 2 || c.History[1].Event != "represented" {
		t.Fatalf("the case: %+v %v", c, err)
	}
	var notes int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM ops_audit WHERE action = 'dispute.filed' AND target = $1`, ds[0].ID).Scan(&notes); err != nil || notes != 2 {
		t.Fatalf("%d entries in the audit trail (%v)", notes, err)
	}
	if got := queue("filed"); !slices.Equal(got, []string{ds[0].ID}) {
		t.Fatalf("filed: %v", got)
	}
	if _, err := st.ends("CASE-0", payments.NoticePreArbitration, 0); err != nil || !slices.Equal(queue("filed"), []string{ds[0].ID}) {
		t.Fatalf("before arbitration: %v %v", err, queue("filed"))
	}
	if _, err := st.ends("CASE-0", payments.NoticeLost, 0); err != nil || !slices.Equal(queue("closed"), []string{ds[0].ID}) {
		t.Fatalf("closed: %v %v", err, queue("closed"))
	}
	if _, _, err := st.svc.DisputeQueue(ctx, tenant, "everything", ""); !errors.Is(err, payments.ErrInvalid) {
		t.Fatalf("a view that is none: %v", err)
	}
	if got := st.ledgerBalance(ledger.SchemePayable("visa")); got != 15000 {
		t.Fatalf("owed to the scheme: %d", got)
	}
}
