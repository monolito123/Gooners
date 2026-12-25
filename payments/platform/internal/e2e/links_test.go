package e2e

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// visit opens a payment page, or something under it, as a customer's browser does: nobody signs in.
func (st *stack) visit(method, address string) (code int, h http.Header, body string) {
	st.t.Helper()
	path, ok := strings.CutPrefix(address, "https://pay.goonerspay.example")
	if !ok {
		st.t.Fatalf("not a payment page: %s", address)
	}
	req, _ := http.NewRequest(method, st.api+path, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		st.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

// begins has a customer press the page's button.
func (st *stack) begins(address string, want int) map[string]any {
	st.t.Helper()
	code, _, body := st.visit("POST", address+"/payments")
	var out map[string]any
	_ = json.Unmarshal([]byte(body), &out)
	if code != want {
		st.t.Fatalf("POST %s/payments: HTTP %d, want %d: %s", address, code, want, body)
	}
	return out
}

// stands is how the page finds a payment it began.
func (st *stack) stands(address, id string) map[string]any {
	st.t.Helper()
	code, _, body := st.visit("GET", address+"/payments/"+id)
	var out map[string]any
	if _ = json.Unmarshal([]byte(body), &out); code != 200 {
		st.t.Fatalf("GET %s/payments/%s: HTTP %d: %s", address, id, code, body)
	}
	return out
}

// shows checks what a page says.
func (st *stack) shows(address string, code int, words ...string) {
	st.t.Helper()
	got, _, page := st.visit("GET", address)
	if got != code {
		st.t.Fatalf("%s: HTTP %d, want %d", address, got, code)
	}
	for _, w := range words {
		if !strings.Contains(page, w) {
			st.t.Fatalf("%s does not say %q:\n%s", address, w, page)
		}
	}
}

// link makes a payment link.
func (st *stack) link(merchant string, in map[string]any, want int) map[string]any {
	st.t.Helper()
	body := map[string]any{"merchant_id": merchant, "title": "Assinatura de dezembro", "amount": 4500}
	for k, v := range in {
		body[k] = v
	}
	_, l := st.call("POST", "/v1/payment-links", body, want)
	return l
}

// shop creates a merchant that takes Pix without a fee, with a trade name of its own.
func (st *stack) shop(document, name string) (merchant, account string) {
	st.t.Helper()
	_, m := st.call("POST", "/v1/merchants", map[string]any{
		"legal": map[string]any{"document": map[string]any{"type": "cnpj", "number": document}, "legal_name": "Maria da Silva 12345678909", "trade_name": name, "mcc": "5812", "city": "São Paulo"},
		"plan":  map[string]any{"CreditBps": 319, "DebitBps": 137, "InstallmentBps": 499, "PixBps": 0, "Tier": "A", "Instant": true},
	}, 201)
	return str(m["id"]), str(m["account_id"])
}

// Payment links that any number of customers pay (docs/02 §4.8).
func TestPaymentLinks(t *testing.T) {
	ck := &clock{}
	st := newStack(t, func(c *payments.Config) { c.Now, c.ReportingName = ck.now, "goonersPAY Pagamentos Ltda" })
	ctx := context.Background()
	merchant, account := st.shop(cnpj("112223330001"), "Café Aurora & Cia")
	phone := st.reader(st.relayURL)
	st.call("PUT", "/v1/merchants/"+merchant+"/nostr-notices", map[string]any{"npub": phone.npub, "relays": []string{st.relayURL}, "events": []string{"payment_link.paid"}}, 200)
	phone.gets([2]string{"", "Café Aurora & Cia: os avisos da loja chegam nesta conta a partir de agora, sobre links pagos. Ninguém lê o que for respondido aqui."})

	l := st.link(merchant, map[string]any{"title": " Assinatura  de <b>dezembro</b> ", "expires_at": ck.now().Add(48 * time.Hour).Format(time.RFC3339)}, 201)
	id, address := str(l["id"]), str(l["url"])
	if address != "https://pay.goonerspay.example/l/cafe-aurora-cia/assinatura-de-b-dezembro-b" || l["object"] != "payment_link" || l["status"] != "open" || l["title"] != "Assinatura de <b>dezembro</b>" ||
		num(l["amount"]) != 4500 || l["single_use"] != false || !strings.HasPrefix(str(l["created_by"]), "api:") || num(l["payments"].(map[string]any)["count"]) != 0 {
		t.Fatalf("a link: %v", l)
	}
	if same := st.link(merchant, map[string]any{"title": "Assinatura de b dezembro b"}, 201); !strings.HasSuffix(str(same["url"]), "/assinatura-de-b-dezembro-b-2") {
		t.Fatalf("another with the same words: %v", same)
	}

	// Anybody may read the page: it shows the shop as customers know it, and nothing typed into it runs.
	st.shows(address, 200, "Café Aurora &amp; Cia", "Assinatura de &lt;b&gt;dezembro&lt;/b&gt;", "R$\u00a045,00", "CNPJ 11.222.333/0001-81", "São Paulo", "Pagar com Pix",
		"Dá para pagar até", "goonersPAY Pagamentos Ltda", "Ambiente de testes", `property="og:title" content="Café Aurora &amp; Cia: Assinatura de &lt;b&gt;dezembro&lt;/b&gt;"`)
	_, h, page := st.visit("GET", address)
	if strings.Contains(page, "12345678909") || h.Get("X-Robots-Tag") != "noindex" || h.Get("Cache-Control") != "no-store" || h.Get("Referrer-Policy") != "no-referrer" ||
		!strings.Contains(h.Get("Content-Security-Policy"), "script-src 'self'") || strings.Contains(page, "<b>") {
		t.Fatalf("the page gives away what it should not, or may be kept: %v\n%s", h, page)
	}
	var opened int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM payment_intents`).Scan(&opened); err != nil || opened != 0 {
		t.Fatalf("reading the page opened %d payments (%v)", opened, err)
	}
	for _, asset := range []string{"pay.js", "pay.css", "qr.js", "qrcode.js", "claim.css", "tokens.css"} {
		if code, _, body := st.visit("GET", "https://pay.goonerspay.example/l/"+asset); code != 200 || len(body) < 200 {
			t.Fatalf("%s: HTTP %d", asset, code)
		}
		if asset != "qr.js" && !strings.Contains(page, `"/l/`+asset+`"`) {
			t.Fatalf("the page does not load %s", asset)
		}
	}
	for _, nothing := range []string{"cafe-aurora-cia", "cafe-aurora-cia/outro", "outra-loja/assinatura-de-b-dezembro-b", "app.js"} {
		st.shows("https://pay.goonerspay.example/l/"+nothing, 404, "Link não encontrado")
	}

	// Two customers pay at the same time, each a charge of their own.
	first, second := st.begins(address, 200), st.begins(address, 200)
	if first["id"] == second["id"] || first["br_code"] == second["br_code"] || first["status"] != "open" || num(first["amount"]) != 4500 || !strings.HasPrefix(str(first["br_code"]), "000201") ||
		num(first["expires_in"]) < 1700 || num(first["expires_in"]) > 1800 || len(first) != 5 {
		t.Fatalf("two customers: %v and %v", first, second)
	}
	st.call("POST", "/v1/sandbox/pix/payments/"+str(first["id"]), nil, 200)
	paid := st.stands(address, str(first["id"]))
	if paid["status"] != "paid" || !strings.HasPrefix(str(paid["receipt_url"]), "https://r.goonerspay.example/c#k=") || paid["br_code"] != nil || st.stands(address, str(second["id"]))["status"] != "open" {
		t.Fatalf("one of them paid: %v", paid)
	}
	if code, _, _ := st.visit("GET", strings.Replace(address, "dezembro-b", "dezembro-b-2", 1)+"/payments/"+str(first["id"])); code != 404 {
		t.Fatalf("another link shows the payment: HTTP %d", code)
	}
	pi := st.intent(str(first["id"]))
	if pi["payment_link_id"] != id || pi["description"] != l["title"] || pi["status"] != "captured" || st.wallet(account) != 4500 {
		t.Fatalf("the sale: %v, wallet %d", pi, st.wallet(account))
	}
	got := st.delivered()
	if evs := got["payment_link.paid"]; len(evs) != 1 || evs[0]["id"] != id || evs[0]["payment_intent_id"] != first["id"] || num(evs[0]["amount"]) != 4500 || evs[0]["merchant_id"] != merchant {
		t.Fatalf("webhooks: %v", got)
	}
	if evs := got["payment_intent.captured"]; len(evs) != 1 || evs[0]["payment_link_id"] != id {
		t.Fatalf("the sale's webhook: %v", evs)
	}
	phone.gets([2]string{"payment_link.paid " + id, "Café Aurora & Cia: Link pago: Assinatura de <b>dezembro</b>, R$ 45,00 por Pix."})
	_, now := st.call("GET", "/v1/payment-links/"+id, nil, 200)
	if p := now["payments"].(map[string]any); now["status"] != "open" || num(p["count"]) != 1 || num(p["amount"]) != 4500 || p["last_payment_intent_id"] != first["id"] {
		t.Fatalf("the link after a payment: %v", now)
	}

	// The shop closes it. Who already has a code may still pay, and nobody else begins.
	if _, closed := st.call("POST", "/v1/payment-links/"+id+"/close", nil, 200); closed["status"] != "closed" || closed["closed_at"] == nil {
		t.Fatalf("closed: %v", closed)
	}
	st.begins(address, 409)
	st.shows(address, 200, "A loja encerrou este link")
	st.call("POST", "/v1/sandbox/pix/payments/"+str(second["id"]), nil, 200)
	if p := st.stands(address, str(second["id"])); p["status"] != "paid" || st.wallet(account) != 9000 {
		t.Fatalf("paid after the shop closed the link: %v", p)
	}

	// One that ends on a day.
	ends := st.link(merchant, map[string]any{"title": "Natal", "expires_at": ck.now().Add(time.Hour).Format(time.RFC3339)}, 201)
	ck.advance(61 * time.Minute)
	if _, x := st.call("GET", "/v1/payment-links/"+str(ends["id"]), nil, 200); x["status"] != "expired" {
		t.Fatalf("its time is over: %v", x)
	}
	st.begins(str(ends["url"]), 409)
	st.shows(str(ends["url"]), 200, "Este link venceu")

	// The bank does not answer: nothing is left behind, and who tries again gets a code.
	late := st.link(merchant, map[string]any{"title": "Ingresso"}, 201)
	st.pspControl("/sim/parar/PUT/4")
	if out := st.begins(str(late["url"]), 503); out["code"] != "upstream_unavailable" || out["detail"] != "" {
		t.Fatalf("without the bank: %v", out)
	}
	if p := st.begins(str(late["url"]), 200); p["status"] != "open" {
		t.Fatalf("the bank is back: %v", p)
	}
	_, list := st.call("GET", "/v1/payment-intents?merchant_id="+merchant+"&status=canceled", nil, 200)
	if c := list["data"].([]any); len(c) != 1 || c[0].(map[string]any)["cancellation_reason"] != "abandoned" {
		t.Fatalf("what the bank's silence left: %v", c)
	}
	// The same when the server stops while the bank answers.
	if _, err := st.pool.Exec(ctx, `UPDATE payment_intents SET status = 'processing', updated_at = now() - interval '1 hour' WHERE payment_link_id = $1 AND status = 'requires_action'`, late["id"]); err != nil {
		t.Fatal(err)
	}
	if n, err := st.svc.FinishInterruptedPayments(ctx); err != nil || n != 1 {
		t.Fatalf("interrupted: %d %v", n, err)
	}
	if _, x := st.call("GET", "/v1/payment-links/"+str(late["id"]), nil, 200); x["status"] != "open" || num(x["payments"].(map[string]any)["count"]) != 0 {
		t.Fatalf("after an interruption: %v", x)
	}

	// A link takes no more customers at a time than it can.
	if _, err := st.pool.Exec(ctx, `INSERT INTO payment_intents (id, tenant_id, merchant_id, status, amount, currency, channel, capture_method, installments, installment_type, payment_link_id, created_at)
		SELECT 'pi_filler' || n, tenant_id, merchant_id, 'requires_action', amount, 'BRL', 'pix', 'automatic', 1, 'none', id, $2 FROM payment_links, generate_series(1, 300) n WHERE id = $1`, late["id"], ck.now()); err != nil {
		t.Fatal(err)
	}
	if code, h, body := st.visit("POST", str(late["url"])+"/payments"); code != 429 || h.Get("Retry-After") != "60" {
		t.Fatalf("a full link: HTTP %d %v %s", code, h, body)
	}
	ck.advance(31 * time.Minute) // their codes are over
	st.begins(str(late["url"]), 200)

	// The shop stops taking payments.
	st.exec(`UPDATE merchants SET status = 'restricted' WHERE id = $1`, merchant)
	st.begins(str(late["url"]), 409)
	st.shows(str(late["url"]), 200, "A loja não está recebendo pagamentos")
	st.link(merchant, nil, 409)
	st.exec(`UPDATE merchants SET status = 'active' WHERE id = $1`, merchant)

	// The console and the apps know a refusal by its words.
	for _, c := range []struct {
		in    map[string]any
		words string
	}{
		{map[string]any{"title": "  "}, ": title says what"},
		{map[string]any{"title": strings.Repeat("a", 81)}, ": title says what"},
		{map[string]any{"amount": 0}, "amount"},
		{map[string]any{"amount": 100_000_001}, " above the limit of 100000000 centavos"},
		{map[string]any{"expires_at": ck.now().Add(-24 * time.Hour).Format(time.RFC3339)}, "expires_at"},
		{map[string]any{"expires_at": ck.now().Add(2 * 366 * 24 * time.Hour).Format(time.RFC3339)}, "expires_at"},
		{map[string]any{"expires_at": "amanhã"}, "expires_at"},
	} {
		if p := st.link(merchant, c.in, 422); p["code"] != "invalid_request" || !strings.Contains(str(p["detail"]), c.words) {
			t.Fatalf("%v: %v", c.in, p)
		}
	}

	// The list, newest first.
	_, all := st.call("GET", "/v1/payment-links?merchant_id="+merchant, nil, 200)
	_, one := st.call("GET", "/v1/payment-links?merchant_id="+merchant+"&limit=1", nil, 200)
	_, rest := st.call("GET", "/v1/payment-links?merchant_id="+merchant+"&starting_after="+str(one["next_cursor"]), nil, 200)
	_, open := st.call("GET", "/v1/payment-links?status=open", nil, 200)
	_, over := st.call("GET", "/v1/payment-links?status=expired", nil, 200)
	st.call("GET", "/v1/payment-links?status=lost", nil, 422)
	if ls := all["data"].([]any); len(ls) != 4 || ls[0].(map[string]any)["id"] != late["id"] || one["has_more"] != true || len(rest["data"].([]any)) != 3 || len(open["data"].([]any)) != 2 || len(over["data"].([]any)) != 1 {
		t.Fatalf("the lists: %v, %v, %v, open %v, expired %v", all, one, rest, open, over)
	}
	other := st.partner(tenantB)
	other.call("GET", "/v1/payment-links/"+id, nil, 404)
	other.call("POST", "/v1/payment-links/"+id+"/close", nil, 404)
	other.link(merchant, nil, 404)
	if _, none := other.call("GET", "/v1/payment-links", nil, 200); len(none["data"].([]any)) != 0 {
		t.Fatalf("another partner sees them: %v", none)
	}
	st.exec(`INSERT INTO payment_links (id, tenant_id, merchant_id, slug, title, amount, single_use, created_by, created_at) SELECT 'plink_filler' || n, tenant_id, merchant_id, 'bolo' || CASE n WHEN 1 THEN '' ELSE '-' || n END, 'Bolo', 100, false, 'test', created_at
		FROM payment_links, generate_series(1, 100) n WHERE id = $1`, id)
	if p := st.link(merchant, map[string]any{"title": "Bolo"}, 409); !strings.Contains(str(p["detail"]), "too many links with this title") {
		t.Fatalf("a hundred cakes: %v", p)
	}
	st.verify("links")
}

// A link that is paid once is what one customer owes: whoever opens it gets the same charge.
func TestLinkPaidOnce(t *testing.T) {
	ck := &clock{}
	st := newStack(t, func(c *payments.Config) { c.Now = ck.now })
	ctx := context.Background()
	merchant, account := st.shop(cnpj("112223330001"), "Oficina do Zé")
	once := map[string]any{"title": "Revisão do Gol", "amount": 38_000, "single_use": true}
	l := st.link(merchant, once, 201)
	address := str(l["url"])
	if !regexp.MustCompile(`^https://pay\.goonerspay\.example/l/oficina-do-ze/[a-z0-9]{10}$`).MatchString(address) || l["single_use"] != true {
		t.Fatalf("its address can be guessed: %v", l)
	}
	if ends := moment(t, l["expires_at"]).Sub(ck.now()); ends < 7*24*time.Hour-time.Minute || ends > 7*24*time.Hour {
		t.Fatalf("it ends in %v", ends)
	}

	// Several people open it at the same moment. The customer pays one charge, not eight.
	var wg sync.WaitGroup
	got := make([]map[string]any, 8)
	for i := range got {
		wg.Go(func() { got[i] = st.begins(address, 200) })
	}
	wg.Wait()
	pi := str(got[0]["id"])
	for _, p := range got {
		if p["id"] != pi || p["status"] != "open" && p["status"] != "opening" {
			t.Fatalf("not the same charge: %v", got)
		}
	}
	if p := st.begins(address, 200); p["id"] != pi || p["status"] != "open" || p["br_code"] == nil {
		t.Fatalf("the code again: %v", p)
	}

	// Nobody pays in time. The next one to open it gets another code.
	ck.advance(32 * time.Minute)
	if p := st.stands(address, pi); p["status"] != "open" || p["expires_in"] != nil {
		t.Fatalf("its time is over, and the bank was not asked yet: %v", p)
	}
	if n, err := st.svc.CloseCharges(ctx, ck.now()); err != nil || n != 1 {
		t.Fatalf("unpaid: %d %v", n, err)
	}
	if p := st.stands(address, pi); p["status"] != "over" {
		t.Fatalf("nobody paid: %v", p)
	}
	next := st.begins(address, 200)
	if next["id"] == pi || next["status"] != "open" {
		t.Fatalf("another code: %v", next)
	}
	st.call("POST", "/v1/sandbox/pix/payments/"+str(next["id"]), nil, 200)
	if _, x := st.call("GET", "/v1/payment-links/"+str(l["id"]), nil, 200); x["status"] != "paid" || st.wallet(account) != 38_000 {
		t.Fatalf("paid: %v", x)
	}
	st.begins(address, 409)
	st.shows(address, 200, "Já foi pago", `href="https://r.goonerspay.example/c#k=`)
	if _, p := st.call("POST", "/v1/payment-links/"+str(l["id"])+"/close", nil, 409); p["code"] != "conflict" || !strings.HasSuffix(str(p["detail"]), " was already paid") {
		t.Fatalf("closing one that was paid: %v", p)
	}
	// Its money goes back: it was paid all the same, and is not open again.
	st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": next["id"]}, 201)
	st.begins(address, 409)

	// The shop closes one while the customer looks at the code: the bank takes no payment for it.
	l = st.link(merchant, once, 201)
	p := st.begins(str(l["url"]), 200)
	if _, x := st.call("POST", "/v1/payment-links/"+str(l["id"])+"/close", nil, 200); x["status"] != "closed" {
		t.Fatalf("closed: %v", x)
	}
	if x := st.stands(str(l["url"]), str(p["id"])); x["status"] != "over" || st.intent(str(p["id"]))["cancellation_reason"] != "abandoned" {
		t.Fatalf("its code: %v", x)
	}
	if code, _ := st.call("POST", "/v1/sandbox/pix/payments/"+str(p["id"]), nil, 0); code < 400 {
		t.Fatalf("a closed link was paid: %d", code)
	}

	// The customer had already paid, and the bank's message got lost.
	l = st.link(merchant, once, 201)
	p = st.begins(str(l["url"]), 200)
	st.pspControl("/sim/pagar/" + strings.ToLower(strings.TrimPrefix(str(p["id"]), "pi_")) + "px?webhook=false")
	before := st.wallet(account)
	if _, p := st.call("POST", "/v1/payment-links/"+str(l["id"])+"/close", nil, 409); p["code"] != "already_paid" {
		t.Fatalf("closing one the customer had paid: %v", p)
	}
	if _, x := st.call("GET", "/v1/payment-links/"+str(l["id"]), nil, 200); x["status"] != "paid" || st.wallet(account) != before+38_000 {
		t.Fatalf("closed too late: %v", x)
	}

	// The shop closes it while the bank is making the charge: nobody gets to see its code.
	l = st.link(merchant, once, 201)
	st.exec(`CREATE FUNCTION close_link() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN UPDATE payment_links SET closed_at = now() WHERE id = NEW.payment_link_id; RETURN NEW; END $$`)
	st.exec(`CREATE TRIGGER close_link BEFORE UPDATE ON payment_intents FOR EACH ROW WHEN (NEW.status = 'processing') EXECUTE FUNCTION close_link()`)
	st.begins(str(l["url"]), 409)
	st.exec(`DROP TRIGGER close_link ON payment_intents`)
	var left string
	if err := st.pool.QueryRow(ctx, `SELECT string_agg(status || ' ' || COALESCE(cancellation_reason, ''), ',') FROM payment_intents WHERE payment_link_id = $1`, l["id"]).Scan(&left); err != nil || left != "canceled abandoned" {
		t.Fatalf("the charge of a link closed meanwhile: %q %v", left, err)
	}

	// The same, and the server stops before it hears of it.
	l = st.link(merchant, once, 201)
	hold := st.interruptions("UPDATE", "payment_intents", `WHEN (NEW.status = 'requires_action')`)
	st.begins(str(l["url"]), 503)
	hold()
	st.exec(`UPDATE payment_links SET closed_at = now() WHERE id = $1`, l["id"])
	st.exec(`UPDATE payment_intents SET updated_at = now() - interval '1 hour' WHERE status = 'processing'`)
	if n, err := st.svc.FinishInterruptedPayments(ctx); err != nil || n != 1 {
		t.Fatalf("interrupted: %d %v", n, err)
	}
	st.begins(str(l["url"]), 409)
	st.verify("paid once")
}

// A shop's name is its own for good, whichever partner it came with (docs/03 §4.5).
func TestPublicNames(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	other := st.partner(tenantB)
	first, _ := st.shop(cnpj("112223330001"), "Café Aurora")
	second, _ := st.shop(cnpj("223334440001"), "CAFE AURORA!")
	theirs, _ := other.shop(cnpj("334445550001"), "Café  Aurora")
	name := func(st *stack, merchant string) string {
		t.Helper()
		_, p := st.call("GET", "/v1/merchants/"+merchant+"/public-profile", nil, 200)
		return str(p["name"])
	}
	if n := name(st, first); n != "" {
		t.Fatalf("a name nobody asked for: %q", n)
	}
	old := str(st.link(first, nil, 201)["url"])
	st.link(second, nil, 201)
	other.link(theirs, nil, 201)
	if a, b, c := name(st, first), name(st, second), name(other, theirs); a != "cafe-aurora" || b != "cafe-aurora-2" || c != "cafe-aurora-3" {
		t.Fatalf("names: %q, %q, %q", a, b, c)
	}
	// Eight links at once give a shop one name.
	third, _ := st.shop(cnpj("445556660001"), "Pão & Cia")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { st.link(third, nil, 201) })
	}
	wg.Wait()
	if n := name(st, third); n != "pao-cia" {
		t.Fatalf("eight links at once: %q", n)
	}
	// One that would pass for the platform, or that has too few letters, gets a name that says nothing.
	for i, trade := range []string{"goonersPAY Suporte", "Pix", "Zé", "日本"} {
		m, _ := st.shop(cnpj([]string{"556667770001", "667778880001", "778889990001", "889990000001"}[i]), trade)
		st.link(m, nil, 201)
		if n := name(st, m); !regexp.MustCompile(`^loja-[a-z0-9]{4}$`).MatchString(n) {
			t.Fatalf("%s is called %q", trade, n)
		}
	}

	put := func(st *stack, merchant, name string, want int) map[string]any {
		t.Helper()
		_, p := st.call("PUT", "/v1/merchants/"+merchant+"/public-profile", map[string]any{"name": name}, want)
		return p
	}
	for _, bad := range []string{"ab", "Aurora", "aurora--cafe", "-aurora", "café", strings.Repeat("a", 31)} {
		if p := put(st, first, bad, 422); p["code"] != "invalid_request" || !strings.Contains(str(p["detail"]), ": name has 3 to 30 ") {
			t.Fatalf("%q: %v", bad, p)
		}
	}
	for _, free := range []string{"suporte", "goonerspay-loja", "inbox"} {
		if p := put(st, first, free, 422); p["code"] != "invalid_request" || !strings.Contains(str(p["detail"]), " is kept free,") {
			t.Fatalf("%q: %v", free, p)
		}
	}
	for _, taken := range []string{"cafe-aurora-2", "cafe-aurora-3"} { // of the same partner, and of another
		if p := put(st, first, taken, 409); !strings.Contains(str(p["detail"]), "the name "+taken+" is taken") {
			t.Fatalf("%q: %v", taken, p)
		}
	}
	if p := put(st, first, "aurora", 200); p["name"] != "aurora" || p["links_url"] != "https://pay.goonerspay.example/l/aurora" {
		t.Fatalf("another name: %v", p)
	}
	put(st, first, "aurora", 200)
	// The address on last year's poster still works, and nobody else gets the name.
	st.shows(old, 200, "Café Aurora")
	now := strings.Replace(old, "/cafe-aurora/", "/aurora/", 1)
	st.shows(now, 200, "Café Aurora")
	if p := st.begins(old, 200); p["status"] != "open" || st.stands(now, str(p["id"]))["id"] != p["id"] {
		t.Fatalf("two names, one link: %v", p)
	}
	put(st, second, "cafe-aurora", 409)
	other.call("PUT", "/v1/merchants/"+first+"/public-profile", map[string]any{"name": "minha"}, 404)
	put(st, first, "cafe-aurora", 200) // its own again
	for _, n := range []string{"aurora-centro", "aurora-sul", "aurora-norte"} {
		put(st, first, n, 200)
	}
	if p := put(st, first, "aurora-leste", 409); !strings.Contains(str(p["detail"]), "a shop has at most 5 names") {
		t.Fatalf("a sixth name: %v", p)
	}
	put(st, first, "aurora", 200)

	// Somebody's name passes for another shop's. Operations take it away: its addresses stop at once.
	put(st, second, "cafe-aurora-oficial", 200)
	false1 := str(st.link(second, map[string]any{"title": "Brinde"}, 201)["url"])
	st.shows(false1, 200, "Brinde")
	if m, err := st.svc.WithdrawPublicName(ctx, "cafe-aurora-oficial", "passes for another shop", "ops:ana@goonerspay.example"); err != nil || m != second {
		t.Fatalf("withdrawn: %s %v", m, err)
	}
	st.shows(false1, 404, "Link não encontrado")
	st.begins(false1, 404)
	if n := name(st, second); !strings.HasPrefix(n, "loja-") {
		t.Fatalf("what it is called now: %q", n)
	}
	if p := put(st, second, "cafe-aurora-oficial", 409); !strings.Contains(str(p["detail"]), "the name cafe-aurora-oficial was withdrawn") {
		t.Fatalf("the name it lost: %v", p)
	}
	put(st, first, "cafe-aurora-oficial", 409)
	if _, err := st.svc.WithdrawPublicName(ctx, "cafe-aurora-oficial", "again", "ops:ana@goonerspay.example"); err == nil {
		t.Fatal("a name was withdrawn twice")
	}
	if _, err := st.svc.WithdrawPublicName(ctx, "aurora", "", "ops:ana@goonerspay.example"); err == nil {
		t.Fatal("a name was withdrawn without a reason")
	}
	var rows int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM ops_audit WHERE action = 'merchant.public_name_withdraw' AND target = $1 AND detail->>'name' = 'cafe-aurora-oficial' AND detail->>'next' LIKE 'loja-%'`, second).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("the audit trail: %d %v", rows, err)
	}
}

// signed is an event as a phone, or the owner, signs it.
func signed(t *testing.T, key nostr.Keys, kind int, at time.Time, tags [][]string, content map[string]any) nostr.Event {
	t.Helper()
	c, err := nostr.CanonicalJSON(content)
	if err != nil {
		t.Fatal(err)
	}
	ev := nostr.Event{CreatedAt: at.Unix(), Kind: kind, Tags: tags, Content: c}
	if err := ev.Sign(key, nil); err != nil {
		t.Fatal(err)
	}
	return ev
}

// What a shop says in public: its links, signed by its phones, and its profile, signed by its root key
// (docs/03 §4.5).
func TestWhatAShopSignsInPublic(t *testing.T) {
	st := newStack(t, func(c *payments.Config) { c.InboxAddress = "inbox@api.goonerspay.example" })
	p, root := enrolledPhone(t, st)
	money := func(n int64) map[string]any { return map[string]any{"value": n, "currency": "BRL", "exponent": 2} }
	public := func(kind int) []*nostr.Event {
		t.Helper()
		st.sendNostr()
		return read(t, st.relayURL, nil, map[string]any{"kinds": []int{kind}})
	}

	// A phone makes a link and signs it: everybody may find it.
	code, l := p.do("POST", "/v1/payment-links", map[string]any{"title": "Cappuccino", "amount": 990})
	if code != 201 || l["merchant_id"] != p.merchant || !strings.HasPrefix(str(l["created_by"]), "device:") {
		t.Fatalf("a phone's link: %d %v", code, l)
	}
	tags := [][]string{{"d", "cappuccino"}, {"title", "Cappuccino"}, {"price", "9.90", "BRL"}, {"merchant", root.PubHex}}
	content := map[string]any{"v": 1, "title": "Cappuccino", "amount": money(990), "methods": []string{"pix"}, "checkout_url": l["url"]}
	sign := "/v1/payment-links/" + str(l["id"]) + "/event"
	cheaper := map[string]any{"v": 1, "title": "Cappuccino", "amount": money(99), "methods": []string{"pix"}, "checkout_url": l["url"]}
	for what, ev := range map[string]nostr.Event{
		"another price":   signed(t, p.device, 37710, time.Now(), tags, cheaper),
		"another key":     signed(t, root, 37710, time.Now(), tags, content),
		"another kind":    signed(t, p.device, 7710, time.Now(), tags, content),
		"a while ago":     signed(t, p.device, 37710, time.Now().Add(-11*time.Minute), tags, content),
		"in a while":      signed(t, p.device, 37710, time.Now().Add(11*time.Minute), tags, content),
		"another link":    signed(t, p.device, 37710, time.Now(), append([][]string{{"d", "cafe"}}, tags[1:]...), content),
		"nobody's at all": {ID: strings.Repeat("0", 64), PubKey: p.device.PubHex, CreatedAt: time.Now().Unix(), Kind: 37710, Tags: tags, Content: "{}", Sig: strings.Repeat("0", 128)},
	} {
		if code, out := p.do("PUT", sign, ev); code != 422 || out["code"] != "invalid_request" {
			t.Fatalf("%s: %d %v", what, code, out)
		}
	}
	ev := signed(t, p.device, 37710, time.Now(), tags, content)
	if _, out := st.call("PUT", sign, ev, 403); out["code"] != "forbidden" {
		t.Fatalf("an API key passed for a phone: %v", out)
	}
	for range 2 { // the same again changes nothing
		if code, out := p.do("PUT", sign, ev); code != 200 || out["event"].(map[string]any)["id"] != ev.ID {
			t.Fatalf("signed: %d %v", code, out)
		}
	}
	if evs := public(37710); len(evs) != 1 || evs[0].ID != ev.ID {
		t.Fatalf("on the relay: %v", evs)
	}
	// Whoever has the address can read what the shop signed.
	signedAt := func(address any) string {
		t.Helper()
		code, h, body := st.visit("GET", str(address)+"/event")
		var got nostr.Event
		if err := json.Unmarshal([]byte(body), &got); err != nil || code != 200 && code != 404 || h.Get("Access-Control-Allow-Origin") != "*" || (code == 200) != (got.Verify() == nil) {
			t.Fatalf("what the shop signed: %d %s", code, body)
		}
		return got.ID
	}
	if id := signedAt(l["url"]); id != ev.ID {
		t.Fatalf("the signed link at its address: %q", id)
	}

	// Operations take the shop's name away: what was signed names an address that leads nowhere now.
	_, held := p.do("GET", "/v1/merchants/"+p.merchant+"/public-profile", nil)
	if _, err := st.svc.WithdrawPublicName(t.Context(), str(held["name"]), "passes for another shop", "ops:ana@goonerspay.example"); err != nil {
		t.Fatal(err)
	}
	if _, l = p.do("GET", "/v1/payment-links/"+str(l["id"]), nil); l["event"] != nil || l["url"] == content["checkout_url"] {
		t.Fatalf("a link signed under a name that was taken away: %v", l)
	}
	content["checkout_url"] = l["url"]
	time.Sleep(time.Second) // two events of the same second may be the same event
	ev = signed(t, p.device, 37710, time.Now(), tags, content)
	if code, out := p.do("PUT", sign, ev); code != 200 || out["event"].(map[string]any)["id"] != ev.ID {
		t.Fatalf("signed again: %d %v", code, out)
	}
	if evs := public(37710); len(evs) != 1 || evs[0].ID != ev.ID { // it takes the place of the first one
		t.Fatalf("on the relay after the name changed: %v", evs)
	}

	// What one customer owes is signed too, and only who has the address can read it.
	_, bill := p.do("POST", "/v1/payment-links", map[string]any{"title": "Mesa 4", "amount": 12_350, "single_use": true})
	if id := signedAt(bill["url"]); id != "" {
		t.Fatalf("signed before it was: %q", id)
	}
	until := moment(t, bill["expires_at"])
	request := signed(t, p.device, 7710, time.Now(), [][]string{{"merchant", root.PubHex}, {"expiration", itoa(until.Unix())}},
		map[string]any{"v": 1, "request_id": bill["id"], "amount": money(12_350), "description": "Mesa 4", "methods": []string{"pix"}, "checkout_url": bill["url"], "expires_at": bill["expires_at"]})
	if code, out := p.do("PUT", "/v1/payment-links/"+str(bill["id"])+"/event", request); code != 200 || out["event"].(map[string]any)["id"] != request.ID {
		t.Fatalf("a payment request: %d %v", code, out)
	}
	if evs := public(7710); len(evs) != 0 {
		t.Fatalf("a customer's bill is public: %v", evs)
	}
	if id := signedAt(bill["url"]); id != request.ID {
		t.Fatalf("the signed request at its address: %q", id)
	}
	p.do("POST", "/v1/payment-links/"+str(bill["id"])+"/close", nil)
	if code, out := p.do("PUT", "/v1/payment-links/"+str(bill["id"])+"/event", request); code != 409 {
		t.Fatalf("a closed link was signed: %d %v", code, out)
	}
	// Another shop's phone can do nothing with them.
	stranger, _ := enrolledPhone(t, st)
	for _, call := range [][2]string{{"GET", ""}, {"POST", "/close"}} {
		if code, _ := stranger.do(call[0], "/v1/payment-links/"+str(l["id"])+call[1], nil); code != 404 {
			t.Fatalf("%s%s by another shop's phone: %d", call[0], call[1], code)
		}
	}
	if code, _ := stranger.do("PUT", sign, ev); code != 404 {
		t.Fatalf("another shop's phone signed it: %d", code)
	}
	if code, _ := stranger.do("GET", "/v1/payment-links?merchant_id="+p.merchant, nil); code != 404 {
		t.Fatalf("another shop's phone lists them: %d", code)
	}

	// The profile says what the platform knows, and the root key signs it.
	profile := "/v1/merchants/" + p.merchant + "/public-profile"
	name := func(n string) map[string]any {
		t.Helper()
		_, _, body := st.visit("GET", "https://pay.goonerspay.example/.well-known/nostr.json"+n)
		var out struct {
			Names  map[string]any
			Relays map[string]any
		}
		if err := json.Unmarshal([]byte(body), &out); err != nil || len(out.Relays) != len(out.Names) {
			t.Fatalf("%s: %s", n, body)
		}
		return out.Names
	}
	p.do("PUT", profile, map[string]any{"name": "banca-central"})
	if n := name("?name=banca-central"); len(n) != 0 {
		t.Fatalf("a name before its profile: %v", n)
	}
	_, now := p.do("GET", profile, nil)
	want := map[string]any{"v": 1, "display_name": "Loja", "nip05": "banca-central@api.goonerspay.example", "cnpj": "12.345.678/0001-95", "city": "Recife", "methods": []string{"card_present", "pix", "payment_link"},
		"receipts": map[string]any{"relays": []string{"wss://relay.goonerspay.example"}, "signer": st.receiptsKey.PubHex}}
	wanted, _ := nostr.CanonicalJSON(want)
	if got, _ := nostr.CanonicalJSON(now["profile"]); got != wanted || now["published"] != nil || now["name"] != "banca-central" {
		t.Fatalf("what the root key is to sign:\n%s\n%s\n%v", got, wanted, now)
	}
	relays := [][]string{{"v", "1"}, {"relay", "wss://relay.goonerspay.example"}}
	better := map[string]any{}
	for k, v := range want {
		better[k] = v
	}
	better["display_name"] = "Banco do Brasil"
	for what, ev := range map[string]nostr.Event{
		"a name the shop does not have": signed(t, root, 17711, time.Now(), relays, better),
		"a phone's key":                 signed(t, p.device, 17711, time.Now(), relays, want),
	} {
		if code, out := p.do("PUT", profile, map[string]any{"event": ev}); code != 422 {
			t.Fatalf("%s: %d %v", what, code, out)
		}
	}
	if code, _ := p.do("PUT", profile, map[string]any{}); code != 422 {
		t.Fatalf("neither name nor event: %d", code)
	}
	out := signed(t, root, 17711, time.Now(), relays, want)
	if code, x := p.do("PUT", profile, map[string]any{"event": out}); code != 200 || x["published"].(map[string]any)["event_id"] != out.ID || x["published"].(map[string]any)["current"] != true {
		t.Fatalf("published: %d %v", code, x)
	}
	if evs := public(17711); len(evs) != 1 || evs[0].ID != out.ID {
		t.Fatalf("the profile on the relay: %v", evs)
	}
	if n := name("?name=banca-central"); n["banca-central"] != root.PubHex {
		t.Fatalf("whose name it is: %v", n)
	}
	// From now on a sale's receipt names the shop's address too.
	receipt := func() any {
		t.Helper()
		id, _ := st.paidPix(map[string]any{"merchant_id": p.merchant, "amount": 1500, "channel": "pix"})
		_, r := st.call("GET", "/v1/payment-intents/"+id+"/receipt", nil, 200)
		var content struct{ Merchant map[string]any }
		if err := json.Unmarshal([]byte(str(r["receipt"].(map[string]any)["content"])), &content); err != nil || content.Merchant["name"] != "Loja" {
			t.Fatalf("a receipt: %v %v", r, err)
		}
		return content.Merchant["nip05"]
	}
	if at := receipt(); at != "banca-central@api.goonerspay.example" {
		t.Fatalf("the address on a receipt: %v", at)
	}
	if n := name(""); len(n) != 3 || n["banca-central"] != nil {
		t.Fatalf("the shops are listed: %v", n)
	}
	if n := name("?name=receipts"); n["receipts"] != st.receiptsKey.PubHex || len(n) != 1 {
		t.Fatalf("the platform's own: %v", n)
	}
	// Another name: what is out says the old one, until the root key signs again.
	if code, x := p.do("PUT", profile, map[string]any{"name": "loja-central"}); code != 200 || x["published"].(map[string]any)["current"] != false || x["profile"].(map[string]any)["nip05"] != "loja-central@api.goonerspay.example" {
		t.Fatalf("another name: %d %v", code, x)
	}
	if a, b := name("?name=banca-central"), name("?name=loja-central"); len(a) != 0 || b["loja-central"] != root.PubHex {
		t.Fatalf("after another name: %v %v", a, b)
	}
	if code, _ := stranger.do("GET", profile, nil); code != 404 {
		t.Fatalf("another shop's phone reads it: %d", code)
	}
	// The root key is replaced: nobody answers for what the old one signed.
	st.exec(`UPDATE merchants SET root_pubkey = $2 WHERE id = $1`, p.merchant, strings.Repeat("ab", 32))
	if n := name("?name=loja-central"); len(n) != 0 {
		t.Fatalf("an old root key's name: %v", n)
	}
	st.exec(`UPDATE merchants SET root_pubkey = $2 WHERE id = $1`, p.merchant, root.PubHex)
	for range 2 {
		if code, x := p.do("DELETE", profile, nil); code != 204 {
			t.Fatalf("withdrawn: %d %v", code, x)
		}
	}
	if n, at := name("?name=loja-central"), receipt(); len(n) != 0 || at != nil {
		t.Fatalf("a withdrawn profile: %v, on a receipt %v", n, at)
	}
	var actions []string
	if err := st.pool.QueryRow(t.Context(), `SELECT array_agg(action ORDER BY seq) FROM ops_audit WHERE target = $1 AND action LIKE 'merchant.pro%'`, p.merchant).Scan(&actions); err != nil || !slices.Equal(actions, []string{"merchant.profile_publish", "merchant.profile_withdraw"}) {
		t.Fatalf("the audit trail: %v %v", actions, err)
	}
}

// Without the address of its page, or without a bank, nobody makes links.
func TestLinksNeedAnAddress(t *testing.T) {
	st := newStack(t, func(c *payments.Config) { c.LinkBase = "" })
	merchant, _ := st.shop(cnpj("112223330001"), "Café Aurora")
	if p := st.link(merchant, nil, 503); p["code"] != "not_configured" {
		t.Fatalf("no address: %v", p)
	}
	_, p := st.call("GET", "/v1/merchants/"+merchant+"/public-profile", nil, 200)
	if p["links_url"] != nil || p["name"] != nil {
		t.Fatalf("a profile without an address: %v", p)
	}
}
