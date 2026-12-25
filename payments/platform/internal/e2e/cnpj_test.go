package e2e

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/internal/registrar"
)

// Companies opened since July 2026 have letters in their CNPJ. The number goes whole to everybody
// who reads it: the receipt, the registrar, the bank, a crypto payment's other provider and the
// Receita Federal.
func TestCompanyNumbersWithLetters(t *testing.T) {
	reg := registrar.NewMemory()
	st := newStack(t, func(d *payments.Deps) { d.Registrar = reg }, func(c *payments.Config) {
		c.RiskMode = payments.RiskShadow
		c.PlatformDocument, c.ReportingName, c.ReportingURL = "22222222000191", "goonersPAY Teste", "https://goonerspay.example"
	})
	ctx := context.Background()
	const document = "12ABC34501DE35"
	for _, wrong := range []string{"12abc34501de35", "12.ABC.345/01DE-35", "12ABC34501DE36", "12ABC34501DE3A"} {
		st.call("POST", "/v1/merchants", map[string]any{"legal": map[string]any{"document": map[string]any{"type": "cnpj", "number": wrong}, "legal_name": "Alfa", "mcc": "5812"}}, 422)
	}
	merchant, account, terminal := st.tiered(document, "A")

	// The customer's receipt and the receivables.
	pi, _ := st.settled(merchant, terminal, 50_000)
	_, receipt := st.call("GET", "/v1/payment-intents/"+pi+"/receipt", nil, 200)
	var content struct {
		Merchant struct {
			CNPJ string `json:"cnpj"`
		} `json:"merchant"`
	}
	if err := json.Unmarshal([]byte(str(receipt["receipt"].(map[string]any)["content"])), &content); err != nil || content.Merchant.CNPJ != "12.ABC.345/01DE-35" {
		t.Fatalf("the receipt's CNPJ: %+v %v", content, err)
	}
	var day time.Time
	if err := st.pool.QueryRow(ctx, `SELECT settles_on FROM receivables WHERE payment_intent_id = $1`, pi).Scan(&day); err != nil {
		t.Fatal(err)
	}
	unit := registrar.UnitKey{Document: document, Arrangement: "VCC", SettlesOn: day.Format("2006-01-02")}
	if av, err := reg.Availability(ctx, []registrar.UnitKey{unit}); err != nil || av[unit].Total == 0 {
		t.Fatalf("the registrar's unit: %+v %v", av, err)
	}

	// A payout to the CNPJ as people type it: the bank gets it as the DICT holds it.
	_, q := st.call("POST", "/v1/payouts/quotes", map[string]any{"account_id": account, "amount": 1_000, "destination": map[string]any{"type": "pix", "key_type": "cnpj", "key": "12.abc.345/01de-35"}}, 201)
	_, p := st.call("POST", "/v1/payouts", map[string]any{"quote_id": q["id"]}, 201)
	var key string
	if err := st.pool.QueryRow(ctx, `SELECT q.destination ->> 'key' FROM payouts p JOIN payout_quotes q ON q.id = p.quote_id WHERE p.id = $1`, p["id"]).Scan(&key); err != nil || key != document {
		t.Fatalf("the payout's key: %q %v", key, err)
	}

	// Crypto: the customer's company and the merchant itself in the travel rule's data, and in the
	// month's report, whose layout still types a CNPJ as digits.
	crypto, _ := charge(t, st, merchant, 70_00, map[string]any{"type": "legal", "name": "Beta Ltda", "document": "00.000.000/e08g-12", "country": "BR"})
	st.call("POST", "/v1/sandbox/crypto/payments/"+crypto, nil, 200)
	var sent string
	if err := st.pool.QueryRow(ctx, `SELECT id FROM travel_rule_messages WHERE merchant_id = $1`, merchant).Scan(&sent); err != nil {
		t.Fatal(err)
	}
	_, msg := st.callAs(st.complianceKey(), "GET", "/v1/travel-rule/messages/"+sent, nil, 200)
	parties, _ := json.Marshal(msg["ivms101"])
	for _, want := range []string{`"nationalIdentifier":"00000000E08G12"`, `"nationalIdentifier":"` + document + `"`} {
		if !strings.Contains(string(parties), want) {
			t.Errorf("the travel rule's data lack %s: %s", want, parties)
		}
	}
	rep, err := st.svc.BuildDeCripto(ctx, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if s := string(rep.Content); !strings.Contains(s, "|2|BR|"+document+"||Loja "+document+"|") || len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], document) {
		t.Fatalf("the crypto report: %v\n%s", rep.Warnings, s)
	}
}
