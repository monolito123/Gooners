package e2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/internal/terminalpki"
	"github.com/monolito123/Gooners/payments/platform/internal/testpki"
)

// The kill switch (docs/05 §2.4): operations stop a card SDK's versions, then an app's. The
// phones that run them are refused by session and over mutual TLS, may finish the sale they
// were in, and go on once updated or once the block is lifted.
func TestKillSwitch(t *testing.T) {
	ck := &clock{}
	ca, _ := testpki.NewCA("goonersPAY terminal CA")
	st := newStack(t, func(c *payments.Config) { c.Now = ck.now }, func(d *payments.Deps) { d.TerminalCA = &terminalpki.CA{Cert: ca.Cert, Signer: ca.Key} })
	ctx := context.Background()
	const ana = "ana@goonerspay.example"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	login := func(p *phone) (int, map[string]any) {
		t.Helper()
		p.dpop, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		return p.login(t)
	}
	sale := func(p *phone) (int, map[string]any) {
		t.Helper()
		c, pi := p.do("POST", "/v1/payment-intents", map[string]any{"amount": 2500, "channel": "card_present"})
		if c != 201 {
			return c, pi
		}
		return p.do("POST", "/v1/terminal/authorizations", st.tapBody(tapOpts{pi: str(pi["id"]), terminal: p.terminal,
			pan: luhnPAN(fmt.Sprintf("41%013d", time.Now().UnixNano()%1e13)), aid: visaAID, app: "credit"}))
	}
	pix := func(p *phone) (int, map[string]any) {
		t.Helper()
		c, pi := p.do("POST", "/v1/payment-intents", map[string]any{"amount": 2500, "channel": "pix"})
		if c != 201 {
			return c, pi
		}
		return p.do("POST", "/v1/payment-intents/"+str(pi["id"])+"/confirm", map[string]any{"payment_method_type": "pix"})
	}
	expect := func(what string, wantCode int, wantErr string) func(int, map[string]any) {
		return func(c int, out map[string]any) {
			t.Helper()
			if c != wantCode || str(out["code"]) != wantErr {
				t.Fatalf("%s: %d %v, want %d %q", what, c, out, wantCode, wantErr)
			}
		}
	}

	// Four phones: the version with the hole, the one that fixes it, an iPhone, and one that does
	// not say what it runs.
	old, oldRoot := enrolledPhone(t, st)
	fixed, _ := enrolledPhone(t, st)
	iphone, _ := enrolledPhone(t, st)
	silent, _ := enrolledPhone(t, st)
	old.app, fixed.app, iphone.app = "android/141 acme-mpoc/2.3.1", "android/142 acme-mpoc/2.4.0", "ios/57 proximityreader/18.2"
	for _, p := range []*phone{old, fixed, iphone, silent} {
		if c, out := login(p); c != 200 || out["restrictions"] != nil {
			t.Fatalf("login: %d %v", c, out)
		}
	}
	in := func() string {
		t.Helper()
		l, err := st.svc.AppVersions(ctx)
		must(err)
		var s []string
		for _, v := range l {
			s = append(s, fmt.Sprintf("%s/%s=%d", v.Component, v.Version, v.Phones))
		}
		return strings.Join(s, " ")
	}
	if got, want := in(), "/=1 acme-mpoc/2.4.0=1 acme-mpoc/2.3.1=1 android/142=1 android/141=1 ios/57=1 proximityreader/18.2=1"; got != want {
		t.Fatalf("versions in use: %s, want %s", got, want)
	}

	// The phone's terminal sells over mutual TLS too, without its session.
	host := terminalHost(t, st, ca)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	c, cert := old.do("POST", "/v1/terminals/"+old.terminal+"/certificate", map[string]any{"csr": csrFor(t, key)})
	if c != 201 {
		t.Fatalf("the phone's certificate: %d %v", c, cert)
	}
	client := terminalClient(t, ca, str(cert["certificate"]), key)
	overTLS := func(app, intent string) (int, map[string]any) {
		t.Helper()
		b, _ := json.Marshal(st.tapBody(tapOpts{pi: intent, terminal: old.terminal, pan: luhnPAN(fmt.Sprintf("41%013d", time.Now().UnixNano()%1e13)), aid: visaAID, app: "credit"}))
		req, _ := http.NewRequest("POST", host+"/v1/terminal/authorizations", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", ids.ULID())
		if app != "" {
			req.Header.Set("GoonersPay-App", app)
		}
		resp, err := client.Do(req)
		must(err)
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// ---- what an operator may ask for ----
	for name, b := range map[string]payments.VersionBlock{
		"a component by another name":  {Component: "Android", To: "141", Effect: "no_card"},
		"a version that is no number":  {Component: "android", To: "1.2.x", Effect: "no_card"},
		"versions the wrong way round": {Component: "acme-mpoc", From: "2.10", To: "2.9", Effect: "no_card"},
		"an unknown effect":            {Component: "android", To: "141", Effect: "slower"},
		"an SDK that updates itself":   {Component: "acme-mpoc", To: "2.3.1", Effect: "update"},
		"an update with no way out":    {Component: "android", Effect: "update"},
	} {
		b.Reason = "test"
		if _, err := st.svc.BlockVersion(ctx, b, false, ana); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	if _, err := st.svc.BlockVersion(ctx, payments.VersionBlock{Component: "android", To: "141", Effect: "update"}, false, ana); err == nil {
		t.Error("accepted a block without a reason")
	}
	// Another replica read the blocks a moment ago: there were none.
	replica := payments.New(payments.Config{Env: "sandbox", Now: ck.now}, payments.Deps{Pool: st.pool, Ledger: st.ledger})
	must(replica.CheckClient(ctx, old.app, true))

	// ---- the card SDK has a hole: no card sales in 2.3.1 and before ----
	dry, err := st.svc.BlockVersion(ctx, payments.VersionBlock{Component: "acme-mpoc", To: "2.3.1", Effect: "no_card"}, true, "")
	must(err)
	if dry.Phones != 2 || dry.ID != "" {
		t.Fatalf("a dry run: %+v, want 2 phones (the old one and the silent one) and nothing stopped", dry)
	}
	expect("a sale after a dry run", 200, "")(sale(old))
	_, before := old.do("POST", "/v1/payment-intents", map[string]any{"amount": 3100, "channel": "card_present"})
	sdk, err := st.svc.BlockVersion(ctx, payments.VersionBlock{Component: "acme-mpoc", To: "2.3.1", Effect: "no_card", Reason: "key extraction, vendor advisory 12"}, false, ana)
	must(err)
	expect("a card sale in the stopped SDK", 403, "card_version_blocked")(sale(old))
	expect("a phone that does not say what it runs", 403, "card_version_blocked")(sale(silent))
	expect("over mutual TLS", 403, "card_version_blocked")(overTLS(old.app, str(before["id"])))
	expect("over mutual TLS, saying nothing", 403, "card_version_blocked")(overTLS("", str(before["id"])))
	expect("an unreadable version", 403, "card_version_blocked")(overTLS("android/latest acme-mpoc/9", str(before["id"])))
	expect("Pix in the stopped SDK", 200, "")(pix(old))
	expect("a card sale in the fixed SDK", 200, "")(sale(fixed))
	expect("a card sale on an iPhone", 200, "")(sale(iphone))
	if c, out := login(old); c != 200 || fmt.Sprint(out["restrictions"]) != "[no_card]" {
		t.Fatalf("a login in the stopped SDK: %d %v", c, out)
	}
	must(replica.CheckClient(ctx, old.app, true)) // still on what it read before
	ck.advance(15 * time.Second)
	if err := replica.CheckClient(ctx, old.app, true); err == nil {
		t.Fatal("another replica still takes the stopped version after 15 seconds")
	}

	// ---- the app itself has to be updated ----
	_, waiting := old.do("POST", "/v1/payment-intents", map[string]any{"amount": 900, "channel": "pix"})
	app, err := st.svc.BlockVersion(ctx, payments.VersionBlock{Component: "android", From: "100", To: "141", Effect: "update", Reason: "session token written to the log"}, false, ana)
	must(err)
	if app.Phones != 1 {
		t.Fatalf("the update stops %d phones, want 1 (the silent one is older than version 100)", app.Phones)
	}
	expect("Pix in the stopped app", 403, "app_update_required")(pix(old))
	expect("reading the balance", 403, "app_update_required")(old.do("GET", "/v1/accounts/"+old.account+"/balance", nil))
	expect("over mutual TLS", 403, "app_update_required")(overTLS(old.app, str(before["id"])))
	expect("the sale it was in", 200, "")(old.do("GET", "/v1/payment-intents/"+str(waiting["id"]), nil))
	expect("cancelling it", 200, "")(old.do("POST", "/v1/payment-intents/"+str(waiting["id"])+"/cancel", nil))
	e := journalEntry(t, old.device, oldRoot.PubHex, 1, nil, "session_start", nil)
	expect("its journal", 200, "")(old.do("POST", "/v1/terminal/journal", map[string]any{"entries": []any{e}}))
	expect("logging in", 403, "app_update_required")(login(old))
	_, ec := st.call("POST", "/v1/merchants/"+old.merchant+"/enrollment-codes", nil, 201)
	expect("pairing", 403, "app_update_required")(old.raw("GET", "/v1/enrollment", "Enrollment "+str(ec["code"]), nil, ""))
	expect("enrolling", 403, "app_update_required")(old.raw("POST", "/v1/enrollment", "Enrollment "+str(ec["code"]), []byte("{}"), ""))
	expect("the iPhone", 200, "")(pix(iphone))
	// It updates, and is back at once.
	old.app = fixed.app
	expect("logging in after the update", 200, "")(login(old))
	expect("a card sale after the update", 200, "")(sale(old))

	// ---- lifted ----
	if _, err := st.svc.LiftVersionBlock(ctx, sdk.ID, " ", ana); err == nil {
		t.Error("lifted without a note")
	}
	l, err := st.svc.LiftVersionBlock(ctx, sdk.ID, "the vendor's server-side fix is in place", ana)
	must(err)
	if l.LiftedBy != ana || l.LiftedAt == "" {
		t.Errorf("lifted: %+v", l)
	}
	if _, err := st.svc.LiftVersionBlock(ctx, sdk.ID, "again", ana); err == nil {
		t.Error("lifted twice")
	}
	expect("the silent phone's card sale once lifted", 200, "")(sale(silent))
	all, err := st.svc.VersionBlocks(ctx)
	must(err)
	if len(all) != 2 || all[0].ID != app.ID || all[0].Phones != 0 || all[1].ID != sdk.ID {
		t.Errorf("blocks: %+v, want the one in force first, with no phone left", all)
	}
	var audited string
	must(st.pool.QueryRow(ctx, `SELECT string_agg(action || ' ' || actor, ', ' ORDER BY seq) FROM ops_audit WHERE action LIKE 'app_version.%'`).Scan(&audited))
	if want := "app_version.block " + ana + ", app_version.block " + ana + ", app_version.unblock " + ana; audited != want {
		t.Errorf("audit trail: %s, want %s", audited, want)
	}
}
