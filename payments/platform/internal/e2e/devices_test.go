package e2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/mobileauth"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

func npubOf(p *phone) string { n, _ := nostr.EncodeNpub(p.device.PubHex); return n }

// phones are the merchant's phones as the API lists them, by ID.
func (st *stack) phones(merchant string) map[string]map[string]any {
	st.t.Helper()
	_, l := st.call("GET", "/v1/merchants/"+merchant+"/devices", nil, 200)
	out := map[string]map[string]any{}
	for _, d := range l["data"].([]any) {
		out[d.(map[string]any)["id"].(string)] = d.(map[string]any)
	}
	return out
}

// frozen is why the merchant's money waits, "" when it does not.
func (st *stack) frozen(merchant string) (reason, until string) {
	st.t.Helper()
	_, m := st.call("GET", "/v1/merchants/"+merchant, nil, 200)
	f, _ := m["payouts_frozen"].(map[string]any)
	return str(f["reason"]), str(f["until"])
}

// A phone gets lost, and nobody has the owner's at hand (docs/03 §4.2): a colleague stops it from
// another one, with a finger on it, and the money waits for the owner. Then the partner, the
// operators and the phone itself take phones out of the shop.
func TestStoppingAPhone(t *testing.T) {
	ck := &clock{}
	st := newStack(t, func(c *payments.Config) { c.Now = ck.now })
	ctx := context.Background()
	owner, root := enrolledPhone(t, st)
	merchant := owner.merchant
	reader := st.reader(st.relayURL)
	st.call("PUT", "/v1/merchants/"+merchant+"/nostr-notices", map[string]any{"npub": reader.npub, "events": []string{"device.registered", "device.revoked"}}, 200)
	reader.gets([2]string{"", "Loja: os avisos da loja chegam nesta conta a partir de agora, sobre segurança. Ninguém lê o que for respondido aqui."})

	seconds := 0
	list := func(phones ...*phone) nostr.Event { // each a second newer than the last
		seconds++
		return deviceList(t, root, merchant, time.Now().Add(time.Duration(seconds)*time.Second), phones...)
	}
	// login takes a new session key each time: the same login twice in a second is a replay.
	login := func(p *phone) (int, map[string]any) {
		t.Helper()
		p.dpop, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		return p.login(t)
	}
	add := func(p *phone, list nostr.Event) {
		t.Helper()
		if c, out := owner.do("POST", "/v1/merchants/"+merchant+"/devices", map[string]any{"device_npub": npubOf(p), "platform": "android", "authorization_event": list}); c != 201 {
			t.Fatalf("add a phone: %d %v", c, out)
		}
		if c, out := login(p); c != 200 {
			t.Fatalf("its login: %d %v", c, out)
		}
	}
	maria, joao := newPhone(st), newPhone(st)
	add(maria, list(owner, maria))
	add(joao, list(owner, maria, joao))
	reader.gets([2]string{"device.registered " + maria.deviceID, "Loja: um aparelho novo pode vender pela loja: Caixa 2. Se não foi você, avise o seu atendimento já."},
		[2]string{"device.registered " + joao.deviceID, "Loja: um aparelho novo pode vender pela loja: Caixa 3. Se não foi você, avise o seu atendimento já."})

	// Everyone in the shop sees which phones sell for it; nobody else does.
	for _, d := range st.phones(merchant) {
		if d["status"] != "active" || d["listed"] != true || d["last_seen_at"] == nil || d["revoked_at"] != nil {
			t.Fatalf("a phone of the shop: %v", d)
		}
	}
	if c, l := maria.do("GET", "/v1/merchants/"+merchant+"/devices", nil); c != 200 || len(l["data"].([]any)) != 3 {
		t.Fatalf("the phones, seen from one of them: %d %v", c, l)
	}
	other, _ := st.merchant(st.key)
	if c, _ := maria.do("GET", "/v1/merchants/"+other+"/devices", nil); c != http.StatusNotFound {
		t.Fatalf("another shop's phones: %d", c)
	}

	// ---- João's phone is gone, and it had just made a code for one more ----
	c, left := joao.do("POST", "/v1/merchants/"+merchant+"/enrollment-codes", nil)
	if c != 201 {
		t.Fatalf("a code: %d %v", c, left)
	}
	_, terminal := st.call("POST", "/v1/terminals", map[string]any{"merchant_id": merchant}, 201)
	st.sale(merchant, terminal["terminal_id"].(string), 50_000)
	quote := func() map[string]any {
		t.Helper()
		_, q := st.call("POST", "/v1/payouts/quotes", map[string]any{"account_id": owner.account, "amount": 1000, "destination": map[string]any{"type": "pix", "key_type": "cnpj", "key": "12345678000195"}}, 201)
		return q
	}
	before := quote()
	stop := func(d string) string { return "/v1/merchants/" + merchant + "/devices/" + d + "/revoke" }
	lost := map[string]any{"reason": "perdido ou roubado"}
	body, _ := json.Marshal(lost)
	sign := func(p *phone, path, key string, at time.Time) string {
		s, err := mobileauth.SignStepUp(p.device, "POST", st.api+path, body, key, at)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	bare, _ := mobileauth.SignNIP98(maria.device, "POST", st.api+stop(joao.deviceID), body, time.Now()) // what a login signs: no key
	send := func(header ...string) (int, map[string]any) {
		t.Helper()
		return maria.raw("POST", stop(joao.deviceID), "DPoP "+maria.token, body, maria.proof("POST", stop(joao.deviceID)), header...)
	}
	for name, header := range map[string][]string{
		"nobody at the phone":     {"Idempotency-Key", "stop-joao-1"},
		"somebody else's key":     {"Idempotency-Key", "stop-joao-1", "Step-Up", sign(joao, stop(joao.deviceID), "stop-joao-1", time.Now())},
		"signed for another":      {"Idempotency-Key", "stop-joao-1", "Step-Up", sign(maria, stop(owner.deviceID), "stop-joao-1", time.Now())},
		"signed for another key":  {"Idempotency-Key", "stop-joao-1", "Step-Up", sign(maria, stop(joao.deviceID), "stop-joao-0", time.Now())},
		"signed two minutes ago":  {"Idempotency-Key", "stop-joao-1", "Step-Up", sign(maria, stop(joao.deviceID), "stop-joao-1", time.Now().Add(-2*time.Minute))},
		"signed without the key":  {"Idempotency-Key", "stop-joao-1", "Step-Up", bare},
		"not a signature":         {"Idempotency-Key", "stop-joao-1", "Step-Up", "Nostr bm90IGFuIGV2ZW50"},
		"a session with no proof": {"Idempotency-Key", "stop-joao-1", "Step-Up", maria.token},
	} {
		if c, out := send(header...); c != http.StatusForbidden || out["code"] != "step_up_required" {
			t.Errorf("%s: %d %v", name, c, out)
		}
	}
	if d := st.phones(merchant)[joao.deviceID]; d["status"] != "active" {
		t.Fatalf("stopped without anybody's finger: %v", d)
	}
	good := []string{"Idempotency-Key", "stop-joao-1", "Step-Up", sign(maria, stop(joao.deviceID), "stop-joao-1", time.Now())}
	for range 2 { // the answer was lost, and the phone sends the very same request again
		c, d := send(good...)
		if c != 200 || d["id"] != joao.deviceID || d["status"] != "revoked" || d["revoked_by"] != "device" || d["revoked_by_device"] != maria.deviceID || d["listed"] != true || d["revoked_at"] == nil {
			t.Fatalf("Maria stops João's phone: %d %v", c, d)
		}
	}
	if c, out := maria.confirmed("POST", stop(joao.deviceID), lost); c != http.StatusConflict {
		t.Fatalf("stopped twice: %d %v", c, out)
	}

	// It does nothing more: no session, no login, no phone in its place, no card.
	if c, _ := joao.do("GET", "/v1/merchants/"+merchant, nil); c != http.StatusUnauthorized {
		t.Fatalf("the session of a stopped phone: %d", c)
	}
	if c, out := login(joao); c != http.StatusUnauthorized || out["revoked_by"] != "device" || out["revoked_at"] == nil || !strings.Contains(str(out["detail"]), "not an active device") {
		t.Fatalf("the login of a stopped phone: %d %v", c, out)
	}
	if c, _ := newPhone(st).raw("GET", "/v1/enrollment", "Enrollment "+left["code"].(string), nil, ""); c != http.StatusUnauthorized {
		t.Fatalf("the code it left behind: %d", c)
	}
	var status string
	_ = st.pool.QueryRow(ctx, `SELECT status FROM terminals WHERE id = $1`, joao.terminal).Scan(&status)
	if status != "revoked" {
		t.Fatalf("its terminal: %s", status)
	}

	// The money waits for the owner, whoever asks for it. Sales go on.
	reason, until := st.frozen(merchant)
	end, err := time.Parse(time.RFC3339, until)
	if reason != "device_stopped" || err != nil || time.Until(end).Round(time.Hour) != 24*time.Hour {
		t.Fatalf("the money: %q until %q", reason, until)
	}
	if _, out := st.call("POST", "/v1/payouts", map[string]any{"quote_id": before["id"]}, 409); out["code"] != "payouts_frozen" || !strings.Contains(str(out["detail"]), "until "+until) {
		t.Fatalf("a payout quoted before: %v", out)
	}
	if c, out := maria.confirmed("POST", "/v1/payouts", map[string]any{"quote_id": before["id"]}); c != 409 || out["code"] != "payouts_frozen" {
		t.Fatalf("a payout from the phone that stopped the other: %d %v", c, out)
	}
	st.sale(merchant, terminal["terminal_id"].(string), 2_000)
	when := end.In(payments.BRT).Format("02/01/2006 às 15:04")
	reader.gets([2]string{"device.revoked " + joao.deviceID, "Loja: um aparelho não vende mais pela loja: Caixa 3. Quem o retirou foi outro aparelho da loja: Caixa 2. " +
		"Os saques esperam o dono confirmar na aba Aparelhos, ou até " + when + ". Se não foi ninguém da loja, avise o seu atendimento já."})
	var hook map[string]any
	_ = st.pool.QueryRow(ctx, `SELECT body::jsonb->'data' FROM webhook_deliveries WHERE type = 'device.revoked' ORDER BY id DESC LIMIT 1`).Scan(&hook)
	if hook["id"] != joao.deviceID || hook["revoked_by"] != "device" || hook["revoked_by_device"] != maria.deviceID || hook["payouts_frozen"].(map[string]any)["until"] != until {
		t.Fatalf("what the partner hears: %v", hook)
	}

	// ---- the owner answers ----
	// A list that still names the phone, for one more colleague, says nothing of it: it stays out, and
	// the money waits.
	ana := newPhone(st)
	add(ana, list(owner, maria, joao, ana))
	if reason, _ := st.frozen(merchant); reason != "device_stopped" || st.phones(merchant)[joao.deviceID]["status"] != "revoked" {
		t.Fatalf("a list signed for something else ended the wait: %q", reason)
	}
	reader.gets([2]string{"device.registered " + ana.deviceID, "Loja: um aparelho novo pode vender pela loja: Caixa 4. Se não foi você, avise o seu atendimento já."})
	// Taking it off the list does. The owner's phone sends the list for itself: nothing about it is new,
	// so nobody is told that it is, and what it attested stands.
	st.exec(`UPDATE devices SET integrity = '{"verdict": {"verdict": "verified"}, "capabilities": ["pix"]}', attestation = '{"type": "kept"}', app_attest_counter = 7, model = 'Pixel 9' WHERE id = $1`, owner.deviceID)
	ownList := func(l nostr.Event) (int, map[string]any) {
		return owner.do("POST", "/v1/merchants/"+merchant+"/devices", map[string]any{"device_npub": npubOf(owner), "platform": "android", "authorization_event": l})
	}
	if c, d := ownList(list(owner, maria, ana)); c != 201 || d["integrity"].(map[string]any)["verdict"] != "verified" || d["model"] != "Pixel 9" {
		t.Fatalf("the owner takes it off the list: %d %v", c, d)
	}
	var kept bool
	_ = st.pool.QueryRow(ctx, `SELECT attestation->>'type' = 'kept' AND app_attest_counter = 7 FROM devices WHERE id = $1`, owner.deviceID).Scan(&kept)
	if !kept {
		t.Fatal("the owner's phone lost its attestation by sending a list")
	}
	reader.gets()
	if reason, _ := st.frozen(merchant); reason != "" || st.phones(merchant)[joao.deviceID]["listed"] != false {
		t.Fatalf("after the owner's answer the money still waits: %q", reason)
	}
	st.call("POST", "/v1/payouts", map[string]any{"quote_id": quote()["id"]}, 201)
	// Found again, it is added like any other.
	add(joao, list(owner, maria, ana, joao))
	if d := st.phones(merchant)[joao.deviceID]; d["status"] != "active" || d["revoked_by"] != nil || d["revoked_by_device"] != nil || d["terminal_id"] != joao.terminal {
		t.Fatalf("João's phone, back: %v", d)
	}
	reader.gets([2]string{"device.registered " + joao.deviceID, "Loja: um aparelho novo pode vender pela loja: Caixa 4. Se não foi você, avise o seu atendimento já."})

	// ---- the owner's own phone, stopped by mistake ----
	if c, _ := maria.confirmed("POST", stop(owner.deviceID), lost); c != 200 {
		t.Fatalf("Maria stops the owner's phone: %d", c)
	}
	if reason, _ := st.frozen(merchant); reason != "device_stopped" {
		t.Fatalf("the money after it: %q", reason)
	}
	// It cannot bring itself back, the owner's key or not: a thief holding it could. The partner's
	// code does, for whoever the partner identified.
	mine, _ := json.Marshal(map[string]any{"device_npub": npubOf(owner), "platform": "android", "authorization_event": list(owner, maria, ana, joao)})
	if c, _ := owner.raw("POST", "/v1/merchants/"+merchant+"/devices", "DPoP "+owner.token, mine, owner.proof("POST", "/v1/merchants/"+merchant+"/devices")); c != http.StatusUnauthorized {
		t.Fatalf("the owner's stopped phone brings itself back: %d", c)
	}
	_, code := st.call("POST", "/v1/merchants/"+merchant+"/enrollment-codes", nil, 201)
	if c, d := owner.raw("POST", "/v1/enrollment", "Enrollment "+code["code"].(string), mine, ""); c != 201 || d["id"] != owner.deviceID || d["status"] != "active" {
		t.Fatalf("back with a code: %d %v", c, d)
	}
	if reason, _ := st.frozen(merchant); reason != "" {
		t.Fatalf("the money after it is back: %q", reason)
	}
	if c, _ := login(owner); c != 200 {
		t.Fatalf("the owner's login: %d", c)
	}

	// ---- the partner and the operators ----
	st.call("POST", stop(ana.deviceID), map[string]any{}, 422)
	st.call("POST", "/v1/merchants/"+other+"/devices/"+ana.deviceID+"/revoke", lost, 404) // not that shop's
	st.partner(tenantB).call("POST", stop(ana.deviceID), lost, 404)
	st.partner(tenantB).call("GET", "/v1/merchants/"+merchant+"/devices", nil, 404)
	if _, d := st.call("POST", stop(ana.deviceID), lost, 200); d["revoked_by"] != "partner" || d["revoked_by_device"] != nil {
		t.Fatalf("stopped by the partner: %v", d)
	}
	if reason, _ := st.frozen(merchant); reason != "" {
		t.Fatalf("the partner's word needs no confirmation: %q", reason)
	}
	d, err := st.svc.StopDevice(ctx, tenant, "", joao.deviceID, payments.Stop{By: payments.StoppedByOperator, Reason: "reported stolen, ticket 512", Actor: "ana@goonerspay.example"})
	if err != nil || d.RevokedBy != "operator" {
		t.Fatalf("stopped by an operator: %+v %v", d, err)
	}
	if c, _ := joao.do("GET", "/v1/merchants/"+merchant, nil); c != http.StatusUnauthorized {
		t.Fatalf("its session: %d", c)
	}

	// ---- a phone leaves the shop, and two stop each other ----
	add(ana, list(owner, maria, joao, ana))
	add(joao, list(owner, maria, joao, ana))
	if c, d := ana.do("POST", stop(ana.deviceID), map[string]any{"reason": "despareado"}); c != 200 || d["revoked_by_device"] != ana.deviceID {
		t.Fatalf("a phone unpaired: %d %v", c, d)
	}
	if reason, _ := st.frozen(merchant); reason != "" {
		t.Fatalf("a phone that leaves stops no money: %q", reason)
	}
	st.sendNostr()
	for range 8 { // whoever is second was stopped a moment before: exactly one is left
		var wg sync.WaitGroup
		codes := make([]int, 2)
		for i, x := range [][2]*phone{{maria, joao}, {joao, maria}} {
			wg.Go(func() { codes[i], _ = x[0].confirmed("POST", stop(x[1].deviceID), lost) })
		}
		wg.Wait()
		slices.Sort(codes)
		if fmt.Sprint(codes) != "[200 401]" {
			t.Fatalf("two phones stopping each other: %v", codes)
		}
		ps := st.phones(merchant)
		back := maria
		if ps[joao.deviceID]["status"] == "revoked" {
			back = joao
		}
		if ps[maria.deviceID]["status"] == ps[joao.deviceID]["status"] {
			t.Fatalf("after two phones stopped each other: %v and %v", ps[maria.deviceID], ps[joao.deviceID])
		}
		add(back, list(owner, maria, joao))
	}

	// Nobody confirms: a day later the money moves again, though the list still names the phone.
	if c, _ := maria.confirmed("POST", stop(joao.deviceID), lost); c != 200 {
		t.Fatalf("Maria stops João's phone again: %d", c)
	}
	ck.advance(24*time.Hour - time.Minute)
	if reason, _ := st.frozen(merchant); reason != "device_stopped" {
		t.Fatalf("a minute before the day is over: %q", reason)
	}
	ck.advance(2 * time.Minute)
	if reason, _ := st.frozen(merchant); reason != "" || st.phones(merchant)[joao.deviceID]["listed"] != true {
		t.Fatalf("a day later: %q", reason)
	}

	// The trail says who did what.
	var acts []string
	rows, _ := st.pool.Query(ctx, `SELECT DISTINCT action || ' ' || split_part(actor, ':', 1) FROM ops_audit WHERE action LIKE 'device.%' ORDER BY 1`)
	for rows.Next() {
		var a string
		_ = rows.Scan(&a)
		acts = append(acts, a)
	}
	if fmt.Sprint(acts) != "[device.list device device.register device device.register enrollment device.revoke ana@goonerspay.example device.revoke api device.revoke device]" {
		t.Errorf("the audit trail: %v", acts)
	}
}

// Whoever reports a stolen phone's terminal means the phone: its card sales stopped, but it could
// still refund and pay out.
func TestATerminalTakesItsPhoneAlong(t *testing.T) {
	st := newStack(t)
	owner, _ := enrolledPhone(t, st)
	st.call("POST", "/v1/terminals/"+owner.terminal+"/revoke", map[string]any{"reason": "device stolen"}, 200)
	if c, _ := owner.do("GET", "/v1/merchants/"+owner.merchant, nil); c != http.StatusUnauthorized {
		t.Fatalf("the phone of a stolen terminal still has its session: %d", c)
	}
	if d := st.phones(owner.merchant)[owner.deviceID]; d["status"] != "revoked" || d["revoked_by"] != "partner" {
		t.Fatalf("the phone: %v", d)
	}
	st.call("POST", "/v1/terminals/"+owner.terminal+"/revoke", map[string]any{"reason": "device stolen"}, 409)
	// A card machine that is no phone's stops alone.
	_, m := st.call("POST", "/v1/terminals", map[string]any{"merchant_id": owner.merchant}, 201)
	st.call("POST", "/v1/terminals/"+m["terminal_id"].(string)+"/revoke", map[string]any{"reason": "broken"}, 200)
}

// Money leaves a merchant only with somebody at the phone, whichever way it goes.
func TestMoneyOutNeedsSomebodyAtThePhone(t *testing.T) {
	st := newStack(t)
	owner, _ := enrolledPhone(t, st)
	for path, body := range map[string]map[string]any{
		"/v1/payouts":               {"quote_id": "qt_x"},
		"/v1/crypto/withdrawals":    {"asset": "BTC", "network": "bitcoin", "address": "bc1qar0srrr7xfkvy5l643lydnw9re59gtzzwf5mdq", "amount": "0.00001"},
		"/v1/international/payouts": {"currency": "USD", "amount": "1.00", "beneficiary": map[string]any{"name": "Acme Inc", "type": "business", "country": "US", "routing_number": "026009593", "account_number": "12345678"}},
	} {
		if c, out := owner.do("POST", path, body); c != http.StatusForbidden || out["code"] != "step_up_required" {
			t.Errorf("%s with nobody at the phone: %d %v", path, c, out)
		}
		if c, out := owner.confirmed("POST", path, body); c == http.StatusForbidden || c == http.StatusUnauthorized || c >= 500 {
			t.Errorf("%s confirmed on the phone: %d %v", path, c, out)
		}
		if c, out := st.call("POST", path, body, 0); c == http.StatusForbidden { // a partner's server has no finger to show
			t.Errorf("%s by the partner: %d %v", path, c, out)
		}
	}
}

// Where nothing is attested a copied device key opens a session, but not beside the phone's own:
// each login ends the other's, so the shop notices.
func TestACopiedKeyPutsThePhoneOut(t *testing.T) {
	ck := &clock{}
	st := newStack(t, func(c *payments.Config) { c.Now = ck.now })
	owner, _ := enrolledPhone(t, st)
	other := *owner
	other.dpop, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if c, out := other.login(t); c != 200 {
		t.Fatalf("the copy's login: %d %v", c, out)
	}
	ask := func(p *phone) int { c, _ := p.do("GET", "/v1/merchants/"+owner.merchant, nil); return c }
	if a, b := ask(owner), ask(&other); a != 200 || b != 200 { // the phone may be in the middle of a sale
		t.Fatalf("right after the second login: %d %d", a, b)
	}
	ck.advance(61 * time.Second)
	if a, b := ask(owner), ask(&other); a != http.StatusUnauthorized || b != 200 {
		t.Fatalf("a minute after the second login: %d %d", a, b)
	}
}
