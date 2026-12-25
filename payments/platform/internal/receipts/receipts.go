// Package receipts signs the payment receipts of docs/03-nostr-layer.md §3 and what later
// changes them, and publishes events to Nostr relays.
package receipts

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// The platform's kinds for receipts, and for money of a sale that went back, or came back
// (provisional, docs/03 §2.1).
const (
	KindReceipt    = 7711
	KindAdjustment = 7712
)

// ClaimKept is how long relays keep a customer's copy (NIP-40 expiration).
const ClaimKept = 90 * 24 * time.Hour

// Receipt is the data shown on a payment voucher. It never contains a PAN.
type Receipt struct {
	PaymentIntentID string
	MerchantID      string
	MerchantName    string
	MerchantCNPJ    string
	MerchantAddress string
	MerchantNIP05   string
	MerchantRootPub string // hex
	Amount          int64
	Currency        string
	Method          map[string]any // type, brand, funding, last4, application_label, aid, entry_mode, cvm, end_to_end_id
	Authorization   map[string]any // code, rrn, stan, terminal_id, approved_at
	Installments    int
	InstallmentType string // none, merchant, issuer
	SettlementDate  string // YYYY-MM-DD
	JournalEventID  string // device-signed journal entry for the same tap, if any
	RelayURL        string
	CreatedAt       time.Time
	PaidAt          time.Time // when the sale was paid, for a receipt signed much later
}

var forbidden = []string{"pan", "number", "track2", "cvc", "cvv", "pin"}

// Build returns the unsigned kind 7711 event with canonical JSON content.
func Build(r Receipt) (*nostr.Event, error) {
	for _, k := range forbidden {
		if _, bad := r.Method[k]; bad {
			return nil, fmt.Errorf("receipts: field %q must never appear on a receipt", k)
		}
	}
	if r.PaymentIntentID == "" || r.MerchantID == "" || r.Amount <= 0 {
		return nil, errors.New("receipts: payment intent, merchant and amount are required")
	}
	inst := r.InstallmentType
	if inst == "" {
		inst = "none"
	}
	count := r.Installments
	if count < 1 {
		count = 1
	}
	merchant := map[string]any{"id": r.MerchantID, "name": r.MerchantName}
	for k, v := range map[string]string{"cnpj": r.MerchantCNPJ, "address": r.MerchantAddress, "nip05": r.MerchantNIP05} {
		if v != "" {
			merchant[k] = v
		}
	}
	content := map[string]any{
		"v":                 1,
		"receipt_id":        "rcpt_" + trimPrefix(r.PaymentIntentID),
		"payment_intent_id": r.PaymentIntentID,
		"merchant":          merchant,
		"amount":            map[string]any{"value": r.Amount, "currency": r.Currency, "exponent": 2},
		"method":            r.Method,
		"installments":      map[string]any{"count": count, "type": inst},
		"settlement_date":   r.SettlementDate,
		"fiscal_note":       "Comprovante de pagamento. Não é documento fiscal.",
	}
	if r.Authorization != nil {
		content["authorization"] = r.Authorization
	}
	if !r.PaidAt.IsZero() {
		content["paid_at"] = stamp(r.PaidAt)
	}
	tags := merchantTag(r.MerchantRootPub)
	if r.JournalEventID != "" {
		tags = append(tags, []string{"e", r.JournalEventID, r.RelayURL, "journal"})
	}
	return event(KindReceipt, r.CreatedAt, tags, content)
}

// An Adjustment is money of a sale that went back to its customer, or came back from them, after
// its receipt.
type Adjustment struct {
	ID              string // adj_…: two alike in the same second are still two
	Type            string // refund, reversal, med_return, chargeback, chargeback_reversed
	RefundID        string // of a refund
	PaymentIntentID string
	ReceiptEventID  string
	MerchantRootPub string // hex
	Amount          int64
	Currency        string
	Reason          string
	ProcessedAt     time.Time // when the money moved
	RelayURL        string
	CreatedAt       time.Time
}

// BuildAdjustment returns the unsigned kind 7712 event. The customer gets the same event as the
// merchant, so a suspicion of fraud is not a reason it gives.
func BuildAdjustment(a Adjustment) (*nostr.Event, error) {
	if a.ID == "" || a.PaymentIntentID == "" || a.ReceiptEventID == "" || a.Type == "" || a.Amount <= 0 {
		return nil, errors.New("receipts: id, type, payment intent, receipt and amount are required")
	}
	content := map[string]any{
		"v":                 1,
		"adjustment_id":     a.ID,
		"type":              a.Type,
		"payment_intent_id": a.PaymentIntentID,
		"amount":            map[string]any{"value": a.Amount, "currency": a.Currency, "exponent": 2},
		"processed_at":      stamp(a.ProcessedAt),
	}
	if a.RefundID != "" {
		content["refund_id"] = a.RefundID
	}
	if a.Reason != "" && a.Reason != "fraudulent" {
		content["reason"] = a.Reason
	}
	return event(KindAdjustment, a.CreatedAt, append(merchantTag(a.MerchantRootPub), []string{"e", a.ReceiptEventID, a.RelayURL, "receipt"}), content)
}

func event(kind int, at time.Time, tags [][]string, content map[string]any) (*nostr.Event, error) {
	body, err := nostr.CanonicalJSON(content)
	if err != nil {
		return nil, err
	}
	if at.IsZero() {
		at = time.Now()
	}
	return &nostr.Event{CreatedAt: at.Unix(), Kind: kind, Tags: tags, Content: body}, nil
}

// merchantTag names the merchant's root key; one without a root key has no tag.
func merchantTag(rootPub string) [][]string {
	if rootPub == "" {
		return [][]string{}
	}
	return [][]string{{"merchant", rootPub}}
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func trimPrefix(id string) string {
	for i := 0; i < len(id); i++ {
		if id[i] == '_' {
			return id[i+1:]
		}
	}
	return id
}

// Issued is a signed receipt and the one-time claim key its customer opens it with.
type Issued struct {
	Receipt  *nostr.Event
	ClaimKey string // public key, hex
	ClaimURL string // https://r.example/c#k=<claim secret>; the fragment never reaches a server
}

// Issuer signs receipts. In production the Author is the attested enclave signer.
type Issuer struct {
	Author    nostr.Author
	ClaimBase string // e.g. https://r.goonerspay.example/c
}

// Issue signs r and makes a claim key for it.
func (is *Issuer) Issue(r Receipt) (Issued, error) {
	ev, err := Build(r)
	if err != nil {
		return Issued{}, err
	}
	if err := is.Author.SignEvent(ev, nil); err != nil {
		return Issued{}, err
	}
	claim, err := nostr.GenerateKeys()
	if err != nil {
		return Issued{}, err
	}
	return Issued{Receipt: ev, ClaimKey: claim.PubHex, ClaimURL: is.ClaimBase + "#k=" + claim.SecretHex()}, nil
}

// ClaimKey returns the public key of the claim URL of an issued receipt.
func ClaimKey(claimURL string) (string, error) {
	_, secret, _ := strings.Cut(claimURL, "#k=")
	k, err := nostr.KeysFromHex(secret)
	return k.PubHex, err
}

// Publisher sends events to relays and waits for NIP-01 OK acknowledgements.
type Publisher struct {
	Relays  []string
	MinAcks int // relays that must accept an event (default 2, or all if fewer)
	Timeout time.Duration
	Client  *http.Client // nil is the default one
	// Login says who is writing to a relay that asks (NIP-42); with nil, such a relay takes nothing.
	Login nostr.Author
}

// Publish sends the events to every relay and says of each whether enough relays took it: nil, or
// why not. An event a relay refuses does not keep the others from arriving. It returns as soon
// as every event has its acknowledgements; a slower relay is still sent them all.
func (p *Publisher) Publish(ctx context.Context, events ...*nostr.Event) []error {
	need := min(cmp.Or(p.MinAcks, 2), len(p.Relays))
	type answer struct {
		event int // through: the relay has answered all it will
		err   error
	}
	answers := make(chan answer, len(p.Relays)*(len(events)+1)) // so nobody waits to answer late
	for _, url := range p.Relays {
		go func() {
			c, cancel := context.WithTimeout(context.WithoutCancel(ctx), cmp.Or(p.Timeout, 5*time.Second))
			defer cancel()
			if err := p.send(c, url, events, func(event int, err error) { answers <- answer{event, err} }); err != nil {
				answers <- answer{through, fmt.Errorf("%s: %w", url, err)}
			}
		}()
	}
	acks, why := make([]int, len(events)), make([]error, len(events))
	var broken error
	for open, missing := len(p.Relays), len(events); open > 0 && missing > 0; {
		select {
		case <-ctx.Done():
			broken, open = ctx.Err(), 0
		case a := <-answers:
			switch {
			case a.event == through:
				open--
				broken = cmp.Or(a.err, broken)
			case a.err != nil:
				why[a.event] = a.err
			default:
				if acks[a.event]++; acks[a.event] == need {
					missing--
				}
			}
		}
	}
	out := make([]error, len(events))
	for i := range events {
		if len(p.Relays) == 0 || acks[i] < need {
			out[i] = fmt.Errorf("%d of %d relays took it: %w", acks[i], need, cmp.Or(why[i], broken, errors.New("no relay")))
		}
	}
	return out
}

const through = -1

// send publishes the events to one relay and reports its answer to each, and then that it is
// through; the error is of a connection that ended before. A relay that asks who is writing is
// told once, and sent again what it refused until then.
func (p *Publisher) send(ctx context.Context, url string, events []*nostr.Event, report func(int, error)) error {
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: p.Client})
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	put := func(typ string, evs ...*nostr.Event) {
		for _, ev := range evs {
			msg, _ := json.Marshal([]any{typ, ev})
			if conn.Write(ctx, websocket.MessageText, msg) != nil {
				conn.CloseNow()
				return
			}
		}
	}
	waiting := make(map[string]int, len(events))
	for i, ev := range events {
		waiting[ev.ID] = i
	}
	go put("EVENT", events...) // a relay may answer the first before it reads the last
	var (
		challenge, login string                      // the relay's question, and the ID of the answer
		known, barred    bool                        // what it made of the answer
		held             []int                       // refused until it knows
		again            = make([]bool, len(events)) // sent once more since
	)
	for len(waiting)+len(held) > 0 {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		typ, id, ok, reason := frame(data)
		i, asked := waiting[id]
		switch {
		case typ == "AUTH":
			challenge = id
		case typ != "OK":
		case login != "" && id == login:
			if known, barred = ok, !ok; barred {
				held = nil
			}
		case asked:
			delete(waiting, id)
			if ok || strings.HasPrefix(reason, "replaced:") { // it has a newer version already (NIP-01)
				report(i, nil)
				break
			}
			report(i, fmt.Errorf("%s refused it: %s", url, reason))
			if strings.HasPrefix(reason, "auth-required:") && p.Login != nil && !barred && !again[i] {
				held = append(held, i)
			}
		}
		switch {
		case len(held) == 0:
		case known:
			evs := make([]*nostr.Event, len(held))
			for n, i := range held {
				evs[n], again[i], waiting[events[i].ID] = events[i], true, i
			}
			held = nil
			go put("EVENT", evs...)
		case login == "" && challenge != "":
			ev := &nostr.Event{CreatedAt: time.Now().Unix(), Kind: kindLogin, Tags: [][]string{{"relay", url}, {"challenge", challenge}}}
			if err := p.Login.SignEvent(ev, nil); err != nil {
				return fmt.Errorf("log in: %w", err)
			}
			login = ev.ID
			go put("AUTH", ev)
		}
	}
	report(through, nil)
	_ = conn.Close(websocket.StatusNormalClosure, "") // waits for the relay's goodbye
	return nil
}

// kindLogin answers a relay that asks who is there (NIP-42).
const kindLogin = 22242

// frame reads what a relay says about an event (OK), or its question who is writing (AUTH), whose
// id is the challenge. Anything else has no type.
func frame(data []byte) (typ, id string, ok bool, reason string) {
	var parts []json.RawMessage
	if json.Unmarshal(data, &parts) != nil || len(parts) < 2 || json.Unmarshal(parts[0], &typ) != nil || json.Unmarshal(parts[1], &id) != nil {
		return "", "", false, ""
	}
	if typ == "AUTH" {
		return typ, id, false, ""
	}
	if typ != "OK" || len(parts) < 3 || json.Unmarshal(parts[2], &ok) != nil {
		return "", "", false, ""
	}
	if len(parts) > 3 {
		_ = json.Unmarshal(parts[3], &reason)
	}
	return typ, id, ok, reason
}
