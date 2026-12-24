package e2e

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/internal/vault"
)

// says fails unless err is a conflict that names every one of words.
func says(t *testing.T, err error, words ...string) {
	t.Helper()
	if !errors.Is(err, payments.ErrConflict) {
		t.Fatalf("not refused: %v", err)
	}
	for _, w := range words {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("%q is missing in: %v", w, err)
		}
	}
}

// stubborn is a KMS that does not let a key be destroyed, or that has not brought it back yet.
type stubborn struct{ vault.KMS }

func (stubborn) Destroy(context.Context, string) (time.Time, error) {
	return time.Time{}, errors.New("AccessDeniedException")
}
func (stubborn) Partner(string) (vault.KEK, error) { return nil, errors.New("pending deletion") }

// A partner leaves. Once it uses nothing here and none of what is sealed for it has to be kept, two
// operators destroy its key; another partner notices nothing (runbook §4.23).
func TestAPartnerLeaves(t *testing.T) {
	st := newStack(t)
	other, ctx := st.partner(tenantB), t.Context()
	theirs := make(chan string, 64)
	hooks := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		theirs <- r.Header.Get("webhook-id")
	}))
	t.Cleanup(hooks.Close)
	other.call("POST", "/v1/webhook-endpoints", map[string]any{"url": hooks.URL, "events": []string{"*"}}, 201)

	// Both have sales with the same card, a key each.
	shop, account, terminal := st.tiered(cnpj("707070700001"), "A")
	sale := st.sale(shop, terminal, 100_00)
	theirShop, _, theirTerminal := other.tiered(cnpj("707070700002"), "A")
	theirSale := other.sale(theirShop, theirTerminal, 100_00)
	keys, err := st.svc.PartnerKeys(ctx, "")
	if err != nil || len(keys) != 2 || keys[0].KeyID == keys[1].KeyID || keys[0].Status != payments.KeyInUse || keys[1].Status != payments.KeyInUse {
		t.Fatalf("keys: %+v, %v", keys, err)
	}

	// The one that leaves has a dispute with a document, and a crypto charge that says who pays.
	d := st.chargeback("LEAVES-1", sale, "consumer_dispute", 40_00)
	st.document(d.ID, []byte("%PDF-1.4 the customer's order"), 201)
	cryptoShop := cryptoMerchant(t, st, "707070700003", "Moedas Ltda")
	charged, _ := charge(t, st, cryptoShop, 50_00, map[string]any{"type": "natural", "name": "Ana Souza", "document": "52998224725", "country": "BR"})

	const ana, bia = "ops:ana", "ops:bia"
	ask := func() error {
		_, err := st.svc.RequestKeyDestruction(ctx, tenant, "the contract ended", ana)
		return err
	}
	last := time.Now().Add(payments.CardRetention).In(time.FixedZone("", -3*3600)).Format(time.DateOnly)
	says(t, ask(), "API keys that still work: 1", "merchants that are not closed: 2", "card numbers, for refunds and disputes: 1, the last until "+last,
		"documents of disputes: 1", "crypto payments with who paid them: 1", "open disputes: 1", "payments under way: 1", "in the account "+ledger.MerchantWallet(shop)+": ")
	closes := func(merchant string) error {
		_, err := st.svc.SetMerchantStatus(ctx, tenant, merchant, payments.MerchantClosed, "the partner leaves", ana)
		return err
	}
	says(t, closes(shop), "the merchant still has", "open disputes: 1", "in the account "+ledger.MerchantWallet(shop)+": ")
	says(t, closes(cryptoShop), "payments under way: 1")

	// It settles everything.
	if _, err := st.ends("LEAVES-1", payments.NoticeLost, 0); err != nil {
		t.Fatal(err)
	}
	st.call("POST", "/v1/payment-intents/"+charged+"/cancel", nil, 200)
	st.call("POST", "/v1/payouts", map[string]any{"quote_id": st.quote(account, st.wallet(account), 201)["id"]}, 201)
	for _, m := range []string{shop, cryptoShop} {
		if err := closes(m); err != nil {
			t.Fatal(err)
		}
	}
	st.exec(`UPDATE api_clients SET revoked_at = now() WHERE tenant_id = $1`, tenant)

	// What remains is what has to be kept, each for its own time.
	kept := func(want ...string) {
		t.Helper()
		k, err := st.svc.PartnerKeys(ctx, tenant)
		if err != nil || len(k) != 1 {
			t.Fatalf("%+v, %v", k, err)
		}
		var have []string
		for _, h := range k[0].InTheWay {
			have = append(have, h.What)
		}
		if !slices.Equal(have, want) {
			t.Fatalf("in the way: %q, want %q", have, want)
		}
	}
	kept("card numbers, for refunds and disputes", "crypto payments with who paid them", "documents of disputes")
	now := time.Now()
	if n, err := st.svc.PurgeCards(ctx, now.Add(payments.CardRetention-time.Hour)); err != nil || n != 0 {
		t.Fatalf("%d card numbers deleted too early, %v", n, err)
	}
	st.exec(`UPDATE card_vault SET last_used_at = $2 WHERE tenant_id = $1`, tenant, now.Add(-payments.CardRetention-time.Hour))
	if n, err := st.svc.PurgeCards(ctx, now); err != nil || n != 1 {
		t.Fatalf("%d card numbers deleted, %v", n, err)
	}
	kept("crypto payments with who paid them", "documents of disputes")
	st.exec(`UPDATE disputes SET updated_at = $2 WHERE tenant_id = $1`, tenant, now.Add(-payments.DisputeFileRetention-time.Hour))
	if _, err := st.svc.PurgeDisputeFiles(ctx, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.svc.RedactTravelRule(ctx, now.AddDate(10, 1, 0)); err != nil {
		t.Fatal(err)
	}
	kept()

	// Two operators.
	decide := func(approve bool, who string) (*payments.PartnerKey, error) {
		return st.svc.DecideKeyDestruction(ctx, st.kms, tenant, approve, "checked with the contract", who)
	}
	if _, err := decide(true, bia); !errors.Is(err, payments.ErrConflict) {
		t.Fatalf("approved what nobody asked for: %v", err)
	}
	if err := ask(); err != nil {
		t.Fatal(err)
	}
	says(t, ask(), "destruction requested already")
	if _, err := decide(true, "OPS:Ana"); !errors.Is(err, payments.ErrConflict) || !strings.Contains(err.Error(), "another operator") {
		t.Fatalf("approved by who asked: %v", err)
	}
	if k, err := decide(false, ana); err != nil || k.Status != payments.KeyInUse || k.RequestedBy != "" {
		t.Fatalf("withdrawn: %+v, %v", k, err)
	}
	if err := ask(); err != nil {
		t.Fatal(err)
	}
	// Something new meanwhile stops the approval too.
	st.exec(`UPDATE api_clients SET revoked_at = NULL WHERE tenant_id = $1`, tenant)
	_, err = decide(true, bia)
	says(t, err, "API keys that still work: 1")
	st.exec(`UPDATE api_clients SET revoked_at = now() WHERE tenant_id = $1`, tenant)
	secret, err := st.vault.SealSecret(ctx, tenant, "before", "x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.svc.DecideKeyDestruction(ctx, stubborn{st.kms}, tenant, true, "checked", bia); err == nil {
		t.Fatal("destroyed, says a platform whose KMS refused")
	}
	if got, err := st.vault.OpenSecret(ctx, secret, "x"); err != nil || got != "before" {
		t.Fatalf("a key that is still there: %q, %v", got, err)
	}
	k, err := decide(true, bia) // the request still stands
	if err != nil || k.Status != payments.KeyDestroyed || k.RequestedBy != ana || k.DestroyedBy != bia || k.RecoverableUntil <= now.AddDate(0, 0, 29).UTC().Format(time.RFC3339) {
		t.Fatalf("destroyed: %+v, %v", k, err)
	}
	if _, err := st.vault.OpenSecret(ctx, secret, "x"); !errors.Is(err, vault.ErrDestroyed) {
		t.Fatalf("a secret of who left: %v", err)
	}

	// Nothing is sent to it any more. The other partner's webhooks arrive.
	var given, waiting, enabled int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE e.tenant_id = $1 AND w.abandoned_at IS NOT NULL), count(*) FILTER (WHERE w.abandoned_at IS NULL),
		count(DISTINCT e.id) FILTER (WHERE e.disabled_at IS NULL) FROM webhook_deliveries w JOIN webhook_endpoints e ON e.id = w.endpoint_id`, tenant).Scan(&given, &waiting, &enabled); err != nil {
		t.Fatal(err)
	}
	if n, err := st.dispatch.Once(ctx); err != nil || given == 0 || waiting == 0 || n != waiting || len(theirs) != waiting || enabled != 1 {
		t.Fatalf("%d of the other partner's %d webhooks arrived, %d given up, %d endpoints in use, %v", n, waiting, given, enabled, err)
	}
	var token string
	if err := st.pool.QueryRow(ctx, `SELECT pan_token FROM payment_intents WHERE id = $1`, theirSale).Scan(&token); err != nil {
		t.Fatal(err)
	}
	if pan, err := st.vault.RevealPAN(ctx, token); err != nil || pan != visaPAN {
		t.Fatalf("the other partner's card, which was used at both: %q, %v", pan, err)
	}

	// The KMS can still bring the key back, and has to before the platform uses it.
	if _, err := st.svc.RestorePartnerKey(ctx, stubborn{st.kms}, tenant, "the wrong partner", ana); !errors.Is(err, payments.ErrConflict) || !strings.Contains(err.Error(), "bring the key back first") {
		t.Fatalf("restored a key the KMS does not have: %v", err)
	}
	if k, err = st.svc.RestorePartnerKey(ctx, st.kms, tenant, "the wrong partner", ana); err != nil || k.Status != payments.KeyInUse || k.DestroyedBy != "" || k.RequestedBy != "" {
		t.Fatalf("restored: %+v, %v", k, err)
	}
	if got, err := st.vault.OpenSecret(ctx, secret, "x"); err != nil || got != "before" {
		t.Fatalf("after that: %q, %v", got, err)
	}
	if _, err := st.svc.RestorePartnerKey(ctx, st.kms, tenant, "again", ana); !errors.Is(err, payments.ErrConflict) {
		t.Fatalf("restored a key in use: %v", err)
	}
	rows, err := st.pool.Query(ctx, `SELECT actor || ' ' || action FROM ops_audit WHERE tenant_id = $1 AND action LIKE 'partner_key.%' ORDER BY id`, tenant)
	if err != nil {
		t.Fatal(err)
	}
	trail, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if want := []string{ana + " partner_key.destroy_request", ana + " partner_key.destroy_reject", ana + " partner_key.destroy_request", bia + " partner_key.destroy", ana + " partner_key.restore"}; err != nil || !slices.Equal(trail, want) {
		t.Fatalf("the trail: %q, %v", trail, err)
	}
	if _, err := st.svc.RequestKeyDestruction(ctx, "00000000-0000-4000-8000-0000000000cc", "who?", ana); !errors.Is(err, payments.ErrNotFound) {
		t.Fatalf("a partner nobody knows: %v", err)
	}
	st.verifyLedger("after a partner left")
}

// A webhook that cannot be signed fails like one nobody answers, and holds up nobody else's.
func TestAnEndpointWhoseSecretDoesNotOpen(t *testing.T) {
	st := newStack(t)
	other, ctx := st.partner(tenantB), t.Context()
	arrived := 0
	hooks := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { arrived++ }))
	t.Cleanup(hooks.Close)
	first, _, till := st.tiered(cnpj("737373730001"), "A")
	st.sale(first, till, 10_00) // its webhooks are the oldest
	other.call("POST", "/v1/webhook-endpoints", map[string]any{"url": hooks.URL, "events": []string{"*"}}, 201)
	second, _, till2 := other.tiered(cnpj("737373730002"), "A")
	other.sale(second, till2, 10_00)
	st.exec(`UPDATE webhook_endpoints SET secret = regexp_replace(secret, '^sealed\.v1\.[^.]+', 'sealed.v1.another-key') WHERE tenant_id = $1`, tenant)
	var mine, theirs int
	const waiting = `SELECT count(*) FILTER (WHERE e.tenant_id = $1), count(*) FILTER (WHERE e.tenant_id <> $1) FROM webhook_deliveries w JOIN webhook_endpoints e ON e.id = w.endpoint_id
		WHERE w.delivered_at IS NULL`
	if err := st.pool.QueryRow(ctx, waiting, tenant).Scan(&mine, &theirs); err != nil || mine == 0 || theirs == 0 || mine+theirs > 50 {
		t.Fatalf("waiting: %d and %d, %v", mine, theirs, err)
	}
	if n, err := st.dispatch.Once(ctx); err != nil || n != theirs || arrived != theirs {
		t.Fatalf("%d of %d arrived (%d), %v", n, theirs, arrived, err)
	}
	var tried, untouched int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE w.attempts = 1 AND w.next_at > now()), count(*) FILTER (WHERE w.attempts = 0 AND w.next_at <= now()) FROM webhook_deliveries w
		JOIN webhook_endpoints e ON e.id = w.endpoint_id WHERE e.tenant_id = $1`, tenant).Scan(&tried, &untouched); err != nil || tried != 1 || untouched != mine-1 {
		t.Fatalf("%d of %d have used up a try, %d wait untouched: %v", tried, mine, untouched, err)
	}
	if !strings.Contains(st.logs.String(), "is no partner's key here") {
		t.Error("the log does not say why")
	}
}

// Where the platform's servers may not create keys, an operator does.
func TestAnOperatorMakesAPartnersKey(t *testing.T) {
	st := newStack(t)
	ctx := t.Context()
	k, err := st.svc.CreatePartnerKey(ctx, st.kms, tenantB, "a new partner", "ops:ana")
	if err != nil || k.TenantID != tenantB || k.Status != payments.KeyInUse || !strings.Contains(k.KeyID, tenantB) {
		t.Fatalf("made: %+v, %v", k, err)
	}
	if _, err := st.svc.CreatePartnerKey(ctx, st.kms, tenantB, "again", "ops:ana"); !errors.Is(err, payments.ErrConflict) {
		t.Fatalf("made twice: %v", err)
	}
	sealed, err := st.vault.SealSecret(ctx, tenantB, "s", "x")
	if err != nil || !strings.HasPrefix(sealed, "sealed.v1."+k.KeyID+".") {
		t.Fatalf("sealed under another key: %s, %v", sealed, err)
	}
}

// A merchant is closed for good: nothing it has may be left behind, nor anything still under way
// that brings or takes money.
func TestClosingAMerchant(t *testing.T) {
	st := newStack(t)
	ctx := t.Context()
	shop, _, _ := st.tiered(cnpj("717171710001"), "A")
	neighbour, _, terminal := st.tiered(cnpj("717171710002"), "A")
	sale := st.sale(neighbour, terminal, 30_00)
	closes := func() error {
		_, err := st.svc.SetMerchantStatus(ctx, tenant, shop, payments.MerchantClosed, "the owner retires", "ops:ana")
		return err
	}
	// Each of these is first the shop's and then the neighbour's, whose own affairs are in nobody's way.
	backoffice, err := os.ReadFile("../backoffice/static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	const at = `now() + interval '1 hour'`
	for _, c := range []struct{ says, table, columns, values string }{
		{"shares of PETR4: 100", "positions", "ticker, quantity, cost", "'PETR4', 100, 3500"},
		{"payments under way: 1", "payment_intents", "id, status, amount, currency, channel, capture_method", "'pi_x', 'requires_action', 100, 'BRL', 'pix', 'automatic'"},
		{"payments under way: 1", "payment_intents", "id, status, amount, currency, channel, capture_method", "'pi_x2', 'processing', 100, 'BRL', 'card_present', 'automatic'"},
		{"crypto received and not settled: 1", "crypto_charges", "payment_intent_id, exchange, asset, network, address, units, price, status, expires_at", "'" + sale + "', 'simex', 'USDT', 'tron', 'T', 1, '5', 'held', " + at},
		{"payouts under way: 1", "payouts", "id, quote_id, amount, status", "'po_x', 'pq_x', 100, 'processing'"},
		{"conversions under way: 1", "conversions", "id, kind, venue, side, asset, asset_units, brl_units, price, status, expires_at", "'conv_x', 'crypto', 'simex', 'buy', 'USDT', 1, 1, '5', 'processing', " + at},
		{"crypto withdrawals and payments abroad under way: 1", "asset_transfers", "id, kind, venue, asset, units, destination, status", "'at_x', 'crypto', 'simex', 'USDT', 1, '{}', 'processing'"},
		{"orders at B3 not settled: 1", "investment_orders", "id, broker, ticker, side, quantity, status, trade_date, settles_on", "'io_x', 'simbroker', 'PETR4', 'sell', 1, 'executed', now(), now()"},
		{"open disputes: 1", "disputes", "id, payment_intent_id, scheme, network_case_id, reason_code, category, amount, currency, status, evidence_due_at", "'dp_x', '" + sale + "', 'visa', 'X', '13.1', 'fraud', 1, 'BRL', 'represented', " + at},
	} {
		if c.table == "payouts" {
			st.exec(`INSERT INTO payout_quotes (id, tenant_id, merchant_id, amount, fee_total, detail, destination, expires_at) VALUES ('pq_x', $1, $2, 100, 0, '{}', '{}', now())`, tenant, shop)
		}
		st.exec(`INSERT INTO `+c.table+` (tenant_id, merchant_id, `+c.columns+`) VALUES ($1, $2, `+c.values+`)`, tenant, shop)
		err := closes()
		says(t, err, "the merchant still has "+c.says)
		if what, _, _ := strings.Cut(c.says, ":"); !strings.HasPrefix(what, "shares of ") && !strings.Contains(string(backoffice), "'"+what+"': '") {
			t.Errorf("the back-office has no words for %q", what)
		}
		if strings.Contains(err.Error(), ";") {
			t.Fatalf("more than that: %v", err)
		}
		st.exec(`UPDATE `+c.table+` SET merchant_id = $2 WHERE merchant_id = $1`, shop, neighbour)
	}
	// What goes back to a customer hangs on the sale.
	st.exec(`INSERT INTO payment_intents (tenant_id, merchant_id, id, status, amount, currency, channel, capture_method) VALUES ($1, $2, 'pi_y', 'captured', 100, 'BRL', 'pix', 'automatic')`, tenant, shop)
	st.exec(`INSERT INTO refunds (tenant_id, id, payment_intent_id, amount, status, method) VALUES ($1, 're_x', 'pi_y', 100, 'pending', 'pix_return')`, tenant)
	says(t, closes(), "the merchant still has refunds under way: 1")
	st.exec(`UPDATE payment_intents SET merchant_id = $1 WHERE id = 'pi_y'`, neighbour)
	st.exec(`INSERT INTO payment_intents (tenant_id, merchant_id, id, status, amount, currency, channel, capture_method) VALUES ($1, $2, 'pi_z', 'captured', 100, 'BRL', 'pix', 'automatic')`, tenant, shop)
	st.exec(`INSERT INTO pix_returns (tenant_id, id, payment_intent_id, end_to_end_id, devolucao_id, amount, cause, status) VALUES ($1, 'pxr_x', 'pi_z', 'E1', 'd', 100, 'canceled', 'pending')`, tenant)
	says(t, closes(), "the merchant still has Pix on their way back: 1")
	st.exec(`UPDATE payment_intents SET merchant_id = $1 WHERE id = 'pi_z'`, neighbour)
	// Money, in whatever it is held.
	held := ledger.MerchantHolding(shop, "USDT")
	st.exec(`INSERT INTO ledger_accounts (tenant_id, account_id, code, currency, normal_side) VALUES ($1, $2, 'liability.merchant_holding', 'USDT', 'credit')`, tenant, held)
	for _, account := range []string{held, ledger.MerchantWallet(shop), ledger.MerchantPayable(shop), ledger.MerchantReserve(shop)} {
		st.exec(`INSERT INTO balances (tenant_id, account_id, balance) VALUES ($1, $2, 7) ON CONFLICT (tenant_id, account_id, shard) DO UPDATE SET balance = 7`, tenant, account)
		says(t, closes(), "the merchant still has in the account "+account+": 7")
		st.exec(`UPDATE balances SET balance = 0 WHERE account_id = $1`, account)
	}
	// What it owes stays on the books, for operations to write off.
	st.exec(`UPDATE balances SET balance = 7 WHERE account_id = $1`, ledger.MerchantRecoverable(shop))
	if err := closes(); err != nil {
		t.Fatal(err)
	}
}

// A refund needs the card's number. When it is gone, with time or with the partner's key, the refund
// ends and the merchant has its money back; and a vault that does not answer is not the card's fault.
func TestWithoutTheCardsNumber(t *testing.T) {
	st := newStack(t)
	shop, account, terminal := st.tiered(cnpj("727272720001"), "A")
	first, second := st.sale(shop, terminal, 50_00), st.sale(shop, terminal, 60_00)
	had := st.wallet(account)
	fails := func(sale string) {
		t.Helper()
		if _, p := st.call("POST", "/v1/refunds", map[string]any{"payment_intent_id": sale}, 422); p["code"] != "refund_failed" {
			t.Fatalf("refund without the number: %v", p)
		}
		if has := st.wallet(account); has != had {
			t.Fatalf("the merchant has %d, had %d", has, had)
		}
	}
	st.exec(`UPDATE partner_keys SET requested_by = 'a', requested_at = now(), reason = 'r', destroyed_by = 'b', destroyed_at = now(), recoverable_until = now()`)
	fails(first)
	_, pi := st.call("POST", "/v1/payment-intents", map[string]any{"merchant_id": shop, "amount": 20_00, "channel": "card_present"}, 201)
	asked := st.asked()
	st.tapWithSTAN(str(pi["id"]), terminal, "5555555555554444", "A0000000041010", "credit", "000777", 500)
	if p := st.intent(str(pi["id"])); p["status"] != "failed" || p["latest_attempt"].(map[string]any)["decline_code"] != "processing_error" || st.asked() != asked {
		t.Fatalf("a sale the vault could not keep: %v", p)
	}
	st.exec(`UPDATE partner_keys SET requested_by = NULL, requested_at = NULL, reason = NULL, destroyed_by = NULL, destroyed_at = NULL, recoverable_until = NULL`)
	st.exec(`DELETE FROM card_vault`)
	fails(second)
	st.verifyLedger("no card numbers")
}
