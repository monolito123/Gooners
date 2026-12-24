// Command smoke starts the real binaries (schemesim, pixsim, platform) as separate processes
// with a fresh dev PKI, then drives a card tap, a decline, a Pix payment and a payout through
// the public API, the terminal path and the PSP's mutual-TLS webhook. Then it runs the
// operator commands (chargeback import, card and Pix reconciliation) and scrapes /metrics.
// It exits non-zero on any failure. Needs DATABASE_URL pointing to an empty database.
//
// With -serve FILE it only starts the stack, creates a sandbox API key and a merchant
// without a root key, writes the connection details to FILE as JSON and keeps running until
// interrupted: the Android and iOS integration tests enroll against it.
//
//	DATABASE_URL=postgres://… go run ./cmd/smoke
package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"github.com/monolito123/Gooners/payments/platform/internal/tracetest"
	"github.com/monolito123/Gooners/payments/platform/internal/transparency"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

var bin, pki string

// stopAll stops the processes the smoke started; fail calls it, since os.Exit skips defers.
var stopAll = func() {}

func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "SMOKE FAIL: "+format+"\n", a...)
	stopAll()
	logs, _ := filepath.Glob(filepath.Join(bin, "*.log"))
	for _, name := range logs {
		b, _ := os.ReadFile(name)
		fmt.Fprintf(os.Stderr, "--- the end of %s\n%s\n", filepath.Base(name), b[max(0, len(b)-2000):])
	}
	os.Exit(1)
}

func ok(format string, a ...any) { fmt.Printf("  ok   "+format+"\n", a...) }

// checks lets the traces' collector fail the smoke test.
type checks struct{}

func (checks) Errorf(format string, a ...any) { fail(format, a...) }
func (checks) Cleanup(func())                 {}

func run(name string, args ...string) {
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		fail("%s %v: %v", name, args, err)
	}
}

func start(env []string, name string, args ...string) *exec.Cmd {
	cmd := exec.Command(filepath.Join(bin, name), args...)
	cmd.Env = append(os.Environ(), env...)
	logf, _ := os.Create(filepath.Join(bin, name+".log"))
	cmd.Stdout, cmd.Stderr = logf, logf
	if err := cmd.Start(); err != nil {
		fail("start %s: %v", name, err)
	}
	return cmd
}

func freePort() string {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	defer l.Close()
	return l.Addr().String()
}

func waitTCP(addr string) {
	for i := 0; i < 100; i++ {
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	fail("nothing listening on %s", addr)
}

// claim does what the claim page does: authenticate to the relay as the claim key, wait for the
// gift wraps to it, and open them. It returns the events by kind once there are n.
func claim(relayURL, claimHex string, n int) (map[int]*nostr.Event, error) {
	key, err := nostr.KeysFromHex(claimHex)
	if err != nil {
		return nil, err
	}
	got, err := wrapped(relayURL, key, n, nostr.Unwrap)
	events := map[int]*nostr.Event{}
	for _, ev := range got {
		events[ev.Kind] = ev
	}
	return events, err
}

// wrapped waits until a relay holds n gift wraps for a key, and returns what open finds in them.
func wrapped(relayURL string, key nostr.Keys, n int, open func(*nostr.Event, nostr.Keys) (inner, seal *nostr.Event, err error)) (events []*nostr.Event, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, relayURL, nil)
	if err != nil {
		return nil, err
	}
	defer ws.Close(websocket.StatusNormalClosure, "")
	send := func(v ...any) error { b, _ := json.Marshal(v); return ws.Write(ctx, websocket.MessageText, b) }
	for {
		_, b, err := ws.Read(ctx)
		if err != nil {
			return nil, err
		}
		var f []json.RawMessage
		if json.Unmarshal(b, &f) != nil || len(f) < 2 {
			continue
		}
		var typ string
		_ = json.Unmarshal(f[0], &typ)
		switch typ {
		case "AUTH":
			var challenge string
			_ = json.Unmarshal(f[1], &challenge)
			auth := &nostr.Event{Kind: 22242, CreatedAt: time.Now().Unix(), Tags: [][]string{{"relay", relayURL}, {"challenge", challenge}}}
			if err := auth.Sign(key, nil); err != nil {
				return nil, err
			}
			_ = send("AUTH", auth)
		case "OK":
			_ = send("REQ", "claim", map[string]any{"kinds": []int{1059}, "#p": []string{key.PubHex}})
		case "EVENT":
			var wrap nostr.Event
			if len(f) < 3 || json.Unmarshal(f[2], &wrap) != nil {
				continue
			}
			inner, _, err := open(&wrap, key)
			if err != nil {
				return nil, err
			}
			if events = append(events, inner); len(events) == n {
				return events, nil
			}
		}
	}
}

// inboxName is the key NIP-05 names for whoever writes to merchants.
func inboxName(api string) string {
	resp, err := http.Get(api + "/.well-known/nostr.json?name=inbox")
	if err != nil {
		fail("nip-05: %v", err)
	}
	defer resp.Body.Close()
	var file struct {
		Names map[string]string `json:"names"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&file)
	return file.Names["inbox"]
}

func hexKey() string { b := make([]byte, 32); _, _ = rand.Read(b); return hex.EncodeToString(b) }

func main() {
	serve := flag.String("serve", "", "write the sandbox connection details to this file and keep running")
	flag.Parse()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		fail("DATABASE_URL is required")
	}
	dir, _ := os.MkdirTemp("", "smoke-")
	defer os.RemoveAll(dir)
	bin, pki = dir, filepath.Join(dir, "pki")
	for _, c := range []string{"platform", "schemesim", "pixsim", "devpki", "tapsim", "signer", "relaysim"} {
		run("go", "build", "-o", filepath.Join(bin, c), "./cmd/"+c)
	}
	run(filepath.Join(bin, "devpki"), "-out", pki)
	p := func(f string) string { return filepath.Join(pki, f) }

	schemeAddr, pixAddr, apiAddr, hookAddr, metricsAddr, terminalAddr := freePort(), freePort(), freePort(), freePort(), freePort(), freePort()
	// The PIN key the acquirer shares with the network: the platform translates readers' PIN
	// blocks to it, and the simulated issuer checks them with it.
	pinKey := hexKey()[:32]
	var procs []*exec.Cmd
	stopAll = func() {
		for _, c := range procs {
			_ = c.Process.Kill()
		}
	}
	defer stopAll()
	procs = append(procs, start(nil, "schemesim", "-listen", schemeAddr, "-late-delay", "1s", "-pin-key-hex", pinKey))
	procs = append(procs, start(nil, "pixsim", "-listen", pixAddr, "-cert", p("pixsim-server.pem"), "-key", p("pixsim-server.key"),
		"-client-ca", p("ca.pem"), "-webhook-cert", p("pixsim-client.pem"), "-webhook-key", p("pixsim-client.key"),
		"-client-id", "platform", "-client-secret", "dev-secret", "-keys", "12345678000195"))
	waitTCP(schemeAddr)
	waitTCP(pixAddr)

	// The signer holds the platform's Nostr keys, sealed under the KEK; the platform reaches it
	// over mutual TLS and holds none (internal/signer).
	kekHex, signerAddr := hexKey(), freePort()
	keysFile := filepath.Join(dir, "signer-keys.json")
	// Every trace of both programs goes to a collector here (docs/04 §6).
	collector, traces := tracetest.New(checks{}), []string{}
	if *serve == "" {
		traces = []string{"OTEL_EXPORTER_OTLP_ENDPOINT=" + collector.URL, "TRACES_SHARE=1"}
	}
	seal := exec.Command(filepath.Join(bin, "signer"), "seal", "-out", keysFile, "-generate", "receipts,transparency,inbox")
	seal.Env = append(os.Environ(), "VAULT_KEK_HEX="+kekHex)
	if out, err := seal.CombinedOutput(); err != nil {
		fail("signer seal: %v\n%s", err, out)
	}
	procs = append(procs, start(append(traces, "VAULT_KEK_HEX="+kekHex, "SIGNER_KEYS_FILE="+keysFile, "SIGNER_ADDR="+signerAddr,
		"SIGNER_TLS_CERT="+p("signer-server.pem"), "SIGNER_TLS_KEY="+p("signer-server.key"), "SIGNER_CLIENT_CA="+p("ca.pem")), "signer", "serve"))
	waitTCP(signerAddr)
	// The sandbox relay: receipts are published to it, and the claim page reads them from it.
	relayAddr := freePort()
	procs = append(procs, start(nil, "relaysim", "-listen", relayAddr))
	waitTCP(relayAddr)

	routes := filepath.Join(dir, "routes.json")
	_ = os.WriteFile(routes, []byte(fmt.Sprintf(`[{"name":"sponsor","dialect":"generic-1987-ascii","addrs":[%q],"acquirer_id":"12345678","approval_prior":0.9,
		"test_sale":{"pan":"5555555555554444","expiry":"3012","brand":"mastercard","merchant_id":"000000004127731","terminal_id":"TEST0001","mcc":"5999","merchant_name":"Teste","merchant_city":"Sao Paulo"}}]`, schemeAddr)), 0o644)
	tenant := "00000000-0000-4000-8000-000000000001"
	devKey, bdk := hexKey(), hexKey()[:32]
	env := []string{
		"PLATFORM_ENV=sandbox", "DATABASE_URL=" + dsn, "HTTP_ADDR=" + apiAddr, "ROUTES_FILE=" + routes, "CARD_PRESENT_TIMEOUT=2s",
		"VAULT_KEK_HEX=" + kekHex, "VAULT_FINGERPRINT_KEY_HEX=" + hexKey(), "CARDDATA_DEV_KEY_HEX=" + devKey, "CARDDATA_BDK_HEX=" + bdk, "CARDDATA_PIN_KEY_HEX=" + pinKey,
		"RELAYS=ws://" + relayAddr, "RECEIPT_CLAIM_BASE=http://" + apiAddr + "/c", "PAYMENT_LINK_BASE=http://" + apiAddr + "/l", "NOSTR_HOST=shops.goonerspay.example",
		"SIGNER_URL=https://" + signerAddr, "SIGNER_TLS_CA=" + p("ca.pem"), "SIGNER_TLS_CERT=" + p("platform-client.pem"), "SIGNER_TLS_KEY=" + p("platform-client.key"),
		"PIX_BASE_URL=https://" + pixAddr + "/api/v2", "PIX_TOKEN_URL=https://" + pixAddr + "/oauth/token", "PIX_CLIENT_ID=platform",
		"PIX_CLIENT_SECRET=dev-secret", "PIX_KEY=12345678000195", "PIX_TLS_CA=" + p("ca.pem"), "PIX_TLS_CERT=" + p("platform-client.pem"),
		"PIX_TLS_KEY=" + p("platform-client.key"), "PAYOUT_BASE_URL=https://" + pixAddr + "/api/v2",
		"PIX_WEBHOOK_ADDR=" + hookAddr, "PIX_WEBHOOK_TLS_CA=" + p("ca.pem"), "PIX_WEBHOOK_TLS_CERT=" + p("platform-server.pem"),
		"PIX_WEBHOOK_TLS_KEY=" + p("platform-server.key"), "PIX_WEBHOOK_PUBLIC_URL=https://" + hookAddr,
		"BOOTSTRAP_TENANT=" + tenant, "BOOTSTRAP_CAPITAL=100000000", "METRICS_ADDR=" + metricsAddr,
		"PLATFORM_DOCUMENT=22222222000191", "REPORTING_URL=https://goonerspay.example",
		// The terminal host and the terminal CA that signs terminals' CSRs.
		"TERMINAL_ADDR=" + terminalAddr, "TERMINAL_TLS_CERT=" + p("platform-server.pem"), "TERMINAL_TLS_KEY=" + p("platform-server.key"),
		"TERMINAL_TLS_CA=" + p("terminal-ca.pem"), "TERMINAL_CA_CERT=" + p("terminal-ca.pem"), "TERMINAL_CA_KEY=" + p("terminal-ca.key"),
		"PUBLIC_TERMINAL_URL=https://" + terminalAddr,
	}
	procs = append(procs, start(append(env, traces...), "platform", "serve"))
	waitTCP(apiAddr)
	waitTCP(hookAddr)
	ok("schemesim, pixsim, the signer and platform are listening (API, Pix webhook and signer over mTLS)")

	keyOut, err := exec.Command(filepath.Join(bin, "platform"), "apikey", "-tenant", tenant, "-name", "smoke", "-scopes", "*,compliance:write").Output()
	if err != nil {
		fail("apikey: %v", err)
	}
	key := strings.TrimSpace(string(keyOut))
	api := "http://" + apiAddr
	call := func(method, path string, body any, want int) map[string]any {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, api+path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Idempotency-Key", hexKey()[:32])
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			fail("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			fail("%s %s: HTTP %d: %s", method, path, resp.StatusCode, raw)
		}
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out
	}
	m := call("POST", "/v1/merchants", map[string]any{"legal": map[string]any{"document": map[string]any{"type": "cnpj", "number": "12345678000195"},
		"legal_name": "Cafe Aurora Ltda", "trade_name": "Café Aurora", "mcc": "5812", "city": "São Paulo"}, "scheme_mid": "000000004127731"}, 201)
	// cli runs one of the operator commands.
	cli := func(args ...string) []byte {
		cmd := exec.Command(filepath.Join(bin, "platform"), args...)
		cmd.Env = append(os.Environ(), env...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			fail("platform %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
		}
		return out
	}
	if *serve != "" {
		// The versions this sandbox keeps stopped, to see what an app does then (docs/05 §2.4).
		for _, v := range [][3]string{{"android", "7", "update"}, {"ios", "7", "update"}, {"sandbox-reader", "0.7", "no_card"}} {
			cli("app-block", "-component", v[0], "-from", v[1], "-to", v[1], "-effect", v[2], "-reason", "sandbox example", "-actor", "sandbox")
		}
		// The terminal host's server certificate is signed by the sandbox's own CA (tls_ca_pem):
		// the apps' tests trust it to send card sales over mutual TLS. card_bdk is the BDK the
		// sandbox decrypts readers' TDES DUKPT with, for emulated readers (it is public, like
		// dev_card_key; production keeps BDKs in the payment HSM).
		caPEM, _ := os.ReadFile(p("ca.pem"))
		info, _ := json.MarshalIndent(map[string]any{"api_url": api, "api_key": key, "tenant": tenant, "merchant_id": m["id"], "account_id": m["account_id"],
			"dev_card_key": devKey, "card_bdk": bdk, "metrics_url": "http://" + metricsAddr + "/metrics", "terminal_url": "https://" + terminalAddr,
			"tls_ca_pem": string(caPEM)}, "", "  ")
		if err := os.WriteFile(*serve, info, 0o600); err != nil {
			fail("write %s: %v", *serve, err)
		}
		ok("sandbox ready; connection details in %s (Ctrl-C to stop)", *serve)
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		<-sig
		return
	}
	term := call("POST", "/v1/terminals", map[string]any{"merchant_id": m["id"]}, 201)
	ok("merchant %s and terminal %s created", m["id"], term["terminal_id"])

	tap := func(amount string) map[string]any {
		out, err := exec.Command(filepath.Join(bin, "tapsim"), "-api", api, "-key", key, "-merchant", m["id"].(string),
			"-terminal", term["terminal_id"].(string), "-amount", amount, "-dev-key", devKey).Output()
		if err != nil {
			fail("tapsim %s: %v", amount, err)
		}
		var r map[string]any
		_ = json.Unmarshal(out, &r)
		return r
	}
	approved := tap("12990")
	if approved["status"] != "approved" {
		fail("tap approve: %v", approved)
	}
	ok("tap R$ 129,90 approved, code %s, settlement %v", approved["authorization_code"], approved["settlement"].(map[string]any)["mode"])
	// The sale can be followed: its request, the card host's answer, and the receipt the signer signed.
	followed := map[string]map[string]bool{}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		whole := false
		for _, s := range collector.Spans() {
			steps := followed[s.Trace]
			if steps == nil {
				steps = map[string]bool{}
				followed[s.Trace] = steps
			}
			steps[s.Service+": "+s.Name] = true
			whole = whole || steps["goonerspay-platform: POST /v1/terminal/authorizations"] && steps["goonerspay-platform: card host 0100"] && steps["goonerspay-signer: POST /v1/keys/{name}/sign"]
		}
		if whole {
			break
		}
		if time.Now().After(end) {
			fail("no trace holds the whole sale: %v", followed)
		}
	}
	if strings.Contains(collector.Raw(), "4111111111111111") {
		fail("a card number is in the traces")
	}
	ok("the sale's trace goes from the API through the card host to the signer, without the card number")
	if r := tap("4551"); r["status"] != "declined" || r["decline_code"] != "insufficient_funds" {
		fail("tap decline: %v", r)
	}
	ok("tap R$ 45,51 declined: insufficient_funds")

	// A certified reader's format: EMV data encrypted under the transaction's DUKPT key,
	// decrypted by the platform's payment-HSM stand-in; the receipt is signed by the signer.
	out, err := exec.Command(filepath.Join(bin, "tapsim"), "-api", api, "-key", key, "-merchant", m["id"].(string),
		"-terminal", term["terminal_id"].(string), "-amount", "3150", "-bdk", bdk).Output()
	if err != nil {
		fail("tapsim dukpt: %v", err)
	}
	var reader map[string]any
	_ = json.Unmarshal(out, &reader)
	if reader["status"] != "approved" {
		fail("DUKPT tap: %v", reader)
	}
	if rc, _ := reader["receipt"].(map[string]any); rc == nil || rc["nostr_event_id"] == nil {
		fail("DUKPT tap without a receipt from the signer: %v", reader)
	}
	ok("tap R$ 31,50 from a reader's DUKPT data approved; its receipt signed by the signer process")

	// Online PIN: the issuer asks for the PIN (..65); the reader sends it under its DUKPT PIN
	// key, the HSM stand-in translates it to the network's PIN key, and the issuer checks it.
	readerTap := func(pin string) map[string]any {
		args := []string{"-api", api, "-key", key, "-merchant", m["id"].(string), "-terminal", term["terminal_id"].(string), "-amount", "25065", "-app", "debit", "-bdk", bdk}
		if pin != "" {
			args = append(args, "-pin", pin)
		}
		out, err := exec.Command(filepath.Join(bin, "tapsim"), args...).Output()
		if err != nil {
			fail("tapsim pin: %v", err)
		}
		var r map[string]any
		_ = json.Unmarshal(out, &r)
		return r
	}
	if r := readerTap(""); r["status"] != "pin_required" {
		fail("the issuer's PIN request: %v", r)
	}
	if r := readerTap("1234"); r["status"] != "approved" || r["cvm"] != "online_pin" {
		fail("the PIN from the reader: %v", r)
	}
	if r := readerTap("4321"); r["status"] != "declined" || r["decline_code"] != "incorrect_pin" {
		fail("a wrong PIN: %v", r)
	}
	ok("tap R$ 250,65: the issuer asks for the PIN; with the reader's DUKPT PIN block, translated by the HSM stand-in, approved; a wrong PIN declined")

	// A smart POS registered by its CSR: the terminal CA signs its certificate, and it sells on
	// the terminal host over mutual TLS with it, without an API key.
	waitTCP(terminalAddr)
	posKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	csr, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "smart-pos"}}, posKey)
	pos := call("POST", "/v1/terminals", map[string]any{"merchant_id": m["id"], "type": "smart_pos", "csr": base64.StdEncoding.EncodeToString(csr)}, 201)
	posKeyDER, _ := x509.MarshalECPrivateKey(posKey)
	posCert, posKeyFile := filepath.Join(dir, "pos.pem"), filepath.Join(dir, "pos.key")
	_ = os.WriteFile(posCert, []byte(pos["certificate"].(string)), 0o600)
	_ = os.WriteFile(posKeyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: posKeyDER}), 0o600)
	out, err = exec.Command(filepath.Join(bin, "tapsim"), "-api", api, "-key", key, "-merchant", m["id"].(string), "-terminal", pos["terminal_id"].(string),
		"-amount", "2200", "-dev-key", devKey, "-pan", "4000000000000002", "-terminal-url", "https://"+terminalAddr,
		"-cert", posCert, "-cert-key", posKeyFile, "-ca", p("ca.pem")).Output()
	if err != nil {
		fail("tapsim over mutual TLS: %v", err)
	}
	var mtls map[string]any
	_ = json.Unmarshal(out, &mtls)
	if mtls["status"] != "approved" {
		fail("sale over mutual TLS: %v", mtls)
	}
	ok("smart POS %s registered by its CSR; R$ 22,00 approved over mutual TLS with the certificate the terminal CA signed", pos["terminal_id"])

	// The customer's receipt QR: the claim page, the NIP-05 file naming the signer's key, and
	// the gift wrap read from the relay as the claim key (what the page does in the browser).
	rc := reader["receipt"].(map[string]any)
	claimURL := rc["claim_qr"].(string)
	if !strings.HasPrefix(claimURL, api+"/c#k=") {
		fail("claim URL %s", claimURL)
	}
	if resp, err := http.Get(api + "/c"); err != nil || resp.StatusCode != 200 {
		fail("claim page: %v %v", err, resp)
	}
	var nip05 struct {
		Names  map[string]string   `json:"names"`
		Relays map[string][]string `json:"relays"`
	}
	if resp, err := http.Get(api + "/.well-known/nostr.json?name=receipts"); err != nil {
		fail("nip-05: %v", err)
	} else {
		_ = json.NewDecoder(resp.Body).Decode(&nip05)
		resp.Body.Close()
	}
	secret := strings.SplitN(claimURL, "#k=", 2)[1]
	claimed, err := claim("ws://"+relayAddr, secret, 1)
	if err != nil {
		fail("claim the receipt: %v", err)
	}
	receipt := claimed[7711]
	if receipt.ID != rc["nostr_event_id"] || receipt.PubKey != nip05.Names["receipts"] || len(nip05.Relays[receipt.PubKey]) == 0 {
		fail("claimed receipt %s by %s; NIP-05 %v", receipt.ID, receipt.PubKey, nip05)
	}
	ok("the receipt QR opens: the claim key read the wrap from the relay (NIP-42), signed by receipts@ as NIP-05 names it")
	refund := call("POST", "/v1/refunds", map[string]any{"payment_intent_id": reader["payment_intent_id"], "amount": 1000}, 201)
	if claimed, err = claim("ws://"+relayAddr, secret, 2); err != nil {
		fail("claim the refund's note: %v", err)
	}
	if note := claimed[7712]; note == nil || note.PubKey != receipt.PubKey || !strings.Contains(note.Content, refund["id"].(string)) || note.Tag("e")[1] != receipt.ID {
		fail("the refund's note: %+v", note)
	}
	ok("R$ 10,00 of that sale refunded: the same QR now shows it too, signed by the signer process")

	pi := call("POST", "/v1/payment-intents", map[string]any{"merchant_id": m["id"], "amount": 2390, "channel": "pix"}, 201)
	conf := call("POST", "/v1/payment-intents/"+pi["id"].(string)+"/confirm", map[string]any{"payment_method_type": "pix"}, 200)
	txid := conf["next_action"].(map[string]any)["txid"].(string)
	ca, _ := os.ReadFile(p("ca.pem"))
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	cert, _ := tls.LoadX509KeyPair(p("platform-client.pem"), p("platform-client.key"))
	psp := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{cert}}}}
	resp, err := psp.Post("https://"+pixAddr+"/sim/pagar/"+txid, "application/json", nil)
	if err != nil || resp.StatusCode != 200 {
		fail("pay pix: %v", err)
	}
	resp.Body.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		got := call("GET", "/v1/payment-intents/"+pi["id"].(string), nil, 200)
		if got["status"] == "captured" {
			break
		}
		if ctx.Err() != nil {
			fail("pix intent still %v", got["status"])
		}
		time.Sleep(100 * time.Millisecond)
	}
	ok("Pix R$ 23,90 paid at the PSP, webhook delivered over mTLS, intent captured")

	// The owner hears of the payout at their own Nostr address, from the signer's inbox key.
	owner, _ := nostr.GenerateKeys()
	ownerNpub, _ := nostr.EncodeNpub(owner.PubHex)
	call("PUT", "/v1/merchants/"+m["id"].(string)+"/nostr-notices", map[string]any{"npub": ownerNpub}, 200)
	bal := call("GET", "/v1/accounts/"+m["account_id"].(string)+"/balance", nil, 200)
	avail := int64(bal["available"].(float64))
	q := call("POST", "/v1/payouts/quotes", map[string]any{"account_id": m["account_id"], "amount": avail, "speed": "instant",
		"destination": map[string]any{"type": "pix", "key_type": "CNPJ", "key": "12345678000195"}}, 201)
	po := call("POST", "/v1/payouts", map[string]any{"quote_id": q["id"]}, 201)
	if po["status"] != "paid" {
		fail("payout %v", po)
	}
	ok("payout of R$ %d,%02d paid via Pix, E2E %s", avail/100, avail%100, po["end_to_end_id"])
	messages, err := wrapped("ws://"+relayAddr, owner, 2, nostr.UnwrapMessage)
	if err != nil {
		fail("the messages to the owner: %v", err)
	}
	told := ""
	for _, msg := range messages {
		if msg.PubKey != inboxName(api) {
			fail("a message by %s, not by inbox@", msg.PubKey)
		}
		if tag := msg.Tag("event"); tag != nil && tag[2] == po["id"] {
			told = msg.Content
		}
	}
	if !strings.HasPrefix(told, "Café Aurora: o saque de R$\u00a0") {
		fail("the messages to the owner: %+v", messages)
	}
	ok("the owner was told at their own Nostr address: %s", told)

	// ---- operations, through the operator commands ----
	// A standing payout the merchant does not know, found by who set it up and ended (runbook §4.5).
	brt := time.FixedZone("BRT", -3*3600)
	standing := call("POST", "/v1/payout-schedules", map[string]any{"account_id": m["account_id"], "frequency": "daily", "time": time.Now().In(brt).Add(12 * time.Hour).Format("15:04"),
		"destination": map[string]any{"type": "pix", "key_type": "email", "key": "someone@else.example"}}, 201)
	var active, ended map[string]any
	_ = json.Unmarshal(cli("payout-schedules", "-tenant", tenant), &active)
	cli("payout-schedule-stop", "-tenant", tenant, "-id", standing["id"].(string), "-reason", "the merchant does not know the Pix key", "-actor", "smoke")
	_ = json.Unmarshal(cli("payout-schedules", "-tenant", tenant, "-merchant", m["id"].(string)), &ended)
	if active["id"] != standing["id"] || !strings.HasPrefix(fmt.Sprint(active["created_by"]), "api:ak_") || ended["ended_reason"] != "canceled" || len(cli("payout-schedules", "-tenant", tenant)) != 0 {
		fail("a standing payout, listed and stopped: %v, then %v", active, ended)
	}
	ok("a standing payout found among the active ones and stopped")

	rrn, code := approved["rrn"].(string), approved["authorization_code"].(string)
	cb := filepath.Join(dir, "chargebacks.csv")
	_ = os.WriteFile(cb, []byte("event,scheme,network_case_id,reason_code,category,amount,rrn,auth_code,evidence_due_at\n"+
		"opened,visa,SMOKE-CASE-1,10.4,fraud,12990,"+rrn+","+code+","+time.Now().Add(20*24*time.Hour).UTC().Format(time.RFC3339)+"\n"), 0o644)
	cli("disputes-import", "-tenant", tenant, "-file", cb)
	cli("disputes-import", "-tenant", tenant, "-file", cb) // applied once
	disputes := func(view string) (out []map[string]any) {
		_ = json.Unmarshal(cli("disputes-list", "-tenant", tenant, "-view", view), &out)
		return out
	}
	unanswered := disputes("unanswered")
	if len(unanswered) != 1 || unanswered[0]["status"] != "evidence_required" {
		fail("disputes after import: %v", unanswered)
	}
	dispute := unanswered[0]["id"].(string)
	show := func() (out map[string]any) {
		_ = json.Unmarshal(cli("dispute-show", "-tenant", tenant, "-id", dispute), &out)
		return out
	}
	if d := show(); d["ledger"].(map[string]any)["owed_by_merchant"].(float64) != 12990 || d["recommendation"] != "represent" {
		fail("the dispute after import: %v", d)
	}
	ok("chargeback imported once; the merchant was paid out, so R$ 129,90 is booked as owed")

	req, _ := http.NewRequest("POST", api+"/v1/disputes/"+dispute+"/files", strings.NewReader("%PDF-1.7\n% nota de entrega assinada\n%%EOF\n"))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/pdf")
	req.Header.Set("Idempotency-Key", hexKey()[:32])
	if resp, err = http.DefaultClient.Do(req); err != nil || resp.StatusCode != 201 {
		fail("a document for the dispute: %v %v", err, resp)
	}
	resp.Body.Close()
	call("POST", "/v1/disputes/"+dispute+"/evidence", map[string]any{"explanation": "O cliente assinou a nota de entrega.", "submit": true}, 200)
	if toFile := disputes("to_file"); len(toFile) != 1 || toFile[0]["id"] != dispute || toFile[0]["represented_amount"].(float64) != 12990 {
		fail("answers to file: %v", toFile)
	}
	cli("dispute-filed", "-tenant", tenant, "-id", dispute, "-reference", "SMOKE-VROL-1", "-actor", "smoke")
	if d := show(); len(disputes("to_file")) != 0 || d["filed_reference"] != "SMOKE-VROL-1" || len(d["files"].([]any)) != 1 {
		fail("the dispute after filing: %v", d)
	}
	ok("the merchant answered with a document and the platform's evidence; the answer is noted as filed with the sponsor")

	report := filepath.Join(dir, "settlement.csv")
	_ = os.WriteFile(report, []byte("record_type,brand,rrn,auth_code,amount,interchange,scheme_fees,net,case_id\n"+
		"sale,visa,"+rrn+","+code+",12990,208,16,12766,\nchargeback,visa,"+rrn+",,12990,,,-12990,SMOKE-CASE-1\n"), 0o644)
	var run map[string]any
	_ = json.Unmarshal(cli("recon-card", "-tenant", tenant, "-report", "SMOKE-REPORT-1", "-file", report), &run)
	if run["status"] != "balanced" {
		fail("card reconciliation: %v", run)
	}
	ok("card settlement report reconciled: %v", run["summary"])
	_ = json.Unmarshal(cli("recon-pix", "-tenant", tenant, "-date", time.Now().In(brt).Format("2006-01-02")), &run)
	if run["status"] != "balanced" || run["summary"].(map[string]any)["psp_pix"].(float64) != 1 {
		fail("pix reconciliation: %v", run)
	}
	ok("Pix day reconciled against GET /pix: %v", run["summary"])

	// A payment link: a customer opens its address, begins to pay, pays, and gets a receipt.
	link := call("POST", "/v1/payment-links", map[string]any{"merchant_id": m["id"], "title": "Assinatura de dezembro", "amount": 4500}, 201)
	address := link["url"].(string)
	visit := func(method, address string, want int) []byte {
		req, _ := http.NewRequest(method, address, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			fail("%s %s: %v", method, address, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			fail("%s %s: %d %s", method, address, resp.StatusCode, b)
		}
		return b
	}
	if page := string(visit("GET", address, 200)); !strings.Contains(page, "Assinatura de dezembro") || !strings.Contains(page, "Pagar com Pix") {
		fail("the page of %s: %s", address, page)
	}
	var payment map[string]any
	_ = json.Unmarshal(visit("POST", address+"/payments", 200), &payment)
	call("POST", "/v1/sandbox/pix/payments/"+payment["id"].(string), map[string]any{}, 200)
	for range 50 {
		_ = json.Unmarshal(visit("GET", address+"/payments/"+payment["id"].(string), 200), &payment)
		if payment["receipt_url"] != nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	link = call("GET", "/v1/payment-links/"+link["id"].(string), nil, 200)
	if payment["status"] != "paid" || payment["receipt_url"] == nil || link["payments"].(map[string]any)["amount"] != 4500.0 {
		fail("a payment link: %v, then %v", payment, link)
	}
	// Its shop's name passes for somebody else: operations take it away (runbook §4.22).
	name := strings.Split(strings.TrimPrefix(address, api+"/l/"), "/")[0]
	var named map[string]any
	_ = json.Unmarshal(cli("public-name", "-name", name), &named)
	cli("public-name-withdraw", "-name", name, "-reason", "passes for another shop", "-actor", "smoke")
	visit("GET", address, 404)
	if named["merchant_id"] != m["id"] || call("GET", "/v1/payment-links/"+link["id"].(string), nil, 200)["url"] == address {
		fail("the name %s, whose it is and taken away: %v", name, named)
	}
	ok("a payment link opened, paid and receipted; its shop's name found and taken away")

	// The day closed into a signed statement and a public transparency root (docs/03 §6).
	today := time.Now().In(brt).Format("2006-01-02")
	cli("close-day", "-date", today)
	sts := call("GET", "/v1/settlements?merchant_id="+m["id"].(string), nil, 200)["data"].([]any)
	if len(sts) != 1 {
		fail("settlements after close-day: %v", sts)
	}
	set := sts[0].(map[string]any)
	stmt := call("GET", "/v1/settlements/"+set["id"].(string)+"/statement", nil, 200)
	var statement struct {
		Lines []struct {
			Receipt string `json:"receipt_event_id"`
		} `json:"lines"`
		Commitment   string `json:"statement_commitment"`
		Transparency struct {
			Salt string `json:"leaf_salt"`
		} `json:"transparency"`
	}
	_ = json.Unmarshal([]byte(stmt["content"].(string)), &statement)
	resp, err = http.Get("http://" + apiAddr + "/v1/transparency/" + today)
	if err != nil || resp.StatusCode != 200 {
		fail("public transparency root: %v %v", err, resp)
	}
	var root map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&root)
	resp.Body.Close()
	proof := call("GET", "/v1/settlements/"+set["id"].(string)+"/proofs/"+statement.Lines[0].Receipt, nil, 200)
	ti := proof["transparency_inclusion"].(map[string]any)
	var path []string
	for _, x := range ti["audit_path"].([]any) {
		path = append(path, x.(string))
	}
	leaf, _ := transparency.LeafData(statement.Transparency.Salt, statement.Commitment)
	hops, _ := transparency.ParsePath(path)
	logRoot, _ := hex.DecodeString(root["root"].(string))
	if !transparency.VerifyInclusion(leaf, int(ti["leaf_index"].(float64)), int(ti["tree_size"].(float64)), hops, logRoot) {
		fail("the statement's leaf is not proven in the public root: %v", proof)
	}
	ok("day closed: statement of %d receipts, net R$ %.2f, proven in a public root of %v leaves", len(statement.Lines), set["net"].(float64)/100, root["tree_size"])

	// Crypto, international accounts and B3 in the sandbox (docs/09).
	cpi := call("POST", "/v1/payment-intents", map[string]any{"merchant_id": m["id"], "amount": 5000, "channel": "crypto"}, 201)
	cq := call("POST", "/v1/payment-intents/"+cpi["id"].(string)+"/confirm", map[string]any{"payment_method_type": "crypto", "asset": "USDT", "network": "tron"}, 200)
	act, _ := cq["next_action"].(map[string]any)
	if paid := call("POST", "/v1/sandbox/crypto/payments/"+cpi["id"].(string), nil, 200); paid["status"] != "captured" {
		fail("crypto payment: %v", paid)
	}
	ok("R$ 50,00 paid in USDT on Tron (%v to %v), sold for reais, intent captured", act["amount"], act["address"])
	accts := call("GET", "/v1/international/accounts?merchant_id="+m["id"].(string), nil, 200)
	if n := len(accts["data"].([]any)); n != 3 {
		fail("international accounts: %v", accts)
	}
	quote := call("GET", "/v1/investments/quotes/PETR4", nil, 200)
	ok("international accounts in USD, EUR and GBP; B3 quote PETR4 R$ %v (lot %v)", quote["last"], quote["lot"])
	// A withdrawal to the sandbox's sanctioned test address is refused before anything moves.
	if r := call("POST", "/v1/crypto/withdrawals", map[string]any{"merchant_id": m["id"], "asset": "USDT", "network": "ethereum",
		"address": "0x0000000000000000000000000000000000000bad", "amount": "1"}, 403); r["code"] != "address_refused" {
		fail("sanctions screening: %v", r)
	}
	// A payment from the sandbox's sanctioned sender is held for compliance, not settled.
	hpi := call("POST", "/v1/payment-intents", map[string]any{"merchant_id": m["id"], "amount": 2000, "channel": "crypto"}, 201)
	call("POST", "/v1/payment-intents/"+hpi["id"].(string)+"/confirm", map[string]any{"payment_method_type": "crypto", "asset": "USDT", "network": "tron"}, 200)
	if held := call("POST", "/v1/sandbox/crypto/payments/"+hpi["id"].(string), map[string]any{"from": "TSanctionedTestAddressForSandbox12"}, 200); held["status"] != "processing" {
		fail("a sanctioned sender's payment: %v", held)
	}
	if cs, _ := call("GET", "/v1/compliance/cases", nil, 200)["data"].([]any); len(cs) != 1 || cs[0].(map[string]any)["reason"] != "sanctions_hit" {
		fail("the held payment's compliance case: %v", cs)
	}
	// This month's DeCripto, written by the operator command as it would be filed.
	dc := filepath.Join(dir, "decripto.txt")
	cli("decripto", "-month", time.Now().In(brt).Format("2006-01"), "-out", dc)
	file, _ := os.ReadFile(dc)
	if !strings.HasPrefix(string(file), "0000|22222222000191|") || !strings.Contains(string(file), "\r\n0350|") || !strings.Contains(string(file), "\r\n9999|1|50,00|") {
		fail("decripto:\n%s", file)
	}
	ok("sanctioned address refused; a sanctioned sender's payment held for compliance; DeCripto written (%d lines)", strings.Count(string(file), "\r\n"))

	resp, err = http.Get("http://" + metricsAddr + "/metrics")
	if err != nil {
		fail("metrics: %v", err)
	}
	scrape, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, want := range []string{`goonerspay_card_authorizations_total{outcome="approved"} 4`, `goonerspay_card_authorizations_total{outcome="pin_required"} 1`,
		`goonerspay_disputes_open{status="represented"} 1`, "goonerspay_disputes_unfiled 0", "goonerspay_safeguarding_headroom_centavos",
		`goonerspay_test_sale_age_seconds{route="sponsor",site="sponsor-0"}`, `goonerspay_card_sale_own_seconds_count`} {
		if !strings.Contains(string(scrape), want) {
			fail("metrics lack %s:\n%s", want, scrape)
		}
	}
	ok("/metrics exposes authorizations, open disputes, safeguarding headroom and the test sales' age")

	cli("verify-ledger")
	ok("ledger invariants L1–L6 hold")
	fmt.Println("SMOKE OK")
}
