package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/monolito123/Gooners/payments/platform/internal/api"
	"github.com/monolito123/Gooners/payments/platform/internal/exchange"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/internal/registrar"
)

// partner is the same platform, used by another partner.
func (st *stack) partner(id string) *stack {
	st.t.Helper()
	if err := st.svc.BootstrapTenant(context.Background(), id, 0); err != nil {
		st.t.Fatal(err)
	}
	key, err := api.NewAPIKey(context.Background(), st.pool, id, "partner", []string{"*"}, false)
	if err != nil {
		st.t.Fatal(err)
	}
	other := *st
	other.key, other.compKey = key, ""
	return &other
}

// The database shows a partner's request only that partner's rows (internal/db's tests). What is
// one thing for all partners still takes all of them into account.
func TestWhatPartnersShare(t *testing.T) {
	reg := registrar.NewMemory()
	var venue *exchange.Memory
	st := newStack(t, func(d *payments.Deps) { d.Registrar = reg; venue = d.Exchanges.Venues[0].(*exchange.Memory) })
	other, ctx := st.partner(tenantB), t.Context()

	// The registrar has one unit for a company, whoever acquired its sales.
	company := cnpj("505050500001")
	theirs, _, theirTerminal := other.tiered(company, "A")
	ours, _, ourTerminal := st.tiered(company, "A")
	sales := []string{other.sale(theirs, theirTerminal, 100_00), st.sale(ours, ourTerminal, 200_00)}
	var both, registered int64
	if err := st.pool.QueryRow(ctx, `SELECT sum(amount) FROM receivables WHERE payment_intent_id = ANY($1)`, sales).Scan(&both); err != nil {
		t.Fatal(err)
	}
	for _, total := range reg.Totals() {
		registered += total
	}
	if registered != both || len(reg.Totals()) != 1 {
		t.Errorf("the registrar knows %d of the company's %d centavos: %v", registered, both, reg.Totals())
	}

	// That card at five shops within the hour, one of them the other partner's.
	var last string
	for i := range 3 {
		m, _, term := other.tiered(cnpj(fmt.Sprintf("51515151%04d", i+1)), "A")
		last = other.sale(m, term, 10_00)
	}
	var signals []string
	if err := st.pool.QueryRow(ctx, `SELECT server_signals FROM risk_assessments WHERE payment_intent_id = $1`, last).Scan(&signals); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(signals, "card_multi_merchant") {
		t.Errorf("a card used at five shops of two partners: signals %v", signals)
	}

	// A certificate is one terminal's.
	cert := strings.Repeat("ab", 32)
	other.call("POST", "/v1/terminals", map[string]any{"merchant_id": theirs, "certificate_sha256": cert}, 201)
	if _, p := st.call("POST", "/v1/terminals", map[string]any{"merchant_id": ours, "certificate_sha256": cert}, 409); p["code"] != "conflict" {
		t.Errorf("the other partner's certificate: %v", p)
	}

	// The last digits of a crypto amount tell payments to the same address apart. All of them were
	// just used by the other partner, for quotes that ended: their coins may still come.
	const price = 50_00
	quoted, next := charge(t, other, theirs, price, nil)
	tail := num(next["amount_units"])
	st.exec(`INSERT INTO payment_intents SELECT (jsonb_populate_record(p, jsonb_build_object('id', p.id || '_' || g))).* FROM payment_intents p, generate_series(1, 200) g WHERE p.id = $1`, quoted)
	st.exec(`INSERT INTO crypto_charges SELECT (jsonb_populate_record(c, jsonb_build_object('payment_intent_id', c.payment_intent_id || '_' || g, 'units', $2::bigint - 100 + g, 'status', 'expired'))).*
		FROM crypto_charges c, generate_series(1, 200) g WHERE c.payment_intent_id = $1 AND g <> 100`, quoted, tail)
	_, pi := st.call("POST", "/v1/payment-intents", map[string]any{"merchant_id": ours, "amount": price, "channel": "crypto"}, 201)
	pay := map[string]any{"payment_method_type": "crypto", "asset": "USDT", "network": "tron"}
	if _, p := st.call("POST", "/v1/payment-intents/"+str(pi["id"])+"/confirm", pay, 503); !strings.Contains(str(p["detail"]), "too many payments of this amount") {
		t.Errorf("every amount is taken: %v", p)
	}
	st.exec(`UPDATE crypto_charges SET expires_at = expires_at - interval '2 days' WHERE status = 'expired'`)
	st.call("POST", "/v1/payment-intents/"+str(pi["id"])+"/confirm", pay, 200)

	// Coins that come late from a listed address are held for the partner's compliance officer. Once
	// they are released, they wait for the platform's operations.
	late, action := charge(t, st, ours, 60_00, nil)
	st.call("POST", "/v1/payment-intents/"+late+"/cancel", nil, 200)
	venue.SimulateDepositFrom("TSanctionedTestAddressForSandbox12", "USDT", "tron", str(action["address"]), str(action["memo"]), num(action["amount_units"]))
	if _, err := st.svc.PollCryptoDeposits(ctx); err != nil {
		t.Fatal(err)
	}
	cases := openCases(t, st)
	if len(cases) != 1 || cases[0]["payment_intent_id"] != late || len(openCases(t, other)) != 0 {
		t.Fatalf("cases: %v", cases)
	}
	st.callAs(st.complianceKey(), "POST", "/v1/compliance/cases/"+str(cases[0]["id"])+"/decision", map[string]any{"action": "release", "note": "a namesake"}, 200)
	waiting, err := st.svc.OpenExceptions(ctx, payments.PlatformTenant)
	if err != nil || len(waiting) != 1 || waiting[0]["kind"] != "unapplied_crypto_deposit" {
		t.Errorf("released coins without a payment: %v %v", waiting, err)
	}
	st.verifyLedger("both partners")
}
