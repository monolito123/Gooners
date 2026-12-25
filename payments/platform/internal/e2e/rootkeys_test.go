package e2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// Replacing a merchant's root key (docs/03 §4.4), lost and then compromised: two operators,
// the phone that brings the new key, what the old key can no longer do, and the hold on
// money leaving the merchant.
func TestRootKeyReplacement(t *testing.T) {
	ck := &clock{}
	st := newStack(t, func(c *payments.Config) { c.Now = ck.now })
	ctx := context.Background()
	const ana, bruno = "ana@goonerspay.example", "bruno@goonerspay.example"

	npubOf := func(k nostr.Keys) string { n, _ := nostr.EncodeNpub(k.PubHex); return n }
	enroll := func(p *phone, code string, list nostr.Event) (int, map[string]any) {
		body, _ := json.Marshal(map[string]any{"device_npub": npubOf(p.device), "platform": "android", "authorization_event": list})
		return p.raw("POST", "/v1/enrollment", "Enrollment "+code, body, "")
	}
	add := func(merchant string, p *phone, list nostr.Event, want int) map[string]any {
		t.Helper()
		_, out := st.call("POST", "/v1/merchants/"+merchant+"/devices", map[string]any{"device_npub": npubOf(p.device), "platform": "android", "authorization_event": list}, want)
		return out
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// login takes a new session key each time: the same login twice in a second is a replay.
	login := func(p *phone) (int, map[string]any) {
		t.Helper()
		p.dpop, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		return p.login(t)
	}
	refused := func(err error, words string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), words) {
			t.Fatalf("want an error about %q, got %v", words, err)
		}
	}

	owner, root1 := enrolledPhone(t, st)
	merchant := owner.merchant
	cashier := newPhone(st)
	add(merchant, cashier, deviceList(t, root1, merchant, time.Now().Add(time.Second), owner, cashier), 201)
	if c, out := login(cashier); c != 200 || out["root_npub"] != npubOf(root1) {
		t.Fatalf("the cashier's login names the root key: %d %v", c, out)
	}

	// Money to move: a sale's wallet balance, some bitcoin and an account in dollars.
	_, terminal := st.call("POST", "/v1/terminals", map[string]any{"merchant_id": merchant}, 201)
	st.sale(merchant, terminal["terminal_id"].(string), 90_000)
	for _, b := range []map[string]any{{"asset": "BTC", "brl_amount": 200_00}, {"asset": "USD", "brl_amount": 300_00}} {
		b["merchant_id"], b["side"] = merchant, "buy"
		_, q := st.call("POST", "/v1/conversions", b, 201)
		st.call("POST", "/v1/conversions/"+q["id"].(string)+"/execute", nil, 200)
	}
	other, otherAccount := st.merchant(st.key)
	_ = other
	// moneyOut tries every way money leaves the merchant, each for a small amount.
	moneyOut := func(want string) {
		t.Helper()
		for name, try := range map[string]func() map[string]any{
			"payout": func() map[string]any {
				_, out := st.call("POST", "/v1/payouts/quotes", map[string]any{"account_id": owner.account, "amount": 1000, "destination": map[string]any{"type": "pix", "key_type": "cnpj", "key": "12345678000195"}}, 0)
				return out
			},
			"transfer": func() map[string]any {
				_, out := st.call("POST", "/v1/transfers", map[string]any{"from_account": owner.account, "to_account": otherAccount, "amount": 100}, 0)
				return out
			},
			"crypto": func() map[string]any {
				_, out := st.call("POST", "/v1/crypto/withdrawals", map[string]any{"merchant_id": merchant, "asset": "BTC", "network": "bitcoin", "address": "bc1qar0srrr7xfkvy5l643lydnw9re59gtzzwf5mdq", "amount": "0.00001"}, 0)
				return out
			},
			"abroad": func() map[string]any {
				_, out := st.call("POST", "/v1/international/payouts", map[string]any{"merchant_id": merchant, "currency": "USD", "amount": "1.00",
					"beneficiary": map[string]any{"name": "Acme Inc", "type": "business", "country": "US", "routing_number": "026009593", "account_number": "12345678"}}, 0)
				return out
			},
		} {
			if out := try(); want == "" && out["id"] == nil || want != "" && out["code"] != want {
				t.Errorf("%s: want %q, got %v", name, want, out)
			}
		}
	}
	moneyOut("")
	// A quote taken before the freeze does not get round it.
	_, quote := st.call("POST", "/v1/payouts/quotes", map[string]any{"account_id": owner.account, "amount": 1000, "destination": map[string]any{"type": "pix", "key_type": "cnpj", "key": "12345678000195"}}, 201)

	// ---- the phrase and the owner's phone are lost ----
	// A code given out before: it will not enroll whoever holds it once the change is approved.
	_, before := st.call("POST", "/v1/merchants/"+merchant+"/enrollment-codes", nil, 201)
	_, err := st.svc.RequestRootRebind(ctx, tenant, merchant, "stolen", "liveness 1", ana)
	refused(err, "lost or compromised")
	_, err = st.svc.RequestRootRebind(ctx, tenant, merchant, payments.RootLost, " ", ana)
	refused(err, "identified again")
	_, err = st.svc.RequestRootRebind(ctx, tenant, other, payments.RootLost, "liveness 1", ana)
	refused(err, "no root key")
	r, err := st.svc.RequestRootRebind(ctx, tenant, merchant, payments.RootLost, "liveness 8812, RG and one-time code", ana)
	must(err)
	_, err = st.svc.RequestRootRebind(ctx, tenant, merchant, payments.RootLost, "again", bruno)
	refused(err, "already open")
	_, err = st.svc.RootRebindCode(ctx, tenant, r.ID, ana)
	refused(err, "once approved")
	_, err = st.svc.DecideRootRebind(ctx, tenant, r.ID, true, "looks right", " ANA@goonerspay.example")
	refused(err, "another operator")
	if _, err := st.pool.Exec(ctx, `UPDATE root_rebinds SET status = 'approved', decided_by = 'Ana@GoonersPay.example' WHERE id = $1`, r.ID); err == nil {
		t.Fatal("the database let one operator approve their own request")
	}
	moneyOut("") // a lost key freezes nothing by itself
	r, err = st.svc.DecideRootRebind(ctx, tenant, r.ID, true, "called the owner on the KYB number", bruno)
	must(err)
	if r.Status != "approved" || r.RequestedBy != ana || r.DecidedBy != bruno || r.OldRootNpub != npubOf(root1) {
		t.Fatalf("approved: %+v", r)
	}
	_, err = st.svc.DecideRootRebind(ctx, tenant, r.ID, false, "changed my mind", ana)
	refused(err, "already approved")

	// Nobody enrolls around it: not the partner, not an older code, not the old key.
	st.call("POST", "/v1/merchants/"+merchant+"/enrollment-codes", nil, 409)
	stranger := newPhone(st)
	rootX, _ := nostr.GenerateKeys()
	if c, _ := enroll(stranger, before["code"].(string), deviceList(t, rootX, merchant, time.Now(), stranger)); c != 401 {
		t.Fatalf("a code from before the approval: %d", c)
	}
	if out := add(merchant, stranger, deviceList(t, root1, merchant, time.Now().Add(2*time.Second), owner, stranger), 409); !strings.Contains(str(out["detail"]), "being replaced") {
		t.Fatalf("the old key after the approval: %v", out)
	}

	first, err := st.svc.RootRebindCode(ctx, tenant, r.ID, ana)
	must(err)
	code, err := st.svc.RootRebindCode(ctx, tenant, r.ID, bruno)
	must(err)
	if c, _ := owner.raw("GET", "/v1/enrollment", "Enrollment "+first.Code, nil, ""); c != 401 {
		t.Fatalf("a code replaced by a newer one: %d", c)
	}
	fresh := newPhone(st)
	// Read out over the phone and typed as heard: no hyphens, digits for the letters they look like.
	heard := strings.NewReplacer("-", " ", "O", "0", "I", "1", "B", "8").Replace(code.Code)
	c, info := fresh.raw("GET", "/v1/enrollment", "Enrollment "+strings.ToLower(heard), nil, "")
	listed, _ := info["devices"].([]any)
	if c != 200 || info["root_npub"] != nil || len(listed) != 2 {
		t.Fatalf("the new phone's enrollment: %d %v", c, info)
	}
	// The new key must be new; its list keeps the cashier's phone and drops the lost one.
	if c, out := enroll(fresh, code.Code, deviceList(t, root1, merchant, time.Now().Add(3*time.Second), fresh, cashier)); c != 422 || !strings.Contains(str(out["detail"]), "already used") {
		t.Fatalf("the old key again: %d %v", c, out)
	}
	root2, _ := nostr.GenerateKeys()
	if c, out := enroll(fresh, code.Code, deviceList(t, root2, merchant, time.Now().Add(-time.Minute), fresh, cashier)); c != 201 {
		t.Fatalf("the new key: %d %v", c, out)
	}
	if c, _ := login(owner); c != 401 {
		t.Fatalf("the lost phone still logs in: %d", c)
	}
	for name, p := range map[string]*phone{"the new phone": fresh, "the cashier": cashier} {
		if c, out := login(p); c != 200 || out["root_npub"] != npubOf(root2) {
			t.Fatalf("%s: %d %v", name, c, out)
		}
	}
	// The cashier's phone was offline during the change: its journal still names the old key.
	e1 := journalEntry(t, cashier.device, root1.PubHex, 1, nil, "session_start", nil)
	id1 := e1.ID
	e2 := journalEntry(t, cashier.device, root2.PubHex, 2, &id1, "session_start", nil)
	if c, out := cashier.do("POST", "/v1/terminal/journal", map[string]any{"entries": []nostr.Event{e1, e2}}); c != 200 || num(out["accepted"]) != 2 {
		t.Fatalf("a journal across the change: %d %v", c, out)
	}
	id2 := e2.ID
	if c, _ := cashier.do("POST", "/v1/terminal/journal", map[string]any{"entries": []nostr.Event{journalEntry(t, cashier.device, rootX.PubHex, 3, &id2, "session_start", nil)}}); c != 422 {
		t.Fatalf("a journal naming a stranger's key: %d", c)
	}

	// A day before money can leave; sales go on.
	_, m := st.call("GET", "/v1/merchants/"+merchant, nil, 200)
	frozen, _ := m["payouts_frozen"].(map[string]any)
	if m["root_npub"] != npubOf(root2) || frozen["reason"] != "root_key_changed" || frozen["until"] == nil {
		t.Fatalf("after the change: %v", m)
	}
	moneyOut("payouts_frozen")
	st.call("POST", "/v1/payouts", map[string]any{"quote_id": quote["id"]}, 409)
	st.sale(merchant, terminal["terminal_id"].(string), 5_000)
	// An alarm raised and withdrawn during that day does not end the wait early.
	ck.advance(time.Hour)
	r, err = st.svc.RequestRootRebind(ctx, tenant, merchant, payments.RootCompromised, "a caller who knew the CNPJ", ana)
	must(err)
	_, err = st.svc.DecideRootRebind(ctx, tenant, r.ID, false, "nobody at the KYB number asked for it", bruno)
	must(err)
	if _, m := st.call("GET", "/v1/merchants/"+merchant, nil, 200); m["payouts_frozen"] == nil || m["payouts_frozen"].(map[string]any)["until"] != frozen["until"] {
		t.Fatalf("a withdrawn alarm changed the hold: %v, want until %v", m["payouts_frozen"], frozen["until"])
	}
	moneyOut("payouts_frozen")
	ck.advance(23*time.Hour + time.Minute)
	moneyOut("")

	// ---- the new key is stolen ----
	r, err = st.svc.RequestRootRebind(ctx, tenant, merchant, payments.RootCompromised, "liveness 9120, one-time code; phishing", bruno)
	must(err)
	moneyOut("payouts_frozen")
	thief := newPhone(st)
	if out := add(merchant, thief, deviceList(t, root2, merchant, time.Now().Add(4*time.Second), fresh, cashier, thief), 409); !strings.Contains(str(out["detail"]), "compromised") {
		t.Fatalf("the thief's phone: %v", out)
	}
	if c, _ := login(cashier); c != 200 {
		t.Fatalf("the till stops before anyone decided: %d", c)
	}
	// Withdrawn: the owner found out it was a false alarm.
	_, err = st.svc.DecideRootRebind(ctx, tenant, r.ID, false, "false alarm: the owner's own new tablet", bruno)
	must(err)
	moneyOut("")
	add(merchant, thief, deviceList(t, root2, merchant, time.Now().Add(5*time.Second), fresh, cashier, thief), 201) // before it was known
	r, err = st.svc.RequestRootRebind(ctx, tenant, merchant, payments.RootCompromised, "liveness 9133: it was not a false alarm", ana)
	must(err)
	_, err = st.svc.DecideRootRebind(ctx, tenant, r.ID, true, "confirmed by phone", bruno)
	must(err)
	for name, p := range map[string]*phone{"the owner": fresh, "the cashier": cashier, "the thief": thief} {
		if c, _ := login(p); c != 401 {
			t.Fatalf("%s still logs in after the approval: %d", name, c)
		}
	}
	code, err = st.svc.RootRebindCode(ctx, tenant, r.ID, ana)
	must(err)
	again := newPhone(st)
	if c, info := again.raw("GET", "/v1/enrollment", "Enrollment "+code.Code, nil, ""); c != 200 || info["devices"] != nil {
		t.Fatalf("a compromised key keeps no phones: %d %v", c, info)
	}
	for _, old := range []nostr.Keys{root1, root2} {
		if c, _ := enroll(again, code.Code, deviceList(t, old, merchant, time.Now(), again)); c != 422 {
			t.Fatalf("a key the merchant used before: %d", c)
		}
	}
	root3, _ := nostr.GenerateKeys()
	if c, out := enroll(again, code.Code, deviceList(t, root3, merchant, time.Now(), again)); c != 201 {
		t.Fatalf("the third key: %d %v", c, out)
	}
	if c, _ := login(again); c != 200 {
		t.Fatalf("the owner's phone with the third key: %d", c)
	}
	moneyOut("payouts_frozen")
	// The cashier comes back with the same phone, and with the terminal it had.
	add(merchant, cashier, deviceList(t, root3, merchant, time.Now().Add(time.Second), again, cashier), 201)
	was := cashier.terminal
	if c, _ := login(cashier); c != 200 || cashier.terminal != was {
		t.Fatalf("the cashier's phone added again: %d, terminal %s (was %s)", c, cashier.terminal, was)
	}

	// What operators, the partner and the audit trail were told.
	root, err := st.svc.MerchantRootKey(ctx, tenant, merchant)
	must(err)
	if root.Npub != npubOf(root3) || len(root.Rebinds) != 4 || root.Rebinds[0].Status != "completed" || root.Rebinds[0].NewRootNpub != npubOf(root3) ||
		len(root.Devices) != 5 || root.Devices[0].Status != "active" || root.PayoutsFrozen == nil {
		t.Fatalf("the merchant's root key: %+v", root)
	}
	if open, err := st.svc.RootRebinds(ctx, tenant, ""); err != nil || len(open) != 0 {
		t.Fatalf("still waiting: %v %v", open, err)
	}
	var events, audited []string
	rows, _ := st.pool.Query(ctx, `SELECT body->'data'->>'status' FROM (SELECT body::jsonb AS body, id FROM webhook_deliveries WHERE type = 'merchant.root_key_rebind') d ORDER BY id`)
	for rows.Next() {
		var s *string
		if rows.Scan(&s) == nil && s != nil {
			events = append(events, *s)
		}
	}
	want := []string{"requested", "approved", "completed", "requested", "rejected", "requested", "rejected", "requested", "approved", "completed"}
	if !slices.Equal(events, want) {
		t.Errorf("webhooks: %v, want %v", events, want)
	}
	rows, _ = st.pool.Query(ctx, `SELECT replace(action, 'merchant.root_rebind.', '') FROM ops_audit WHERE target = $1 AND action LIKE 'merchant.root_rebind.%' ORDER BY seq`, merchant)
	for rows.Next() {
		var a string
		_ = rows.Scan(&a)
		audited = append(audited, a)
	}
	if want := []string{"request", "approve", "complete", "request", "reject", "request", "reject", "request", "approve", "complete"}; !slices.Equal(audited, want) {
		t.Errorf("audit trail: %v", audited)
	}
}

// Two phones racing to be the merchant's first: the second key does not take the first one's
// place, nor drop its phone.
func TestFirstRootKeyWins(t *testing.T) {
	st := newStack(t)
	merchant, _ := st.merchant(st.key)
	type attempt struct {
		p    *phone
		root nostr.Keys
		code string
	}
	var as [6]attempt
	for i := range as {
		_, ec := st.call("POST", "/v1/merchants/"+merchant+"/enrollment-codes", nil, 201)
		as[i] = attempt{p: newPhone(st), code: ec["code"].(string)}
		as[i].root, _ = nostr.GenerateKeys()
	}
	got := make(chan int, len(as))
	for _, a := range as {
		go func() {
			npub, _ := nostr.EncodeNpub(a.p.device.PubHex)
			body, _ := json.Marshal(map[string]any{"device_npub": npub, "platform": "android", "authorization_event": deviceList(t, a.root, merchant, time.Now(), a.p)})
			c, _ := a.p.raw("POST", "/v1/enrollment", "Enrollment "+a.code, body, "")
			got <- c
		}()
	}
	won := 0
	for range as {
		if c := <-got; c == 201 {
			won++
		} else if c != 409 && c != 422 {
			t.Errorf("a losing phone: HTTP %d", c)
		}
	}
	active := 0
	for _, a := range as {
		if c, _ := a.p.login(t); c == 200 {
			active++
			npub, _ := nostr.EncodeNpub(a.root.PubHex)
			if _, m := st.call("GET", "/v1/merchants/"+merchant, nil, 200); m["root_npub"] != npub {
				t.Errorf("the phone that works did not bring the root key")
			}
		}
	}
	if won != 1 || active != 1 {
		t.Errorf("%d phones enrolled as the first, %d work; want 1 and 1", won, active)
	}
}

// A restricted merchant's money is held whatever it is kept in.
func TestRestrictedMerchantSendsNothing(t *testing.T) {
	st := newStack(t)
	merchant, account := st.merchant(st.key)
	_, terminal := st.call("POST", "/v1/terminals", map[string]any{"merchant_id": merchant}, 201)
	st.sale(merchant, terminal["terminal_id"].(string), 90_000)
	for _, asset := range []string{"BTC", "USD"} {
		_, q := st.call("POST", "/v1/conversions", map[string]any{"merchant_id": merchant, "side": "buy", "asset": asset, "brl_amount": 200_00}, 201)
		st.call("POST", "/v1/conversions/"+q["id"].(string)+"/execute", nil, 200)
	}
	if _, err := st.svc.SetMerchantStatus(context.Background(), tenant, merchant, payments.MerchantRestricted, "fraud review", "ana@goonerspay.example"); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]map[string]any{
		"/v1/payouts/quotes":     {"account_id": account, "amount": 1000, "destination": map[string]any{"type": "pix", "key_type": "cnpj", "key": "12345678000195"}},
		"/v1/crypto/withdrawals": {"merchant_id": merchant, "asset": "BTC", "network": "bitcoin", "address": "bc1qar0srrr7xfkvy5l643lydnw9re59gtzzwf5mdq", "amount": "0.0001"},
		"/v1/international/payouts": {"merchant_id": merchant, "currency": "USD", "amount": "1.00",
			"beneficiary": map[string]any{"name": "Acme Inc", "type": "business", "country": "US", "routing_number": "026009593", "account_number": "12345678"}},
	} {
		if _, out := st.call("POST", path, body, 409); out["code"] != "merchant_not_active" {
			t.Errorf("%s of a restricted merchant: %v", path, out)
		}
	}
}
