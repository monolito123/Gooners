package carddata

import (
	"context"
	"crypto/des"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/monolito123/Gooners/payments/platform/internal/awsauth"
	"github.com/monolito123/Gooners/payments/platform/pkg/pinblock"
)

var (
	ansiBDK    = mustHex("0123456789ABCDEFFEDCBA9876543210")
	networkKey = mustHex("C1D0F8FB4958670DBA40AB1F3752EF0D") // a double-length TDES key of the sandbox's kind
)

// underNetworkKey decrypts a translated block the way the issuer does.
func underNetworkKey(t *testing.T, hexBlock string) []byte {
	t.Helper()
	b, err := hex.DecodeString(hexBlock)
	if err != nil || len(b) != 8 {
		t.Fatalf("translated block %q", hexBlock)
	}
	c, _ := des.NewTripleDESCipher(tdesKey(networkKey))
	out := make([]byte, 8)
	c.Decrypt(out, b)
	return out
}

// The reader's PIN pad and the software HSM agree on ANSI X9.24-1's examples: PIN 1234 for PAN
// 4012345678909, encrypted at the first three counters.
func TestPINDUKPTStandardExamples(t *testing.T) {
	sw := SoftwareDUKPT{BDK: ansiBDK, NetworkPINKey: networkKey}
	for ksn, want := range map[string]string{
		"FFFF9876543210E00001": "1B9C1845EB993A7A",
		"FFFF9876543210E00002": "10A01C8D02C69107",
		"FFFF9876543210E00003": "18DC07B94797B466",
	} {
		blk, err := EncryptPINDUKPT(ansiBDK, ksn, "1234", "4012345678909")
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.ToUpper(hex.EncodeToString(blk)); got != want {
			t.Errorf("PIN block at %s: %s, want %s", ksn, got, want)
		}
		out, err := sw.TranslatePIN(context.Background(), EncryptedPIN{Format: PINFormatDUKPTTDES, KSN: ksn, Block: mustHex(want)}, "4012345678909")
		if err != nil {
			t.Fatal(err)
		}
		if pin, err := pinblock.PINFromFormat0(underNetworkKey(t, out), "4012345678909"); err != nil || pin != "1234" {
			t.Errorf("translated at %s: %q %v", ksn, pin, err)
		}
	}
}

func TestPINTranslationRefusals(t *testing.T) {
	ctx := context.Background()
	ksn := "FFFF9876543210E00001"
	good := EncryptedPIN{Format: PINFormatDUKPTTDES, KSN: ksn, Block: mustHex("1B9C1845EB993A7A")}
	sw := SoftwareDUKPT{BDK: ansiBDK, NetworkPINKey: networkKey}
	if _, err := sw.TranslatePIN(ctx, good, "4761739001010119"); err == nil {
		t.Error("a PIN block translated for another card")
	}
	if _, err := sw.TranslatePIN(ctx, EncryptedPIN{Format: PINFormatDUKPTTDES, KSN: "FFFF9876543210E00002", Block: good.Block}, "4012345678909"); err == nil {
		t.Error("a PIN block decrypted with another counter's key")
	}
	if _, err := (SoftwareDUKPT{BDK: ansiBDK}).TranslatePIN(ctx, good, "4012345678909"); err == nil {
		t.Error("translated with no network PIN key")
	}
	if _, err := sw.TranslatePIN(ctx, EncryptedPIN{Format: PINFormatDUKPTAES128, KSN: ksn + "0000", Block: make([]byte, 16)}, "4012345678909"); err == nil || !strings.Contains(err.Error(), "payment HSM") {
		t.Errorf("AES DUKPT in software: %v", err)
	}
	if _, err := sw.TranslatePIN(ctx, EncryptedPIN{Format: PINFormatDUKPTTDES, KSN: ksn, Block: good.Block[:7]}, "4012345678909"); err == nil {
		t.Error("a short block accepted")
	}
	f := PINFormats{PINFormatDUKPTTDES: sw}
	if _, err := f.TranslatePIN(ctx, EncryptedPIN{Format: "dev-aesgcm-v1", KSN: ksn, Block: good.Block}, "4012345678909"); err == nil {
		t.Error("an unknown PIN format accepted")
	}
	if _, err := f.TranslatePIN(ctx, good, "4012345678909"); err != nil {
		t.Errorf("dispatch: %v", err)
	}
}

// A development blob carries the clear format 0 block; the decryptor hands the switch the block
// under the network's key, as the payment HSM does for readers.
func TestDevPIN(t *testing.T) {
	key := make([]byte, 32)
	pan := "4111111111111111"
	clearBlock, _ := pinblock.Format0("2468", pan)
	blob, _ := DevEncrypt(key, "K1", Card{PAN: pan, Expiry: "2911", PINBlockHex: hex.EncodeToString(clearBlock)})
	d, _ := NewDev(key)
	if _, err := d.Decrypt(context.Background(), DevFormat, "K1", blob); err == nil {
		t.Fatal("a PIN accepted with no network PIN key")
	}
	d.NetworkPINKey = networkKey
	c, err := d.Decrypt(context.Background(), DevFormat, "K1", blob)
	if err != nil {
		t.Fatal(err)
	}
	if pin, err := pinblock.PINFromFormat0(underNetworkKey(t, c.PINBlockHex), pan); err != nil || pin != "2468" {
		t.Fatalf("dev PIN: %q %v", pin, err)
	}
	other, _ := DevEncrypt(key, "K1", Card{PAN: "5555555555554444", Expiry: "2911", PINBlockHex: hex.EncodeToString(clearBlock)})
	if _, err := d.Decrypt(context.Background(), DevFormat, "K1", other); err == nil {
		t.Fatal("a dev PIN block for another card accepted")
	}
	plain, _ := DevEncrypt(key, "K1", Card{PAN: pan, Expiry: "2911"})
	if c, err := d.Decrypt(context.Background(), DevFormat, "K1", plain); err != nil || c.PINBlockHex != "" {
		t.Fatalf("no PIN: %+v %v", c, err)
	}
}

// A fake data plane that does what Payment Cryptography does for TranslatePinData from TDES
// DUKPT to a PEK: derive the reader's PIN key, decrypt, check the block against the PAN and
// encrypt it under the PEK it holds.
func TestAWSTranslatePIN(t *testing.T) {
	const bdkARN = "arn:aws:payment-cryptography:sa-east-1:111122223333:key/bdk1"
	const pekARN = "arn:aws:payment-cryptography:sa-east-1:111122223333:key/pek1"
	var seen map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "/sa-east-1/payment-cryptography/aws4_request") || r.URL.Path != "/pindata/translate" {
			w.WriteHeader(403)
			return
		}
		var in struct {
			EncryptedPinBlock, IncomingKeyIdentifier, OutgoingKeyIdentifier string
			IncomingTranslationAttributes, OutgoingTranslationAttributes    map[string]struct{ PrimaryAccountNumber string }
			IncomingDukptAttributes                                         struct{ KeySerialNumber, DukptKeyDerivationType string }
		}
		raw := map[string]any{}
		dec := json.NewDecoder(r.Body)
		if err := dec.Decode(&raw); err != nil {
			w.WriteHeader(400)
			return
		}
		seen = raw
		b, _ := json.Marshal(raw)
		json.Unmarshal(b, &in)
		pan := in.IncomingTranslationAttributes["IsoFormat0"].PrimaryAccountNumber
		if in.IncomingKeyIdentifier != bdkARN || in.OutgoingKeyIdentifier != pekARN || in.IncomingDukptAttributes.DukptKeyDerivationType != "TDES_2KEY" ||
			pan == "" || in.OutgoingTranslationAttributes["IsoFormat0"].PrimaryAccountNumber != pan {
			w.WriteHeader(400)
			w.Write([]byte(`{"__type":"ValidationException","message":"attributes"}`))
			return
		}
		key, _ := PINKey(ansiBDK, mustHex(in.IncomingDukptAttributes.KeySerialNumber))
		blk := tdesDecrypt(key, mustHex(in.EncryptedPinBlock))
		if _, err := pinblock.PINFromFormat0(blk, pan); err != nil {
			w.WriteHeader(400)
			w.Write([]byte(`{"__type":"ValidationException","message":"PIN block does not match the PAN"}`))
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"KeyArn": pekARN, "KeyCheckValue": "7CC9E2", "PinBlock": hex.EncodeToString(tdesEncrypt(networkKey, blk))})
	}))
	defer srv.Close()

	hsm := NewAWSPaymentCryptography(bdkARN, "sa-east-1")
	hsm.Client.Endpoint, hsm.Client.Credentials = srv.URL, awsauth.Static{AccessKeyID: "AKIA", SecretAccessKey: "s"}
	pin := EncryptedPIN{Format: PINFormatDUKPTTDES, KSN: "ffff9876543210e00002", Block: mustHex("10A01C8D02C69107")}
	if _, err := hsm.TranslatePIN(context.Background(), pin, "4012345678909"); err == nil {
		t.Fatal("translated with no PEK")
	}
	hsm.PINKeyARN = pekARN
	out, err := hsm.TranslatePIN(context.Background(), pin, "4012345678909")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := pinblock.PINFromFormat0(underNetworkKey(t, out), "4012345678909"); got != "1234" || out != strings.ToUpper(out) {
		t.Fatalf("translated %s → %q", out, got)
	}
	if ksn := seen["IncomingDukptAttributes"].(map[string]any)["KeySerialNumber"]; ksn != "FFFF9876543210E00002" {
		t.Errorf("KSN sent as %v", ksn)
	}
	if _, ok := seen["IncomingDukptAttributes"].(map[string]any)["DukptKeyVariant"]; ok {
		t.Error("a data variant sent for a PIN key")
	}
	if _, err := hsm.TranslatePIN(context.Background(), pin, "4761739001010119"); err == nil {
		t.Fatal("the HSM's refusal for another card's PAN was not an error")
	}
	if _, err := hsm.TranslatePIN(context.Background(), EncryptedPIN{Format: PINFormatDUKPTAES128, KSN: "FFFF9876543210E00002", Block: make([]byte, 16)}, "4012345678909"); err == nil || !strings.Contains(err.Error(), "24 hex digits") {
		t.Fatalf("an AES DUKPT KSN of TDES length: %v", err)
	}
	if _, err := hsm.TranslatePIN(context.Background(), EncryptedPIN{Format: PINFormatDUKPTAES128, KSN: "FFFF9876543210E000000002", Block: make([]byte, 8)}, "4012345678909"); err == nil || !strings.Contains(err.Error(), "16 bytes") {
		t.Fatalf("an AES PIN block of TDES length: %v", err)
	}
}
