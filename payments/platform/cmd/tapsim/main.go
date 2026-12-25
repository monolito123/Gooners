// Command tapsim emulates a terminal in the sandbox: it creates a card-present payment
// intent and sends a tap encrypted in the development format, like an MPoC SDK would.
//
//	tapsim -api http://localhost:8080 -key sk_test_… -merchant mer_… -terminal T… -amount 12990
//
// Amount cents drive the host simulator: ..51 insufficient funds, ..65 PIN required, ..98 timeout
// (see schemesim). With -pin, the cardholder's PIN goes with the card: under the reader's DUKPT
// PIN key with -bdk, or inside the development blob.
package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/carddata"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/pkg/pinblock"
)

func main() {
	apiURL := flag.String("api", "http://localhost:8080", "platform API")
	key := flag.String("key", os.Getenv("PLATFORM_API_KEY"), "API key")
	merchant := flag.String("merchant", "", "merchant ID")
	terminal := flag.String("terminal", "", "terminal ID")
	amount := flag.Int64("amount", 12990, "amount in centavos")
	pan := flag.String("pan", "4111111111111111", "test PAN")
	aid := flag.String("aid", "A0000000031010", "EMV AID (Visa credit A0000000031010, Mastercard A0000000041010, Elo A0000004942010)")
	app := flag.String("app", "credit", "credit or debit")
	devKey := flag.String("dev-key", os.Getenv("CARDDATA_DEV_KEY_HEX"), "development card-data key (hex)")
	atc := flag.Int("atc", -1, "the card's transaction counter (EMV 9F36, 0-65535); omitted when negative, since a shared test card has none")
	bdkHex := flag.String("bdk", "", "a TDES base derivation key (hex): send the card as a certified reader does, DUKPT-encrypted EMV data, instead of the development format")
	terminalURL := flag.String("terminal-url", "", "the terminal host (https): send the authorization over mutual TLS with -cert and -cert-key instead of with the API key")
	certFile := flag.String("cert", "", "the terminal's client certificate (PEM)")
	certKey := flag.String("cert-key", "", "the terminal's private key (PEM)")
	caFile := flag.String("ca", "", "the CA of the terminal host's server certificate (PEM)")
	pin := flag.String("pin", "", "the PIN the cardholder enters (online PIN); the sandbox issuer's test PIN is 1234")
	flag.Parse()
	k, err := hex.DecodeString(*devKey)
	bdk, bdkErr := hex.DecodeString(*bdkHex)
	if (*bdkHex == "" && (err != nil || len(k) != 32)) || (*bdkHex != "" && (bdkErr != nil || len(bdk) != 16)) || *merchant == "" || *terminal == "" || *key == "" {
		fmt.Fprintln(os.Stderr, "tapsim: -key, -merchant, -terminal and a 32-byte -dev-key (or a 16-byte -bdk) are required")
		os.Exit(2)
	}
	// The terminal host authenticates the terminal by its certificate.
	terminalClient := http.DefaultClient
	if *terminalURL != "" {
		pair, err := tls.LoadX509KeyPair(*certFile, *certKey)
		if err != nil {
			fmt.Fprintln(os.Stderr, "tapsim: -cert/-cert-key:", err)
			os.Exit(2)
		}
		roots := x509.NewCertPool()
		if pemCA, err := os.ReadFile(*caFile); err != nil || !roots.AppendCertsFromPEM(pemCA) {
			fmt.Fprintln(os.Stderr, "tapsim: -ca: no certificates")
			os.Exit(2)
		}
		terminalClient = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{Certificates: []tls.Certificate{pair}, RootCAs: roots, MinVersion: tls.VersionTLS13}}}
	}
	post := func(path string, body any, idem bool) map[string]any {
		b, _ := json.Marshal(body)
		base, client := *apiURL, http.DefaultClient
		if path == "/v1/terminal/authorizations" && *terminalURL != "" {
			base, client = *terminalURL, terminalClient
		}
		req, _ := http.NewRequest("POST", base+path, bytes.NewReader(b))
		if client == http.DefaultClient {
			req.Header.Set("Authorization", "Bearer "+*key)
		}
		req.Header.Set("Content-Type", "application/json")
		if idem {
			req.Header.Set("Idempotency-Key", ids.ULID())
		}
		resp, err := client.Do(req)
		if err != nil {
			fmt.Fprintln(os.Stderr, "tapsim:", err)
			os.Exit(1)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		if resp.StatusCode >= 300 {
			fmt.Fprintf(os.Stderr, "tapsim: %s: HTTP %d %s\n", path, resp.StatusCode, raw)
			os.Exit(1)
		}
		return out
	}
	pi := post("/v1/payment-intents", map[string]any{"merchant_id": *merchant, "amount": *amount, "channel": "card_present"}, true)
	stan := fmt.Sprintf("%06d", rand.IntN(999999)+1)
	ksn := fmt.Sprintf("FFFF9876543210E%05d", rand.IntN(99999))
	emv := "9F2608A1B2C3D4E5F607089F2701809F3704C0FFEE11"
	if *atc >= 0 {
		emv += fmt.Sprintf("9F3602%04X", *atc&0xFFFF)
	}
	format := carddata.DevFormat
	var blob []byte
	var pinField map[string]any
	if len(bdk) == 16 {
		// A reader's KSN: its 59-bit device identity, then a 21-bit counter.
		ksn = fmt.Sprintf("FFFF9876543210E%05X", rand.IntN(0x1FFFF)+1)
		panBCD := *pan
		if len(panBCD)%2 == 1 {
			panBCD += "F"
		}
		tlv, _ := hex.DecodeString(fmt.Sprintf("5A%02X%s5F2403291130", len(panBCD)/2, panBCD) + fmt.Sprintf("4F%02X%s", len(*aid)/2, *aid) + emv + "9A032610299C0100")
		format = carddata.FormatDUKPTTDES
		blob, err = carddata.EncryptDUKPT(bdk, ksn, tlv)
		if err == nil && *pin != "" {
			// The PIN pad encrypts under the same transaction's PIN key.
			var blk []byte
			if blk, err = carddata.EncryptPINDUKPT(bdk, ksn, *pin, *pan); err == nil {
				pinField = map[string]any{"format": carddata.PINFormatDUKPTTDES, "ksn": ksn, "ciphertext": base64.StdEncoding.EncodeToString(blk)}
			}
		}
	} else {
		card := carddata.Card{PAN: *pan, Expiry: "2911", AID: *aid, EMVHex: emv + "9A032610299C0100"}
		if *pin != "" {
			var blk []byte
			if blk, err = pinblock.Format0(*pin, *pan); err == nil {
				card.PINBlockHex = hex.EncodeToString(blk)
			}
		}
		if err == nil {
			blob, err = carddata.DevEncrypt(k, ksn, card)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "tapsim:", err)
		os.Exit(1)
	}
	body := map[string]any{
		"payment_intent_id": pi["id"], "terminal_id": *terminal, "stan": stan, "emv_application": *app, "local_time": time.Now().Format(time.RFC3339),
		"sred": map[string]any{"format": format, "ksn": ksn, "ciphertext": base64.StdEncoding.EncodeToString(blob)},
	}
	if pinField != nil {
		body["pin"] = pinField
	}
	res := post("/v1/terminal/authorizations", body, false)
	out, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(out))
}
