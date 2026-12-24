package e2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/internal/receipts"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// reader is a person's Nostr app, looking at one relay.
type reader struct {
	st   *stack
	key  nostr.Keys
	npub string
	url  string
	seen map[string]bool
}

func (st *stack) reader(url string) *reader {
	k, _ := nostr.GenerateKeys()
	npub, _ := nostr.EncodeNpub(k.PubHex)
	return &reader{st: st, key: k, npub: npub, url: url, seen: map[string]bool{}}
}

// gets checks which messages came since the last look: each is an event's type and ID, or nothing
// for a message about the messages, and what it says. What they show from outside must be neither
// who wrote them nor when.
func (r *reader) gets(want ...[2]string) {
	t := r.st.t
	t.Helper()
	r.st.sendNostr()
	var got [][2]string
	now := time.Now().Unix()
	for _, w := range read(t, r.url, &r.key, map[string]any{"kinds": []int{1059}, "#p": []string{r.key.PubHex}}) {
		if r.seen[w.ID] {
			continue
		}
		r.seen[w.ID] = true
		msg, seal, err := nostr.UnwrapMessage(w, r.key)
		if err != nil || msg.Kind != 14 || msg.PubKey != r.st.inboxKey.PubHex || msg.Tag("p")[1] != r.key.PubHex || now-msg.CreatedAt > 60 {
			t.Fatalf("not a private message (NIP-17): %v %+v", err, msg)
		}
		if w.PubKey == msg.PubKey || len(w.Tags) != 1 || w.CreatedAt == msg.CreatedAt && seal.CreatedAt == msg.CreatedAt {
			t.Fatalf("the wrap gives the message away: %+v", w)
		}
		for _, at := range []int64{w.CreatedAt, seal.CreatedAt} {
			if at > now || now-at > 48*3600+60 {
				t.Fatalf("dated %s back", time.Duration(now-at)*time.Second)
			}
		}
		about := ""
		if tag := msg.Tag("event"); tag != nil {
			about = strings.Join(tag[1:], " ")
		}
		got = append(got, [2]string{about, strings.ReplaceAll(msg.Content, "\u00a0", " ")})
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("no message %q", w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d messages, %d expected", len(got), len(want))
	}
	if t.Failed() {
		t.Fatalf("got %q", got)
	}
}

const everything = "Loja: os avisos da loja chegam nesta conta a partir de agora, sobre links pagos, Pix devolvidos, estornos que não deram certo, saques, contestações, extratos, envios, dinheiro do exterior, cadastro e segurança. Ninguém lê o que for respondido aqui."

// A merchant hears in plain sentences what happens to its money and its registration, at the Nostr
// address its partner set for it, and from nobody but the platform.
func TestMessagesToTheMerchant(t *testing.T) {
	ctx := context.Background()
	st := newStack(t)
	merchant, account, terminal := st.tiered(cnpj("112223330001"), "A")
	path := "/v1/merchants/" + merchant + "/nostr-notices"
	owner := st.reader(st.relayURL)

	_, set := st.call("PUT", path, map[string]any{"npub": owner.npub}, 200)
	sender, _ := nostr.EncodeNpub(st.inboxKey.PubHex)
	if events := set["events"].([]any); set["npub"] != owner.npub || set["from"] != sender || len(set["relays"].([]any)) != 0 || len(events) != 26 || slices.Contains(events, any("payment_intent.captured")) {
		t.Fatalf("the settings: %v", set)
	}
	owner.gets([2]string{"", everything})
	// Its app shows who is writing.
	who := read(t, st.relayURL, nil, map[string]any{"kinds": []int{0}})
	var profile map[string]any
	if len(who) != 1 || who[0].PubKey != st.inboxKey.PubHex || who[0].Verify() != nil || json.Unmarshal([]byte(who[0].Content), &profile) != nil || profile["name"] != "goonersPAY" || profile["bot"] != true {
		t.Fatalf("the sender's profile: %+v", who)
	}
	st.call("PUT", path, map[string]any{"npub": owner.npub}, 200)
	owner.gets() // the same settings again are no news

	sale, _ := st.settled(merchant, terminal, 90_000)
	pay := func(key string, amount int64) string {
		_, q := st.call("POST", "/v1/payouts/quotes", map[string]any{"account_id": account, "amount": amount, "destination": map[string]any{"type": "pix", "key_type": "email", "key": key}}, 201)
		_, p := st.call("POST", "/v1/payouts", map[string]any{"quote_id": q["id"]}, 201)
		return str(p["id"])
	}
	paid, failed := pay("loja@example.com", 12_345), pay("fail@example.com", 1_000)
	rrn, code := st.authOf(sale)
	due := time.Date(2030, 1, 5, 2, 59, 0, 0, time.UTC)
	notice := payments.DisputeNotice{Event: payments.NoticeOpened, Scheme: "visa", NetworkCaseID: "CASE-1", ReasonCode: "10.4", Category: "fraud", Amount: 5_000, RRN: rrn, AuthCode: code, EvidenceDueAt: due, Source: "test"}
	d, err := st.svc.ApplyDisputeNotice(ctx, tenant, notice)
	if err != nil {
		t.Fatal(err)
	}
	// A stop before the warning of the deadline is written loses nothing: the next pass warns.
	resume := st.interruptions("INSERT", "nostr_events", "WHEN (NEW.kind = 14)")
	if _, err := st.svc.SweepDisputes(ctx, due.Add(-time.Hour)); err == nil {
		t.Fatal("the warning went through an interruption")
	}
	resume()
	if _, err := st.svc.SweepDisputes(ctx, due.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	st.call("POST", "/v1/disputes/"+d.ID+"/evidence", map[string]any{"explanation": "a venda foi com chip", "submit": true}, 200)
	if _, err := st.svc.ApplyDisputeNotice(ctx, tenant, payments.DisputeNotice{Event: payments.NoticeWon, Scheme: "visa", NetworkCaseID: "CASE-1", Source: "test"}); err != nil {
		t.Fatal(err)
	}
	owner.gets(
		[2]string{"payout.paid " + paid, "Loja: o saque de R$ 123,45 caiu na conta."},
		[2]string{"payout.failed " + failed, "Loja: o saque de R$ 10,00 não deu certo, e o valor voltou para o seu saldo."},
		[2]string{"dispute.opened " + d.ID, "Loja: um cliente contestou uma venda de R$ 50,00 no cartão. O valor saiu do seu saldo até a decisão: mande a sua defesa até 04/01/2030 às 23:59."},
		[2]string{"dispute.evidence_due_soon " + d.ID, "Loja: último aviso: o prazo para defender a venda contestada de R$ 50,00 termina em 04/01/2030 às 23:59. Sem defesa, o valor fica com o cliente."},
		[2]string{"dispute.won " + d.ID, "Loja: a contestação de R$ 50,00 terminou a seu favor, e o valor voltou para o seu saldo."})

	// An operator's command holds no key and knows no relay: what it does is told all the same.
	command := payments.New(payments.Config{}, payments.Deps{Pool: st.pool, Ledger: ledger.New(st.pool, nil)})
	if _, err := command.SetMerchantStatus(ctx, tenant, merchant, payments.MerchantRestricted, "fraud review", "ops:ana"); err != nil {
		t.Fatal(err)
	}
	if _, err := command.SetMerchantStatus(ctx, tenant, merchant, payments.MerchantActive, "cleared", "ops:ana"); err != nil {
		t.Fatal(err)
	}
	owner.gets(
		[2]string{"merchant.status_changed " + merchant, "Loja: as vendas e os saques da loja estão suspensos, e o saldo continua guardado. O seu atendimento explica o motivo."},
		[2]string{"merchant.status_changed " + merchant, "Loja: a loja voltou a vender e a sacar normalmente."})

	// Only what was asked for, each sale included; at a relay of the owner's that takes messages
	// only from who says who it is.
	guarded := newRelay(t)
	guarded.WritersLogin = true
	phone := st.reader(guarded.url)
	_, set = st.call("PUT", path, map[string]any{"npub": phone.npub, "relays": []string{guarded.url, guarded.url}, "events": []string{"payout.failed", "payment_intent.captured"}}, 200)
	if relays := set["relays"].([]any); len(relays) != 1 {
		t.Fatalf("relays: %v", relays)
	}
	owner.gets([2]string{"", "Loja: os avisos da loja vão para outra conta a partir de agora. Se não foi você, avise o seu atendimento já."})
	phone.gets([2]string{"", "Loja: os avisos da loja chegam nesta conta a partir de agora, sobre vendas e saques. Ninguém lê o que for respondido aqui."})
	if who := read(t, guarded.url, nil, map[string]any{"kinds": []int{0}}); len(who) != 1 {
		t.Fatalf("the owner's relay knows %d profiles of the sender", len(who))
	}
	card := st.sale(merchant, terminal, 12_990)
	pay("loja@example.com", 1_000)
	pix, _ := st.paidPix(map[string]any{"merchant_id": merchant, "amount": 2_390})
	phone.gets(
		[2]string{"payment_intent.captured " + card, "Loja: venda de R$ 129,90 aprovada no cartão."},
		[2]string{"payment_intent.captured " + pix, "Loja: Pix de R$ 23,90 recebido."})
	owner.gets()

	_, m := st.call("GET", "/v1/merchants/"+merchant, nil, 200)
	if n := m["nostr_notices"].(map[string]any); n["npub"] != phone.npub || len(n["events"].([]any)) != 2 {
		t.Fatalf("on the merchant: %v", n)
	}
	st.call("DELETE", path, nil, 204)
	phone.gets([2]string{"", "Loja: os avisos da loja não chegam mais nesta conta. Se não foi você, avise o seu atendimento já."})
	st.call("DELETE", path, nil, 204)
	st.sale(merchant, terminal, 5_000)
	phone.gets()
	if _, m = st.call("GET", "/v1/merchants/"+merchant, nil, 200); m["nostr_notices"] != nil {
		t.Fatalf("still on the merchant: %v", m["nostr_notices"])
	}
	var audited int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM ops_audit WHERE action = 'merchant.nostr_notices' AND target = $1`, merchant).Scan(&audited); err != nil || audited != 3 {
		t.Fatalf("%d changes audited: %v", audited, err)
	}

	for _, bad := range []map[string]any{
		{"npub": "npub1nobody"},
		{"npub": sender},
		{"npub": owner.npub, "relays": []string{"https://relay.example"}},
		{"npub": owner.npub, "relays": []string{"wss://user:pass@relay.example"}},
		{"npub": owner.npub, "relays": []string{"wss://1.example", "wss://2.example", "wss://3.example", "wss://4.example", "wss://5.example", "wss://6.example"}},
		{"npub": owner.npub, "events": []string{"risk.review_opened"}},
	} {
		if _, p := st.call("PUT", path, bad, 422); p["code"] != "invalid_request" {
			t.Fatalf("%v: %v", bad, p)
		}
	}
	st.call("PUT", "/v1/merchants/mer_01JBK5HZ3D2F1G0H9J8K7M6N5P/nostr-notices", map[string]any{"npub": owner.npub}, 404)
	owner.gets()
}

// Without its own key for it, the platform writes to nobody and says so.
func TestNoInboxKey(t *testing.T) {
	st := newStack(t, func(d *payments.Deps) { d.Inbox = nil; d.Publisher = &receipts.Publisher{Relays: d.Publisher.Relays} })
	merchant, _, _ := st.tiered(cnpj("112223330001"), "A")
	if _, p := st.call("PUT", "/v1/merchants/"+merchant+"/nostr-notices", map[string]any{"npub": st.reader("").npub}, 503); p["code"] != "not_configured" {
		t.Fatalf("%v", p)
	}
}
