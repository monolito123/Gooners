package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/dialects"
	"github.com/monolito123/Gooners/payments/platform/internal/authswitch"
	"github.com/monolito123/Gooners/payments/platform/internal/metrics"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/internal/scheme"
	"github.com/monolito123/Gooners/payments/platform/internal/schemesim"
	"github.com/monolito123/Gooners/payments/platform/internal/trace"
	"github.com/monolito123/Gooners/payments/platform/internal/tracetest"
	"github.com/monolito123/Gooners/payments/platform/pkg/iso8583"
)

// counted is a counter or a histogram's figure, as Prometheus reads it.
func counted(t *testing.T, name string) float64 {
	t.Helper()
	var b bytes.Buffer
	metrics.Default.Write(context.Background(), &b)
	for line := range strings.Lines(b.String()) {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), name+" "); ok {
			v, err := strconv.ParseFloat(rest, 64)
			if err != nil {
				t.Fatal(line)
			}
			return v
		}
	}
	return 0
}

// A sale can be followed from the phone's request to the card host, the partner's webhook and the
// copies of its receipt, and nothing about the customer or the merchant leaves with it.
func TestASaleIsFollowed(t *testing.T) {
	c := tracetest.New(t)
	stop := trace.Run(trace.Settings{Endpoint: c.URL, Share: 1}, "goonerspay-platform", "sandbox", slog.New(slog.DiscardHandler))
	defer stop()
	st := newStack(t)
	document := cnpj("112223330001")
	merchant, _, terminal := st.tiered(document, "A")
	st.giveRoot(merchant)
	_, pi := st.call("POST", "/v1/payment-intents", map[string]any{"merchant_id": merchant, "amount": 12_990, "channel": "card_present"}, 201)
	if r := st.tap(str(pi["id"]), terminal, visaPAN, visaAID, "credit"); r["status"] != "approved" {
		t.Fatalf("%v", r)
	}
	st.delivered()
	st.sendNostr()
	stop()

	spans := c.Spans()
	sale := slices.IndexFunc(spans, func(s tracetest.Span) bool { return s.Name == "POST /v1/terminal/authorizations" })
	if sale < 0 {
		t.Fatalf("the sale is missing in %+v", spans)
	}
	root := spans[sale]
	one := func(name string) (out tracetest.Span) {
		t.Helper()
		n := 0
		for _, s := range spans {
			if s.Name == name && s.Trace == root.Trace {
				out, n = s, n+1
			}
		}
		if n != 1 {
			t.Fatalf("%d steps %q in the sale's trace", n, name)
		}
		return out
	}
	authorize, host, hook := one("authorize"), one("card host 0100"), one("webhook payment_intent.captured")
	if root.Parent != "" || root.Attrs["http.response.status_code"] != int64(200) || root.Attrs["goonerspay.partner"] != tenant || !strings.HasPrefix(str(root.Attrs["goonerspay.request_id"]), "req_") {
		t.Errorf("the request: %+v", root)
	}
	if n, _ := root.Attrs["goonerspay.db.statements"].(int64); n < 5 {
		t.Errorf("%d statements in the request", n)
	}
	if authorize.Parent != root.ID || authorize.Attrs["goonerspay.outcome"] != "approved" || !strings.HasPrefix(str(authorize.Attrs["goonerspay.authorization"]), "auth_") {
		t.Errorf("the authorization: %+v", authorize)
	}
	if host.Parent != authorize.ID || host.Kind != 3 || host.Attrs["goonerspay.site"] != "sponsor-a" || host.Attrs["goonerspay.response_code"] != "00" {
		t.Errorf("the card host: %+v", host)
	}
	if hook.Parent != root.ID || hook.Kind != 3 || hook.Attrs["http.response.status_code"] != int64(200) || hook.Attrs["goonerspay.attempt"] != int64(1) || hook.Start.Before(root.Start) {
		t.Errorf("the webhook: %+v", hook)
	}
	copies := []string{}
	for _, s := range spans {
		if s.Trace == root.Trace && s.Name == "relays 7711" && s.Parent == root.ID && s.Failed == "" {
			copies = append(copies, str(s.Attrs["goonerspay.copy"]))
		}
	}
	if slices.Sort(copies); !slices.Equal(copies, []string{"claim", "merchant"}) {
		t.Errorf("copies of the receipt: %v", copies)
	}
	for _, secret := range []string{visaPAN, document, "Loja", "Recife", st.key, visaAID} {
		if strings.Contains(c.Raw(), secret) {
			t.Errorf("%q left with the traces", secret)
		}
	}
}

// Whatever the share, a failure is kept, whole, and its log line names it.
func TestFailuresAreAlwaysKept(t *testing.T) {
	c := tracetest.New(t)
	stop := trace.Run(trace.Settings{Endpoint: c.URL, Share: 0}, "goonerspay-platform", "sandbox", slog.New(slog.DiscardHandler))
	defer stop()
	st := newStack(t)
	merchant, _, _ := st.tiered(cnpj("112223330001"), "A")
	in := map[string]any{"merchant_id": merchant, "amount": 12_990, "channel": "card_present"}
	st.call("POST", "/v1/payment-intents", in, 201)
	st.call("POST", "/v1/payment-intents", map[string]any{"merchant_id": merchant, "amount": -1}, 422)
	end := st.interruptions("INSERT", "payment_intents", "")
	code, p := st.call("POST", "/v1/payment-intents", in, 500)
	end()
	end = st.interruptions("INSERT", "idempotency_keys", "")
	st.call("POST", "/v1/payment-intents", in, 500)
	end()
	stop()

	spans := c.Spans()
	if len(spans) != 2 || spans[0].Name != "POST /v1/payment-intents" || spans[0].Failed != "Internal Server Error" || spans[0].Attrs["http.response.status_code"] != int64(code) ||
		spans[1].Failed != "Internal Server Error" || spans[0].Trace == spans[1].Trace {
		t.Fatalf("kept: %+v", spans)
	}
	for i, what := range []string{`msg="request failed"`, `msg="idempotency key"`} {
		line := regexp.MustCompile(what + ` path=/v1/payment-intents request_id=(req_\S+) err=.*stopped.* trace_id=(\S+)`).FindStringSubmatch(st.logs.String())
		if line == nil || line[1] != spans[i].Attrs["goonerspay.request_id"] || line[2] != spans[i].Trace {
			t.Errorf("no line of the log names the failure %q: %v", what, line)
		}
	}
	if b, _ := json.Marshal(p); strings.Contains(string(b), "stopped") {
		t.Errorf("the answer tells why: %s", b)
	}
}

// The service objectives (docs/04 §6) are measured where they are promised.
func TestObjectivesAreMeasured(t *testing.T) {
	st := newStack(t)
	st.sim.LateDelay = 400 * time.Millisecond
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "A")
	const (
		own     = `goonerspay_card_sale_own_seconds`
		host    = `goonerspay_card_host_seconds%s{message="0100",site="sponsor-a"}`
		hook    = `goonerspay_webhook_delivery_seconds%s{attempt="%s"}`
		receipt = `goonerspay_receipt_publish_seconds`
		payout  = `goonerspay_payout_seconds`
	)
	before := map[string]float64{}
	for _, name := range []string{own + "_count", own + "_sum", fmt.Sprintf(host, "_count"), fmt.Sprintf(host, "_sum"), fmt.Sprintf(hook, "_count", "first"), fmt.Sprintf(hook, "_count", "later"),
		receipt + "_count", payout + "_count", payout + "_sum"} {
		before[name] = counted(t, name)
	}
	more := func(name string) float64 { return counted(t, name) - before[name] }

	// The card host takes its time over a sale ending in 99 centavos: that is not the platform's own.
	st.settled(merchant, terminal, 90_099)
	if n, s := more(own+"_count"), more(own+"_sum"); n != 1 || s <= 0 || s > 0.35 {
		t.Errorf("the platform's own time: %v in %v sales", s, n)
	}
	if n, s := more(fmt.Sprintf(host, "_count")), more(fmt.Sprintf(host, "_sum")); n != 1 || s < 0.4 || s > 0.6 {
		t.Errorf("the card host's time: %v in %v messages", s, n)
	}
	// Webhooks: one the partner takes at once, and one it takes the second time.
	hooks := st.delivered()
	if n := more(fmt.Sprintf(hook, "_count", "first")); n != float64(len(hooks)) || n == 0 {
		t.Errorf("%v webhooks measured of %d", n, len(hooks))
	}
	st.exec(`UPDATE webhook_deliveries SET delivered_at = NULL, next_at = now() WHERE id = (SELECT min(id) FROM webhook_deliveries)`)
	st.delivered()
	if n := more(fmt.Sprintf(hook, "_count", "later")); n != 1 {
		t.Errorf("%v webhooks measured that took more than one attempt", n)
	}
	// A receipt counts once for each copy the platform's relays have.
	if st.sendNostr(); more(receipt+"_count") != 1 {
		t.Errorf("%v receipts measured", more(receipt+"_count"))
	}
	st.call("POST", "/v1/payouts", map[string]any{"quote_id": st.quote(account, 5_000, 201)["id"]}, 201)
	if n, s := more(payout+"_count"), more(payout+"_sum"); n != 1 || s <= 0 || s > 5 {
		t.Errorf("payouts: %v in %v", s, n)
	}
}

// Every minute a test card goes through each site of each route and is undone, so that a route that
// stopped working is known before a customer stands in front of it. The books never hear of it.
func TestTestSales(t *testing.T) {
	ctx := context.Background()
	codec := iso8583.NewCodec(dialects.MustLoad(dialects.Generic))
	sims := map[string]*schemesim.Sim{}
	var sites []*scheme.Session
	for _, name := range []string{"sp", "rj"} {
		sims[name] = schemesim.New(codec)
		addr, err := sims[name].Listen("127.0.0.1:0", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer sims[name].Close()
		sites = append(sites, scheme.NewSession(scheme.Config{Name: name, Addr: addr, Codec: codec, SignOn: true, AcquirerID: "12345678"}))
	}
	route := scheme.NewPool("sponsor", sites...)
	go route.Run(t.Context())
	for deadline := time.Now().Add(3 * time.Second); sites[0].State() != scheme.SignedOn || sites[1].State() != scheme.SignedOn; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("not signed on")
		}
	}
	tests := []payments.TestSale{{Route: "sponsor", Sites: route.Sites(), TerminalID: "TEST0001", Amount: 100, Expect: []string{"00"},
		Card:     authswitch.Card{PAN: "5555555555554444", Expiry: "2911", EntryMode: "071", Funding: "credit", Brand: "mastercard"},
		Merchant: authswitch.Merchant{SchemeMID: "000000004127731", MCC: "5999", Name: "goonersPAY teste", City: "Sao Paulo", Country: "BR"}}}
	test := &tests[0]
	var sw *authswitch.Switch
	st := newStack(t, func(d *payments.Deps) {
		sw = authswitch.New([]*authswitch.Route{{Name: "sponsor", Pool: route, Codec: codec, AcquirerID: "12345678", ApprovalPrior: 0.9}}, authswitch.NewPgStore(d.Pool), d.Vault,
			authswitch.Config{CardPresentTimeout: 600 * time.Millisecond, ReversalTimeout: 600 * time.Millisecond, Logger: d.Logger})
		d.Switch = sw
	}, func(c *payments.Config) { c.TestSales = tests })
	merchant, _, terminal := st.tiered(cnpj("112223330001"), "A")
	st.settled(merchant, terminal, 10_000)
	st.delivered()

	books := func() (s string) {
		t.Helper()
		if err := st.pool.QueryRow(ctx, `SELECT format('%s journals, %s payments, %s events, %s webhooks, %s cards', (SELECT count(*) FROM journals), (SELECT count(*) FROM payment_intents),
			(SELECT count(*) FROM nostr_events), (SELECT count(*) FROM webhook_deliveries), (SELECT count(*) FROM card_vault WHERE tenant_id <> $1))`, payments.PlatformTenant).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	seen := func(site string) string {
		return fmt.Sprintf("%d sales, %d reversals", len(sims[site].ReceivedMTI("0100")), len(sims[site].ReceivedMTI("0400")))
	}
	results := func(site, result string) float64 {
		t.Helper()
		return counted(t, fmt.Sprintf(`goonerspay_test_sales_total{result="%s",route="sponsor",site="%s"}`, result, site))
	}
	age := func(site string) float64 {
		t.Helper()
		line := st.metric(fmt.Sprintf(`goonerspay_test_sale_age_seconds{route="sponsor",site="%s"}`, site))
		v, err := strconv.ParseFloat(line[strings.LastIndex(line, " ")+1:], 64)
		if err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		return v
	}
	was, hosts := books(), [2]string{seen("sp"), seen("rj")} // one of them had the customer's sale
	customers := func(site string) int { return len(sims[site].ReceivedMTI("0100")) }
	sp, rj := customers("sp"), customers("rj")

	// Both sites work.
	oks := [2]float64{results("sp", "ok"), results("rj", "ok")}
	st.svc.MakeTestSales(ctx)
	if results("sp", "ok") != oks[0]+1 || results("rj", "ok") != oks[1]+1 {
		t.Errorf("after one round: %v and %v, before %v", results("sp", "ok"), results("rj", "ok"), oks)
	}
	if customers("sp") != sp+1 || customers("rj") != rj+1 || len(sims["sp"].ReceivedMTI("0400")) != 1 || len(sims["rj"].ReceivedMTI("0400")) != 1 {
		t.Errorf("the hosts saw %s and %s, before %v", seen("sp"), seen("rj"), hosts)
	}
	m := sims["sp"].ReceivedMTI("0100")[customers("sp")-1]
	if m.Get(2) != test.Card.PAN || m.Get(4) != "000000000100" || m.Get(41) != "TEST0001" || m.Get(42) != "000000004127731" || m.Get(18) != "5999" {
		t.Errorf("the host was asked %s", m.Dump(nil))
	}
	if now := books(); now != was {
		t.Errorf("the books changed: %s, before %s", now, was)
	}
	var kept string
	if err := st.pool.QueryRow(ctx, `SELECT string_agg(DISTINCT status || ' ' || kind || ' ' || amount || ' ' || reversed_amount, '; ') FROM authorizations WHERE tenant_id = $1`, payments.PlatformTenant).Scan(&kept); err != nil || kept != "reversed purchase 100 100" {
		t.Errorf("kept as %q: %v", kept, err)
	}
	if age("sp") > 2 || age("rj") > 2 {
		t.Errorf("the last ones worked %v and %v seconds ago", age("sp"), age("rj"))
	}

	// What went through a site is undone through it. And a terminal number that is taken today, as one
	// may be by chance, is not the end of a test sale, whether the other sale is under way, has ended
	// or was of another amount: the next number is tried.
	st.exec(`CREATE SEQUENCE taken`)
	st.exec(`CREATE FUNCTION take() RETURNS trigger LANGUAGE plpgsql AS $$ DECLARE n INT := nextval('taken'); other authorizations := NEW; BEGIN
		IF n <= 3 THEN
			other.auth_id := 'auth_other_' || n; other.status := (ARRAY['sent', 'reversed', 'approved'])[n]; other.amount := CASE n WHEN 3 THEN 7 ELSE NEW.amount END;
			INSERT INTO authorizations SELECT other.*;
		END IF;
		RETURN NEW; END $$`)
	st.exec(`CREATE TRIGGER take BEFORE INSERT ON authorizations FOR EACH ROW WHEN (NEW.terminal_id = 'TEST0001' AND pg_trigger_depth() = 0) EXECUTE FUNCTION take()`)
	test.Sites = []string{"sp"}
	for range 3 {
		st.svc.MakeTestSales(ctx)
	}
	test.Sites = route.Sites()
	var others int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM authorizations WHERE auth_id LIKE 'auth_other_%'`).Scan(&others); err != nil || others != 3 {
		t.Errorf("%d numbers were taken: %v", others, err)
	}
	if n := results("sp", "ok"); n != oks[0]+4 || results("sp", "error") != 0 || len(sims["sp"].ReceivedMTI("0400")) != 4 || len(sims["rj"].ReceivedMTI("0400")) != 1 {
		t.Errorf("ok %v, errors %v; the hosts saw %s and %s", n-oks[0], results("sp", "error"), seen("sp"), seen("rj"))
	}

	// One site stops answering: its test sales say so, and customers go on through the other.
	sims["rj"].Close()
	time.Sleep(1100 * time.Millisecond)
	st.svc.MakeTestSales(ctx)
	if results("rj", "not_sent") == 0 || results("sp", "ok") != oks[0]+5 || age("sp") > 1 || age("rj") < 1 {
		t.Errorf("not sent %v; ok %v; ages %v and %v", results("rj", "not_sent"), results("sp", "ok"), age("sp"), age("rj"))
	}
	if !regexp.MustCompile(`level=ERROR msg="test sale failed" route=sponsor site=rj result=not_sent`).MatchString(st.logs.String()) {
		t.Error("the log does not say so")
	}
	st.settled(merchant, terminal, 10_000)

	// No answer at all: like a customer's, it is reversed for as long as it takes. A test sale that
	// costs money every minute is the last thing anybody needs.
	once := func(amount int64, expect ...string) {
		t.Helper()
		test.Amount, test.Expect, test.Sites = amount, expect, []string{"sp"}
		st.svc.MakeTestSales(ctx)
	}
	timedOut := results("sp", "timed_out")
	if once(198, "00"); results("sp", "timed_out") != timedOut+1 || st.metric("goonerspay_reversal_queue_depth") != "goonerspay_reversal_queue_depth 1" {
		t.Errorf("timed out %v times; %s", results("sp", "timed_out")-timedOut, st.metric("goonerspay_reversal_queue_depth"))
	}
	st.exec(`UPDATE reversal_queue SET next_at = now()`)
	if sw.ProcessReversals(ctx); st.metric("goonerspay_reversal_queue_depth") != "goonerspay_reversal_queue_depth 0" {
		t.Error("its reversal was not delivered")
	}
	// A card that is refused is a route that works, when that is what the sponsor's test card gets.
	refused, ok := results("sp", "refused"), results("sp", "ok")
	once(151, "00")
	once(151, "05", "51")
	if results("sp", "refused") != refused+1 || results("sp", "ok") != ok+1 {
		t.Errorf("refused %v, ok %v", results("sp", "refused")-refused, results("sp", "ok")-ok)
	}
	// Without an amount the host is only asked whether the card is good.
	n := len(sims["sp"].ReceivedMTI("0400"))
	if once(0, "00"); results("sp", "ok") != ok+2 || len(sims["sp"].ReceivedMTI("0400")) != n {
		t.Errorf("ok %v, %d reversals", results("sp", "ok")-ok, len(sims["sp"].ReceivedMTI("0400"))-n)
	}
	if strings.Contains(st.logs.String(), test.Card.PAN) {
		t.Error("the test card's number is in the log")
	}

	// After 30 days they are deleted, but for one that is still being undone. Customers' stay.
	st.exec(`UPDATE authorizations SET created_at = created_at - interval '31 days'`)
	st.exec(`UPDATE reversal_queue SET done = false`)
	count := func() (tests, sales int) {
		t.Helper()
		if err := st.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE tenant_id = $1), count(*) FILTER (WHERE tenant_id <> $1) FROM authorizations`, payments.PlatformTenant).Scan(&tests, &sales); err != nil {
			t.Fatal(err)
		}
		return tests, sales
	}
	made, sales := count()
	if n, err := st.svc.PurgeTestSales(ctx, time.Now().Add(-2*24*time.Hour)); err != nil || n != 0 {
		t.Errorf("%d deleted before their time: %v", n, err)
	}
	if n, err := st.svc.PurgeTestSales(ctx, time.Now()); err != nil || int(n) != made-1 {
		t.Errorf("%d of %d deleted: %v", n, made, err)
	}
	if left, customers := count(); left != 1 || customers != sales || sales != 2 {
		t.Errorf("left: %d tests, %d of %d sales", left, customers, sales)
	}
	st.exec(`UPDATE reversal_queue SET done = true`)
	if n, err := st.svc.PurgeTestSales(ctx, time.Now()); err != nil || n != 1 {
		t.Errorf("%d deleted once it was undone: %v", n, err)
	}
	st.verify("after the test sales")
}
