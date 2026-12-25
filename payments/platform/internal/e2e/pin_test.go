package e2e

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/monolito123/Gooners/payments/platform/internal/carddata"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
)

// tapDUKPT is a reader's tap in its real formats: the card's TLV under the transaction's DUKPT
// data key and, when the cardholder entered it, the PIN under the same transaction's PIN key.
// pinPAN, when set, is the card the reader built the PIN block for.
func (st *stack) tapDUKPT(o tapOpts, counter int, pinPAN string) (int, map[string]any) {
	st.t.Helper()
	body := st.tapBody(tapOpts{pi: o.pi, terminal: o.terminal, pan: o.pan, aid: o.aid, app: o.app, atc: o.atc})
	ksn := fmt.Sprintf("FFFF9876543210E%05X", counter)
	tlv, _ := hex.DecodeString(fmt.Sprintf("5A%02X%s5F24032911304F%02X%s", len(o.pan)/2, o.pan, len(o.aid)/2, o.aid) +
		fmt.Sprintf("9F2608A1B2C3D4E5F607089F2701809F3704C0FFEE119F3602%04X9A032610299C0100", o.atc&0xFFFF))
	ct, err := carddata.EncryptDUKPT(st.bdk, ksn, tlv)
	if err != nil {
		st.t.Fatal(err)
	}
	body["sred"] = map[string]any{"format": carddata.FormatDUKPTTDES, "ksn": ksn, "ciphertext": base64.StdEncoding.EncodeToString(ct)}
	if o.pin != "" {
		if pinPAN == "" {
			pinPAN = o.pan
		}
		blk, err := carddata.EncryptPINDUKPT(st.bdk, ksn, o.pin, pinPAN)
		if err != nil {
			st.t.Fatal(err)
		}
		body["pin"] = map[string]any{"format": carddata.PINFormatDUKPTTDES, "ksn": ksn, "ciphertext": base64.StdEncoding.EncodeToString(blk)}
	}
	return st.call("POST", "/v1/terminal/authorizations", body, o.want)
}

// Online PIN (docs/02 §4.5): the issuer asks for the PIN, the reader sends it under its DUKPT
// PIN key, the platform has it translated to the network's PIN key, and the issuer checks it.
func TestOnlinePIN(t *testing.T) {
	st := newStack(t)
	_, m := st.call("POST", "/v1/merchants", map[string]any{
		"legal": map[string]any{"document": map[string]any{"type": "cnpj", "number": cnpj("556677880001")}, "legal_name": "Padaria Senha Ltda", "trade_name": "Padaria Senha", "mcc": "5462", "city": "Belo Horizonte"},
		"plan":  map[string]any{"CreditBps": 319, "DebitBps": 137, "InstallmentBps": 499, "PixBps": 0, "Tier": "A", "Instant": true},
	}, 201)
	merchant := m["id"].(string)
	_, term := st.call("POST", "/v1/terminals", map[string]any{"merchant_id": merchant, "type": "mpoc_cots"}, 201)
	terminal := term["terminal_id"].(string)
	intent := func(amount int) string {
		_, pi := st.call("POST", "/v1/payment-intents", map[string]any{"merchant_id": merchant, "amount": amount, "channel": "card_present"}, 201)
		return pi["id"].(string)
	}
	const visa = "A0000000031010"
	pan := luhnPAN("476173900101011")
	sentPIN := func() string {
		sent := st.sim.ReceivedMTI("0100")
		return sent[len(sent)-1].Get(52)
	}

	// The issuer wants the PIN (the script's ..65): the tap without it charges nothing.
	_, r := st.tapDUKPT(tapOpts{pi: intent(250_65), terminal: terminal, pan: pan, aid: visa, app: "debit", atc: 1}, 1, "")
	if r["status"] != "pin_required" || r["decline_code"] != "authentication_required" {
		t.Fatalf("no PIN: %v", r)
	}
	if sentPIN() != "" {
		t.Fatal("DE 52 sent without a PIN")
	}

	// The reader asks for the PIN and sends it: the issuer approves it.
	_, r = st.tapDUKPT(tapOpts{pi: intent(250_65), terminal: terminal, pan: pan, aid: visa, app: "debit", atc: 2, pin: "1234"}, 2, "")
	if r["status"] != "approved" || r["cvm"] != "online_pin" {
		t.Fatalf("with the PIN: %v", r)
	}
	readerBlock, _ := carddata.EncryptPINDUKPT(st.bdk, "FFFF9876543210E00002", "1234", pan)
	if de52 := sentPIN(); len(de52) != 16 || strings.EqualFold(de52, hex.EncodeToString(readerBlock)) {
		t.Fatalf("DE 52 %q is not the block under the network's key", de52)
	}

	// A wrong PIN is the issuer's to refuse.
	_, r = st.tapDUKPT(tapOpts{pi: intent(80_00), terminal: terminal, pan: pan, aid: visa, app: "debit", atc: 3, pin: "4321"}, 3, "")
	if r["status"] != "declined" || r["decline_code"] != "incorrect_pin" {
		t.Fatalf("wrong PIN: %v", r)
	}

	// The development format carries its PIN inside the blob.
	_, r = st.tapWith(tapOpts{pi: intent(250_65), terminal: terminal, pan: pan, aid: visa, app: "debit", atc: 4, pin: "1234"})
	if r["status"] != "approved" || r["cvm"] != "online_pin" {
		t.Fatalf("development format with the PIN: %v", r)
	}
	_, r = st.tapWith(tapOpts{pi: intent(80_00), terminal: terminal, pan: pan, aid: visa, app: "credit", atc: 5})
	if r["status"] != "approved" || r["cvm"] != nil {
		t.Fatalf("a contactless sale without a PIN: %v", r)
	}

	// A PIN block built for another card never reaches the issuer: the HSM refuses it.
	failed := intent(80_00)
	st.tapDUKPT(tapOpts{pi: failed, terminal: terminal, pan: pan, aid: visa, app: "debit", atc: 6, pin: "1234", want: 422}, 6, luhnPAN("455511111130000"))
	if _, pi := st.call("GET", "/v1/payment-intents/"+failed, nil, 200); pi["status"] != "failed" {
		t.Fatalf("after a refused PIN block: %v", pi["status"])
	}

	// The PIN in both places is refused, not guessed at.
	twice := st.tapBody(tapOpts{pi: intent(80_00), terminal: terminal, pan: pan, aid: visa, app: "debit", atc: 7, pin: "1234"})
	blk, _ := carddata.EncryptPINDUKPT(st.bdk, "FFFF9876543210E00007", "1234", pan)
	twice["pin"] = map[string]any{"format": carddata.PINFormatDUKPTTDES, "ksn": "FFFF9876543210E00007", "ciphertext": base64.StdEncoding.EncodeToString(blk)}
	if _, p := st.call("POST", "/v1/terminal/authorizations", twice, 422); !strings.Contains(fmt.Sprint(p["detail"]), "already carries a PIN") {
		t.Fatalf("the PIN twice: %v", p)
	}
	twice["pin"] = map[string]any{"format": carddata.PINFormatDUKPTTDES, "ksn": "FFFF9876543210E00007", "ciphertext": "not base64!"}
	st.call("POST", "/v1/terminal/authorizations", twice, 400)
}

// Where no PIN key is configured, a reader's PIN block is refused rather than dropped: the sale
// would otherwise reach the issuer without the PIN the cardholder typed.
func TestOnlinePINNotConfigured(t *testing.T) {
	st := newStack(t, func(d *payments.Deps) { d.PINs = nil })
	_, m := st.call("POST", "/v1/merchants", map[string]any{
		"legal": map[string]any{"document": map[string]any{"type": "cnpj", "number": cnpj("667788990001")}, "legal_name": "Sem Senha Ltda", "trade_name": "Sem Senha", "mcc": "5812", "city": "Natal"},
		"plan":  map[string]any{"CreditBps": 319, "DebitBps": 137, "InstallmentBps": 499, "PixBps": 0, "Tier": "A", "Instant": true},
	}, 201)
	_, term := st.call("POST", "/v1/terminals", map[string]any{"merchant_id": m["id"], "type": "mpoc_cots"}, 201)
	_, pi := st.call("POST", "/v1/payment-intents", map[string]any{"merchant_id": m["id"], "amount": 120_00, "channel": "card_present"}, 201)
	_, p := st.tapDUKPT(tapOpts{pi: pi["id"].(string), terminal: term["terminal_id"].(string), pan: luhnPAN("476173900101011"), aid: "A0000000031010", app: "debit", atc: 1, pin: "1234", want: 422}, 1, "")
	if !strings.Contains(fmt.Sprint(p["detail"]), "not set up") {
		t.Fatalf("no PIN key: %v", p)
	}
}
