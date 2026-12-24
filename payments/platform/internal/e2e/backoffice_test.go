package e2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/monolito123/Gooners/payments/platform/internal/api"
	"github.com/monolito123/Gooners/payments/platform/internal/backoffice"
	"github.com/monolito123/Gooners/payments/platform/internal/console"
	"github.com/monolito123/Gooners/payments/platform/internal/kyb"
	"github.com/monolito123/Gooners/payments/platform/internal/oidc/oidctest"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/pkg/httpsig"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// The back-office (internal/backoffice): an operator signs in at the company's identity
// provider through the server (the authorization code grant with PKCE and a nonce), the
// browser holds only a session cookie, and the queue is worked with the commands' own
// methods: a KYB approval, a compliance decision, a recheck, a key and a terminal revoked, a
// reconciliation exception resolved. Every change is in the audit trail under the verified
// e-mail. Sign-ins the provider, the policy or the browser binding refuse open no session;
// idle and expired sessions end; other sites cannot write.
func TestBackOffice(t *testing.T) {
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimPrefix(r.URL.Path, "/api/cnpj/v1/") != "12345678000195" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"cnpj": "12345678000195", "razao_social": "CAFE AURORA LTDA", "nome_fantasia": "CAFE AURORA", "situacao_cadastral": 2,
			"data_situacao_cadastral": "2019-03-01", "data_inicio_atividade": "2019-03-01", "cnae_fiscal": 5611201, "municipio": "SAO PAULO", "uf": "SP",
			"qsa": []map[string]any{{"nome_socio": "ANA SOUZA", "cnpj_cpf_do_socio": "***456789**", "qualificacao_socio": "Sócio-Administrador"}}})
	}))
	defer registry.Close()
	st := newStack(t, func(d *payments.Deps) { d.KYB = &kyb.BrasilAPI{BaseURL: registry.URL + "/api/cnpj/v1"} }, func(c *payments.Config) { c.RequireKYB = true })
	ctx := context.Background()

	idp := oidctest.New()
	defer idp.Close()
	idp.RequireSecret("web-secret")
	srv := httptest.NewUnstartedServer(nil)
	public := "https://" + srv.Listener.Addr().String()
	bo, err := backoffice.New(backoffice.Config{Env: "sandbox", PublicURL: public, Issuer: idp.URL, ClientID: "ops-web", ClientSecret: "web-secret",
		Domains: []string{"goonerspay.example"}}, st.svc, st.pool, slog.New(slog.NewTextHandler(st.logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv.Config.Handler = bo.Handler()
	srv.StartTLS()
	defer srv.Close()
	newBrowser := func() *http.Client {
		jar, _ := cookiejar.New(nil)
		return &http.Client{Transport: srv.Client().Transport, Jar: jar}
	}
	sessionCookie := func(c *http.Client) string {
		u, _ := url.Parse(public)
		for _, k := range c.Jar.Cookies(u) {
			if k.Name == "__Host-gpops" {
				return k.Value
			}
		}
		return ""
	}
	// signIn goes through the provider and back, as a browser does; it returns where it landed.
	signIn := func(c *http.Client) *url.URL {
		t.Helper()
		resp, err := c.Get(public + "/ops/login")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.Request.URL
	}
	do := func(c *http.Client, method, path string, body any, want int, headers ...string) map[string]any {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, public+path, rd)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("%s %s: %d, want %d: %s", method, path, resp.StatusCode, want, raw)
		}
		out := map[string]any{}
		_ = json.Unmarshal(raw, &out)
		return out
	}
	audited := func(actor, action, target string) bool {
		var n int
		_ = st.pool.QueryRow(ctx, `SELECT count(*) FROM ops_audit WHERE actor = $1 AND action = $2 AND target = $3`, actor, action, target).Scan(&n)
		return n > 0
	}

	// The app itself is static, under the console's CSP; the API needs a session.
	anon := newBrowser()
	resp, err := anon.Get(public + "/")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Request.URL.Path != "/ops/" || !bytes.Contains(page, []byte("app.js")) || resp.Header.Get("Content-Security-Policy") != console.CSP ||
		resp.Header.Get("Referrer-Policy") != "no-referrer" || resp.Header.Get("Strict-Transport-Security") == "" {
		t.Fatalf("the app: %s %v %s", resp.Request.URL, resp.Header, page)
	}
	for _, f := range []string{"tokens.css", "style.css", "icons.js", "icon-paths.js", "evidence.js", "format.js", "ops.css", "app.js"} {
		resp, err := anon.Get(public + "/ops/" + f)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("%s: %v %v", f, resp, err)
		}
		resp.Body.Close()
	}
	do(anon, "GET", "/ops/api/me", nil, 401)
	do(anon, "GET", "/ops/api/nothing", nil, 404)

	// Merchants waiting for KYB: one clean, one with a partner on a sanctions list.
	create := func(reps ...map[string]any) string {
		t.Helper()
		_, m := st.call("POST", "/v1/merchants", map[string]any{"legal": map[string]any{"document": map[string]any{"type": "cnpj", "number": "12345678000195"},
			"legal_name": "Café Aurora Ltda.", "trade_name": "Café Aurora", "mcc": "5812", "city": "São Paulo", "representatives": reps}}, 201)
		return m["id"].(string)
	}
	ana := map[string]any{"cpf": "12345678909", "name": "Ana Souza", "birth_date": "1990-04-12", "role": "partner"}
	clean := create(ana)
	flagged := create(ana, map[string]any{"cpf": "98765432100", "name": "Sandbox Sanctioned Person", "role": "partner"})
	if n, err := st.svc.CheckKYB(ctx); err != nil || n != 2 {
		t.Fatalf("KYB: %d %v", n, err)
	}

	// The provider's refusals, and the policy's, open no session.
	ops := newBrowser()
	idp.Deny()
	if u := signIn(ops); u.Path != "/ops/" || u.RawQuery != "login=denied" {
		t.Fatalf("a cancelled sign-in: %s", u)
	}
	idp.SignIn("eve@elsewhere.example", nil)
	if u := signIn(ops); u.RawQuery != "login=policy" || sessionCookie(ops) != "" {
		t.Fatalf("an account outside the domains: %s", u)
	}
	idp.SignIn("ana@goonerspay.example", map[string]any{"email_verified": false})
	if u := signIn(ops); u.RawQuery != "login=policy" {
		t.Fatalf("an unverified e-mail: %s", u)
	}
	// A provider's answer that does not match this browser's sign-in, or arrives in a browser
	// that started none, is refused before the code is traded.
	idp.SignIn("ana@goonerspay.example", nil)
	traded := idp.Exchanged() // the policy's refusals traded their codes: only the token names the account
	manual := &http.Client{Transport: srv.Client().Transport, Jar: ops.Jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	location := func(c *http.Client, u string) *url.URL {
		t.Helper()
		resp, err := c.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		l, err := url.Parse(resp.Header.Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		return resp.Request.URL.ResolveReference(l)
	}
	back := location(manual, location(manual, public+"/ops/login").String())
	if back.Path != "/ops/callback" || back.Query().Get("code") == "" {
		t.Fatalf("the provider's answer: %s", back)
	}
	forged := *back
	q := forged.Query()
	q.Set("state", "another-browsers-state")
	forged.RawQuery = q.Encode()
	if u := location(manual, forged.String()); u.RawQuery != "login=state" {
		t.Fatalf("a mismatched state: %s", u)
	}
	stranger := &http.Client{Transport: srv.Client().Transport, CheckRedirect: manual.CheckRedirect}
	if u := location(stranger, back.String()); u.RawQuery != "login=expired" {
		t.Fatalf("an answer in a browser that started no sign-in: %s", u)
	}
	if idp.Exchanged() != traded {
		t.Fatalf("%d codes traded for answers that did not match the browser", idp.Exchanged()-traded)
	}

	// Signing in: the provider's code is traded with the PKCE verifier; the browser keeps a
	// random token whose hash alone is stored.
	if u := signIn(ops); u.Path != "/ops/" || u.RawQuery != "" {
		t.Fatalf("signing in: %s", u)
	}
	tok := sessionCookie(ops)
	raw, _ := base64.RawURLEncoding.DecodeString(tok)
	sum := sha256.Sum256(raw)
	var stored int
	_ = st.pool.QueryRow(ctx, `SELECT count(*) FROM operator_sessions WHERE token_hash = $1 AND email = 'ana@goonerspay.example'`, sum[:]).Scan(&stored)
	if len(raw) != 32 || stored != 1 {
		t.Fatalf("the session: %q %d", tok, stored)
	}
	me := do(ops, "GET", "/ops/api/me", nil, 200)
	if me["email"] != "ana@goonerspay.example" || me["env"] != "sandbox" {
		t.Fatal(me)
	}
	if !audited("ana@goonerspay.example", "operator.sign_in", "backoffice") {
		t.Fatal("the sign-in is not in the audit trail")
	}

	// The queue: two merchants for KYB and the sanctions case, in the tenant.
	var row map[string]any
	for _, r := range do(ops, "GET", "/ops/api/queue", nil, 200)["data"].([]any) {
		if r.(map[string]any)["tenant_id"] == tenant {
			row = r.(map[string]any)
		}
	}
	if row == nil || row["kyb_in_review"] != 2.0 || row["open_cases"] != 1.0 {
		t.Fatalf("the queue: %v", row)
	}
	base := "/ops/api/tenants/" + tenant
	if l := do(ops, "GET", base+"/merchants?status=kyb_in_review", nil, 200)["data"].([]any); len(l) != 2 {
		t.Fatalf("merchants in review: %v", l)
	}
	d := do(ops, "GET", base+"/merchants/"+clean, nil, 200)
	k := d["kyb"].(map[string]any)
	if k["outcome"] != "approved" || k["company"].(map[string]any)["cnpj"] != "12345678000195" || len(d["next_statuses"].([]any)) != 2 {
		t.Fatalf("the clean merchant: %v", d)
	}
	// Changes need a reason and JSON; other sites cannot make them.
	do(ops, "POST", base+"/merchants/"+clean+"/status", map[string]any{"status": "active", "reason": " "}, 422)
	do(ops, "POST", base+"/merchants/"+clean+"/status", map[string]any{"status": "active", "reason": "KYB 2026-0042 approved"}, 415, "Content-Type", "text/plain")
	do(ops, "POST", base+"/merchants/"+clean+"/status", map[string]any{"status": "active", "reason": "KYB 2026-0042 approved"}, 403, "Sec-Fetch-Site", "cross-site")
	do(ops, "POST", base+"/merchants/"+clean+"/status", map[string]any{"status": "active", "reason": "KYB 2026-0042 approved"}, 403, "Origin", "https://evil.example")
	do(ops, "GET", "/ops/api/tenants/not-a-tenant/merchants", nil, 404)
	if m := do(ops, "POST", base+"/merchants/"+clean+"/status", map[string]any{"status": "active", "reason": "KYB 2026-0042 approved"}, 200); m["status"] != "active" {
		t.Fatal(m)
	}
	if !audited("ana@goonerspay.example", "merchant.status", clean) {
		t.Fatal("the approval is not in the audit trail under the operator")
	}
	do(ops, "POST", base+"/merchants/"+clean+"/status", map[string]any{"status": "active", "reason": "again"}, 409)

	// The sanctions case: closed with a note, as compliance-decide records it.
	cases := do(ops, "GET", base+"/cases?status=open", nil, 200)["data"].([]any)
	if len(cases) != 1 || cases[0].(map[string]any)["kind"] != "merchant_kyb" || cases[0].(map[string]any)["merchant_id"] != flagged {
		t.Fatalf("cases: %v", cases)
	}
	cc := cases[0].(map[string]any)["id"].(string)
	do(ops, "POST", base+"/cases/"+cc+"/decision", map[string]any{"action": "close", "note": ""}, 422)
	if c := do(ops, "POST", base+"/cases/"+cc+"/decision", map[string]any{"action": "close", "note": "same name, different CPF and birth date than the list entry"}, 200); c["status"] != "closed" || c["decided_by"] != "ops:ana@goonerspay.example" {
		t.Fatal(c)
	}
	do(ops, "POST", base+"/merchants/"+flagged+"/kyb-recheck", map[string]any{"reason": "the case was closed"}, 202)
	if !audited("ana@goonerspay.example", "merchant.kyb_recheck", flagged) {
		t.Fatal("the recheck is not in the audit trail")
	}

	// A leaked key and a lost phone: revoked with a reason, and they stop at once.
	leaked, err := api.NewAPIKey(ctx, st.pool, tenant, "leaked", []string{"payments:read"}, false)
	if err != nil {
		t.Fatal(err)
	}
	var leakedID string
	for _, k := range do(ops, "GET", base+"/api-keys", nil, 200)["data"].([]any) {
		if k.(map[string]any)["name"] == "leaked" {
			leakedID = k.(map[string]any)["id"].(string)
		}
	}
	st.callAs(leaked, "GET", "/v1/payment-intents", nil, 200)
	do(ops, "POST", base+"/api-keys/"+leakedID+"/revoke", map[string]any{"reason": "key in a public log"}, 200)
	st.callAs(leaked, "GET", "/v1/payment-intents", nil, 401)
	// A partner's signing key: its ID first, for the partner to confirm, and only then the key.
	_, ed, _ := ed25519.GenerateKey(rand.Reader)
	look := do(ops, "POST", base+"/signing-keys", map[string]any{"public_key": publicPEM(t, ed), "dry_run": true}, 200)
	if id, _ := httpsig.KeyID(ed.Public()); look["id"] != id || look["algorithm"] != "ed25519" || len(do(ops, "GET", base+"/signing-keys", nil, 200)["data"].([]any)) != 0 {
		t.Fatalf("a look at a key: %v", look)
	}
	signer := map[string]any{"name": "servidor de repasses", "public_key": publicPEM(t, ed)}
	do(ops, "POST", base+"/signing-keys", signer, 422)
	signer["verification"] = "called the number on file; Ana read the same ID"
	do(ops, "POST", base+"/signing-keys", signer, 201)
	do(ops, "POST", base+"/signing-keys", signer, 409)
	do(ops, "POST", base+"/signing-keys/"+str(look["id"])+"/revoke", map[string]any{"reason": "server replaced"}, 200)
	if l := do(ops, "GET", base+"/signing-keys", nil, 200)["data"].([]any); len(l) != 1 || l[0].(map[string]any)["revoked"] != true || l[0].(map[string]any)["name"] != "servidor de repasses" {
		t.Fatalf("signing keys: %v", l)
	}
	_, term := st.call("POST", "/v1/terminals", map[string]any{"merchant_id": clean, "type": "mpoc_cots"}, 201)
	if tm := do(ops, "POST", base+"/terminals/"+strings.ToLower(term["terminal_id"].(string))+"/revoke", map[string]any{"reason": "reported stolen, ticket 512"}, 200); tm["status"] != "revoked" {
		t.Fatal(tm)
	}

	// A reconciliation exception, resolved with what was done.
	if _, err := st.pool.Exec(ctx, `INSERT INTO recon_runs (id, tenant_id, kind, source, business_date, status, summary) VALUES ('run_bo', $1, 'pix_daily', '2026-12-20', '2026-12-20', 'exceptions', '{}')`, tenant); err != nil {
		t.Fatal(err)
	}
	var exID int64
	if err := st.pool.QueryRow(ctx, `INSERT INTO recon_exceptions (run_id, tenant_id, kind, reference, actual, detail) VALUES ('run_bo', $1, 'unidentified_pix', 'E0000000020261220', 4912, '{"detail": "a transfer to the key"}') RETURNING id`, tenant).Scan(&exID); err != nil {
		t.Fatal(err)
	}
	ex := do(ops, "GET", base+"/recon-exceptions", nil, 200)["data"].([]any)
	if len(ex) != 1 || ex[0].(map[string]any)["kind"] != "unidentified_pix" {
		t.Fatalf("exceptions: %v", ex)
	}
	do(ops, "POST", base+"/recon-exceptions/"+jsonNumber(exID)+"/resolve", map[string]any{"resolution": "returned with a devolução, ticket 881"}, 200)
	if l := do(ops, "GET", base+"/recon-exceptions", nil, 200)["data"].([]any); len(l) != 0 {
		t.Fatalf("still open: %v", l)
	}
	if l := do(ops, "GET", base+"/risk-reviews", nil, 200)["data"].([]any); len(l) != 0 {
		t.Fatalf("reviews: %v", l)
	}

	// What is advanced to a merchant (docs/07 §1.4): a reason that lowers its tier waits in the
	// queue, an operator closes it with a note, and changes the plan's tier.
	if _, err := st.pool.Exec(ctx, `INSERT INTO risk_downgrades (id, tenant_id, merchant_id, reason, detail) VALUES ('rdg_bo', $1, $2, 'dispute_ratio', '{"disputes": 4, "sales": 90, "ratio_bps": 444, "threshold_bps": 150, "programme": "visa_vamp"}')`, tenant, clean); err != nil {
		t.Fatal(err)
	}
	for _, r := range do(ops, "GET", "/ops/api/queue", nil, 200)["data"].([]any) {
		if r := r.(map[string]any); r["tenant_id"] == tenant && r["open_downgrades"] != 1.0 {
			t.Fatalf("the queue: %v", r)
		}
	}
	if l := do(ops, "GET", base+"/downgrades", nil, 200)["data"].([]any); len(l) != 1 || l[0].(map[string]any)["merchant_id"] != clean || l[0].(map[string]any)["plan_tier"] != "B" {
		t.Fatalf("downgrades: %v", l)
	}
	if rk := do(ops, "GET", base+"/merchants/"+clean, nil, 200)["risk"].(map[string]any); rk["plan_tier"] != "B" || rk["risk_tier"] != "C" || rk["reserve_bps"] != 1000.0 {
		t.Fatalf("the merchant's risk: %v", rk)
	}
	do(ops, "POST", base+"/merchants/"+clean+"/downgrades/dispute_ratio/clear", map[string]any{"note": " "}, 422)
	do(ops, "POST", base+"/merchants/"+clean+"/downgrades/fraud_spike/clear", map[string]any{"note": "nothing to clear"}, 404)
	if rk := do(ops, "POST", base+"/merchants/"+clean+"/downgrades/dispute_ratio/clear", map[string]any{"note": "a faulty batch, all refunded"}, 200); rk["risk_tier"] != "B" {
		t.Fatalf("after clearing: %v", rk)
	}
	do(ops, "POST", base+"/merchants/"+clean+"/tier", map[string]any{"tier": "E", "reason": "x"}, 422)
	if rk := do(ops, "POST", base+"/merchants/"+clean+"/tier", map[string]any{"tier": "A", "reason": "a clean year"}, 200); rk["risk_tier"] != "A" {
		t.Fatalf("after raising the tier: %v", rk)
	}

	// An answer to a chargeback: downloaded, filed with the sponsor, and noted with its reference.
	_, till := st.call("POST", "/v1/terminals", map[string]any{"merchant_id": clean, "type": "mpoc_cots"}, 201)
	sold, _ := st.settled(clean, str(till["terminal_id"]), 4000)
	dp := st.chargeback("CASE-BO", sold, "fraud", 4000)
	doc := str(st.document(dp.ID, pdf, 201)["id"])
	if l := do(ops, "GET", base+"/disputes?view=unanswered", nil, 200)["data"].([]any); len(l) != 1 || l[0].(map[string]any)["id"] != dp.ID {
		t.Fatalf("unanswered disputes: %v", l)
	}
	do(ops, "GET", base+"/disputes?view=all", nil, 422)
	do(ops, "POST", base+"/disputes/"+dp.ID+"/filed", map[string]any{"reference": "SP-1"}, 409)
	st.call("POST", "/v1/disputes/"+dp.ID+"/evidence", map[string]any{"explanation": "o cliente estava na loja", "submit": true}, 200)
	for _, r := range do(ops, "GET", "/ops/api/queue", nil, 200)["data"].([]any) {
		if r := r.(map[string]any); r["tenant_id"] == tenant && (r["disputes_to_file"] != 1.0 || r["disputes_unanswered"] != 0.0) {
			t.Fatalf("the queue: %v", r)
		}
	}
	if c := do(ops, "GET", base+"/disputes/"+dp.ID, nil, 200); c["merchant"].(map[string]any)["cnpj"] != "12345678000195" || c["evidence"].(map[string]any)["explanation"] != "o cliente estava na loja" || len(c["files"].([]any)) != 1 {
		t.Fatalf("the case: %v", c)
	}
	download, err := ops.Get(public + base + "/disputes/" + dp.ID + "/files/" + doc)
	if err != nil {
		t.Fatal(err)
	}
	content, _ := io.ReadAll(download.Body)
	download.Body.Close()
	if h := download.Header; !bytes.Equal(content, pdf) || h.Get("Content-Type") != "application/pdf" || h.Get("Content-Disposition") != `attachment; filename="`+doc+`.pdf"` || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("the document: HTTP %d %v %s", download.StatusCode, h, content)
	}
	do(anon, "GET", base+"/disputes/"+dp.ID+"/files/"+doc, nil, 401)
	do(ops, "GET", strings.Replace(base, tenant, tenantB, 1)+"/disputes/"+dp.ID+"/files/"+doc, nil, 404)
	do(ops, "POST", base+"/disputes/"+dp.ID+"/filed", map[string]any{"reference": " "}, 422)
	if c := do(ops, "POST", base+"/disputes/"+dp.ID+"/filed", map[string]any{"reference": "SP-1"}, 200); c["filed_by"] != "ana@goonerspay.example" || c["filed_reference"] != "SP-1" || str(c["filed_at"]) == "" {
		t.Fatalf("filed: %v", c)
	}
	if l := do(ops, "GET", base+"/disputes?view=to_file", nil, 200)["data"].([]any); len(l) != 0 || !audited("ana@goonerspay.example", "dispute.filed", dp.ID) {
		t.Fatalf("still to file: %v, or the audit trail lacks it", l)
	}

	// The audit trail, filtered, and its chain intact.
	rows := do(ops, "GET", "/ops/api/audit?tenant="+tenant+"&actor=ana@goonerspay.example", nil, 200)["data"].([]any)
	actions := []string{}
	for _, r := range rows {
		actions = append(actions, r.(map[string]any)["action"].(string))
	}
	for _, want := range []string{"merchant.status", "merchant.kyb_recheck", "api_key.revoke", "terminal.revoke", "recon.resolve", "merchant.risk_reason_cleared", "merchant.tier", "dispute.filed"} {
		if !strings.Contains(strings.Join(actions, ","), want) {
			t.Errorf("the trail lacks %s: %v", want, actions)
		}
	}
	// One merchant's history, newest first: the platform's check, the approval, its tier.
	if l := do(ops, "GET", "/ops/api/audit?target="+clean, nil, 200)["data"].([]any); len(l) != 4 || l[0].(map[string]any)["action"] != "merchant.tier" || l[2].(map[string]any)["action"] != "merchant.status" ||
		l[3].(map[string]any)["action"] != "merchant.kyb_checked" || l[2].(map[string]any)["seq"].(float64) <= l[3].(map[string]any)["seq"].(float64) {
		t.Fatalf("by target: %v", l)
	}
	do(ops, "GET", "/ops/api/audit?tenant=nope", nil, 422)
	if v := do(ops, "GET", "/ops/api/audit/verify", nil, 200); v["ok"] != true || v["rows"].(float64) < 6 {
		t.Fatal(v)
	}

	// The merchant's balance goes out by itself every day, and it says it never asked for that (docs/02 §7.3).
	_, ps := st.call("POST", "/v1/payout-schedules", map[string]any{"account_id": d["merchant"].(map[string]any)["account_id"], "frequency": "daily", "time": "18:00",
		"destination": map[string]any{"type": "pix", "key_type": "email", "key": "somebody@example.com"}}, 201)
	standing := func() map[string]any {
		return do(ops, "GET", base+"/merchants/"+clean, nil, 200)["payout_schedule"].(map[string]any)
	}
	if p := standing(); p["id"] != ps["id"] || p["status"] != "active" || !strings.HasPrefix(str(p["created_by"]), "api:") {
		t.Fatalf("the standing payout on the merchant's page: %v", p)
	}
	stop := "/payout-schedules/" + str(ps["id"]) + "/cancel"
	do(ops, "POST", base+stop, map[string]any{"reason": " "}, 422)
	do(ops, "POST", "/ops/api/tenants/"+tenantB+stop, map[string]any{"reason": "another partner's"}, 404)
	do(ops, "POST", base+stop, map[string]any{"reason": "the merchant called: not theirs"}, 200)
	do(ops, "POST", base+stop, map[string]any{"reason": "again"}, 409)
	if p := standing(); p["ended_reason"] != "canceled" || !audited("ana@goonerspay.example", "payout_schedule.cancel", str(ps["id"])) {
		t.Fatalf("stopped by an operator: %v", p)
	}

	// Somebody complains about a payment page that passes for theirs: whose is it, and its name is
	// taken away (runbook §4.22).
	_, link := st.call("POST", "/v1/payment-links", map[string]any{"merchant_id": clean, "title": "Boleto", "amount": 1000}, 201)
	name := strings.Split(str(link["url"]), "/")[4]
	if n := do(ops, "GET", "/ops/api/public-names/"+name, nil, 200); n["merchant_id"] != clean || n["tenant_id"] != tenant || n["replaced_at"] != nil || n["withdrawn_at"] != nil {
		t.Fatalf("whose name it is: %v", n)
	}
	do(ops, "GET", "/ops/api/public-names/nobody-has-it", nil, 404)
	take := "/ops/api/public-names/" + name + "/withdraw"
	do(ops, "POST", take, map[string]any{"reason": " "}, 422)
	if n := do(ops, "POST", take, map[string]any{"reason": "a bank says it is theirs, and showed its registration"}, 200); n["withdrawn_at"] == nil {
		t.Fatalf("a name taken away: %v", n)
	}
	do(ops, "POST", take, map[string]any{"reason": "again"}, 409)
	st.shows(str(link["url"]), 404)
	if l := do(ops, "GET", base+"/merchants/"+clean, nil, 200)["public_names"].([]any); len(l) != 2 || !strings.HasPrefix(str(l[0].(map[string]any)["name"]), "loja-") || l[1].(map[string]any)["name"] != name || l[1].(map[string]any)["withdrawn_at"] == nil ||
		!audited("ana@goonerspay.example", "merchant.public_name_withdraw", clean) {
		t.Fatalf("the names on the merchant's page: %v", l)
	}

	// A lost root key (docs/03 §4.4): one operator asks, another approves, and the code goes to
	// the legal representative.
	owner, _ := nostr.GenerateKeys()
	if _, err := st.pool.Exec(ctx, `UPDATE merchants SET root_pubkey = $2 WHERE id = $1`, clean, owner.PubHex); err != nil {
		t.Fatal(err)
	}
	do(ops, "POST", base+"/merchants/"+clean+"/root-rebinds", map[string]any{"cause": "lost", "verification": " "}, 422)
	rb := do(ops, "POST", base+"/merchants/"+clean+"/root-rebinds", map[string]any{"cause": "compromised", "verification": "liveness 8812, RG, one-time code"}, 201)
	rebind := base + "/root-rebinds/" + rb["id"].(string)
	do(ops, "POST", rebind+"/decision", map[string]any{"decision": "approve", "note": "I checked it myself"}, 409)
	do(ops, "POST", rebind+"/decision", map[string]any{"decision": "perhaps", "note": "x"}, 422)
	do(ops, "POST", rebind+"/code", map[string]any{}, 409)
	if l := do(ops, "GET", base+"/root-rebinds", nil, 200)["data"].([]any); len(l) != 1 || l[0].(map[string]any)["requested_by"] != "ana@goonerspay.example" {
		t.Fatalf("waiting: %v", l)
	}
	for _, r := range do(ops, "GET", "/ops/api/queue", nil, 200)["data"].([]any) {
		if r := r.(map[string]any); r["tenant_id"] == tenant && r["open_root_rebinds"] != 1.0 {
			t.Fatalf("the queue: %v", r)
		}
	}
	idp.SignIn("bruno@goonerspay.example", nil)
	second := newBrowser()
	signIn(second)
	idp.SignIn("ana@goonerspay.example", nil)
	if r := do(second, "POST", rebind+"/decision", map[string]any{"decision": "approve", "note": "called the KYB number"}, 200); r["status"] != "approved" || r["decided_by"] != "bruno@goonerspay.example" {
		t.Fatalf("approved by another operator: %v", r)
	}
	do(second, "POST", "/ops/logout", nil, 204)
	if c := do(ops, "POST", rebind+"/code", map[string]any{}, 201); c["merchant_id"] != clean || len(c["code"].(string)) != 14 {
		t.Fatalf("the code: %v", c)
	}
	if root := do(ops, "GET", base+"/merchants/"+clean, nil, 200)["root"].(map[string]any); root["npub"] != nil || root["payouts_frozen"].(map[string]any)["reason"] != "root_key_compromised" || len(root["rebinds"].([]any)) != 1 {
		t.Fatalf("the merchant's root key: %v", root)
	}
	if !audited("ana@goonerspay.example", "merchant.root_rebind.request", clean) || !audited("bruno@goonerspay.example", "merchant.root_rebind.approve", clean) || !audited("ana@goonerspay.example", "enrollment_code.create", clean) {
		t.Fatal("the audit trail lacks who replaced the root key")
	}

	// The kill switch: a dry run stops nothing; a block needs a reason, a lift a note.
	do(ops, "POST", "/ops/api/version-blocks", map[string]any{"component": "acme-mpoc", "to": "2.3.1", "effect": "update", "dry_run": true}, 422)
	do(ops, "POST", "/ops/api/version-blocks", map[string]any{"component": "acme-mpoc", "to": "2.3.1", "effect": "no_card"}, 422)
	if b := do(ops, "POST", "/ops/api/version-blocks", map[string]any{"component": "acme-mpoc", "to": "2.3.1", "effect": "no_card", "dry_run": true}, 200); b["phones"] != 0.0 || b["id"] != "" {
		t.Fatalf("a dry run: %v", b)
	}
	vb := do(ops, "POST", "/ops/api/version-blocks", map[string]any{"component": "acme-mpoc", "to": "2.3.1", "effect": "no_card", "reason": "vendor advisory 12"}, 201)["id"].(string)
	inForce := func() (n int) {
		for _, b := range do(ops, "GET", "/ops/api/app-versions", nil, 200)["blocks"].([]any) {
			if b.(map[string]any)["lifted_at"] == nil {
				n++
			}
		}
		return n
	}
	if n := inForce(); n != 1 {
		t.Fatalf("%d blocks in force, want 1", n)
	}
	do(ops, "POST", "/ops/api/version-blocks/"+vb+"/lift", map[string]any{}, 422)
	do(ops, "POST", "/ops/api/version-blocks/"+vb+"/lift", map[string]any{"note": "2.3.2 is out and the old one is off the stores"}, 200)
	do(ops, "POST", "/ops/api/version-blocks/"+vb+"/lift", map[string]any{"note": "again"}, 404)
	if n := inForce(); n != 0 || !audited("ana@goonerspay.example", "app_version.block", vb) || !audited("ana@goonerspay.example", "app_version.unblock", vb) {
		t.Fatalf("%d blocks in force after the lift, or the audit trail lacks it", n)
	}

	// Sessions end: idle for longer than the limit, past their lifetime, or signed out.
	if _, err := st.pool.Exec(ctx, `UPDATE operator_sessions SET seen_at = now() - interval '31 minutes' WHERE token_hash = $1`, sum[:]); err != nil {
		t.Fatal(err)
	}
	do(ops, "GET", "/ops/api/me", nil, 401)
	signIn(ops)
	raw, _ = base64.RawURLEncoding.DecodeString(sessionCookie(ops))
	sum = sha256.Sum256(raw)
	if _, err := st.pool.Exec(ctx, `UPDATE operator_sessions SET expires_at = now() - interval '1 second' WHERE token_hash = $1`, sum[:]); err != nil {
		t.Fatal(err)
	}
	do(ops, "GET", "/ops/api/me", nil, 401)
	signIn(ops)
	do(ops, "GET", "/ops/api/me", nil, 200)
	do(ops, "POST", "/ops/logout", nil, 403, "Sec-Fetch-Site", "cross-site")
	do(ops, "POST", "/ops/logout", nil, 204)
	do(ops, "GET", "/ops/api/me", nil, 401)
	var left int
	_ = st.pool.QueryRow(ctx, `SELECT count(*) FROM operator_sessions WHERE expires_at > now() AND seen_at > now() - interval '30 minutes'`).Scan(&left)
	if left != 0 {
		t.Fatalf("%d live sessions after signing out", left)
	}
}

func jsonNumber(n int64) string { b, _ := json.Marshal(n); return string(b) }
