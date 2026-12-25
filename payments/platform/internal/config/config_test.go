package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func base() *Config {
	k := make([]byte, 32)
	return &Config{Env: Sandbox, DatabaseURL: "postgres://x", VaultKEK: k, VaultFingerprintKey: k, CardDataDevKey: k,
		Routes: []Route{{Name: "sponsor", Addrs: []string{"127.0.0.1:8583"}, Dialect: "generic-1987-ascii"}}}
}

func TestSandboxAcceptsSimulators(t *testing.T) {
	if err := base().Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestCertificationNeedsTLSAndVerifiedDialects(t *testing.T) {
	c := base()
	c.Env = Certification
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "TLS") {
		t.Fatalf("plain TCP accepted outside the sandbox: %v", err)
	}
	c.Routes[0].TLS = &TLSFiles{CA: "ca.pem"}
	c.Routes[0].Dialect = "visa-base1-template"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "dialect") {
		t.Fatalf("template dialect accepted: %v", err)
	}
	c.Routes[0].Dialect, c.Routes[0].DialectFile = "", "/etc/platform/visa-base1.json"
	c.BootstrapCapital = 1
	if err := c.Validate(); err == nil {
		t.Fatal("sandbox capital accepted in certification")
	}
	c.BootstrapCapital = 0
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "PUBLIC_API_URL") {
		t.Fatalf("no public URL accepted outside the sandbox: %v", err)
	}
	c.PublicURL = "http://api.goonerspay.example"
	if err := c.Validate(); err == nil {
		t.Fatal("a plain-http public URL accepted outside the sandbox")
	}
	c.PublicURL = "https://api.goonerspay.example"
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestProductionRefusesSoftwareKeys(t *testing.T) {
	c := base()
	c.Env = Production
	c.PublicURL = "https://api.goonerspay.example"
	c.Routes[0].TLS = &TLSFiles{CA: "ca.pem"}
	c.Routes[0].DialectFile = "/etc/platform/sponsor.json"
	c.ReceiptsSecret = make([]byte, 32)
	for _, step := range []struct {
		want string
		fix  func(*Config)
	}{
		{"KEK_PROVIDER", func(c *Config) {
			c.KEKProvider, c.KEKKeyID, c.AWSRegion = "aws-kms", "alias/goonerspay-vault", "sa-east-1"
		}},
		{"VAULT_KEK_HEX", func(c *Config) { c.VaultKEK = nil }},
		{"development card decryptor", func(c *Config) { c.CardDataDevKey, c.CardDataPINKey = nil, make([]byte, 16) }},
		{"CARDDATA_PIN_KEY_HEX", func(c *Config) { c.CardDataPINKey = nil }},
		{"CARDDATA_HSM_KEY_ARN", func(c *Config) { c.CardDataHSMKeyARN = "arn:aws:payment-cryptography:sa-east-1:111122223333:key/bdk" }},
		{"in process memory: use the signer", func(c *Config) { c.ReceiptsSecret, c.InboxSecret = nil, make([]byte, 32) }},
		{"in process memory: use the signer", func(c *Config) { c.InboxSecret = nil }},
		{"SIGNER_URL", func(c *Config) {
			productionSigner(c)
			c.TerminalCACert, c.TerminalCAKey = "terminal-ca.pem", "terminal-ca.key"
		}},
		{"TERMINAL_CA_KMS_KEY_ID", func(c *Config) { c.TerminalCAKey, c.TerminalCAKMSKeyID = "", "alias/goonerspay-terminal-ca" }},
		{"OPERATOR_OIDC_ISSUER", func(c *Config) {
			c.Operators = OperatorSSO{Issuer: "https://accounts.google.com", ClientID: "ops.apps.googleusercontent.com"}
		}},
		{"OPERATOR_OIDC_DOMAINS", func(c *Config) { c.Operators.Domains = []string{"goonerspay.com.br"} }},
		{"AUDIT_EXPORT_BUCKET", func(c *Config) { c.AuditExportBucket = "goonerspay-audit" }},
		{"KYB_REGISTRY", func(c *Config) { c.KYBRegistry = "brasilapi" }},
		{"SANCTIONS_LISTS", func(c *Config) { c.SanctionsLists = []string{"/etc/platform/sdn.csv"} }},
		{"registers receivables", func(c *Config) {
			c.RegistrarURL, c.PlatformDocument = "https://registrar-adapter.internal", "99999999000191"
		}},
		{"device attestation", func(c *Config) {
			c.AppAttestRoots, c.AppAttestAppID = "/etc/platform/apple-app-attest-root.pem", "ABCDE12345.br.com.gooners.pay"
			c.AndroidAttestationRoots = "/etc/platform/google-attestation-roots.pem"
			c.RiskMode, c.AndroidAttestationStatus = "off", "off"
		}},
		{"status list", func(c *Config) { c.AndroidAttestationStatus = "https://android.googleapis.com/attestation/status" }},
		{"PIX_BASE_URL", func(c *Config) { productionPix(c); c.PayoutBaseURL, c.Relays, c.ClaimBase = "", nil, "" }},
		{"PAYOUT_BASE_URL", func(c *Config) { c.PayoutBaseURL = "https://psp.example/pagamentos" }},
		{"RELAYS", func(c *Config) { c.Relays = []string{"relay.goonerspay.com.br"} }},
		{"RELAYS", func(c *Config) {
			c.Relays, c.RootMirrors = []string{"wss://relay.goonerspay.com.br"}, []string{"wss://relay.goonerspay.com.br"}
		}},
		{"TRANSPARENCY_MIRRORS", func(c *Config) { c.RootMirrors = []string{"ws://relay.example"} }},
		{"TRANSPARENCY_MIRRORS", func(c *Config) { c.RootMirrors = []string{"wss://relay.example"} }},
		{"RECEIPT_CLAIM_BASE", func(c *Config) { c.ClaimBase = "https://r.goonerspay.com.br/c" }},
		{"fraud shield", func(c *Config) { c.RiskMode = "shadow" }},
	} {
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), step.want) {
			t.Fatalf("want an error about %q, got %v", step.want, err)
		}
		step.fix(c)
	}
	// With the KMS, the payment HSM and the signer, production starts.
	if err := c.Validate(); err != nil {
		t.Fatalf("a complete production configuration refused: %v", err)
	}
}

// productionKeys sets the three key adapters production requires.
func productionKeys(c *Config) {
	c.KEKProvider, c.KEKKeyID, c.AWSRegion, c.VaultKEK = "aws-kms", "alias/goonerspay-vault", "sa-east-1", nil
	c.CardDataDevKey, c.CardDataHSMKeyARN = nil, "arn:aws:payment-cryptography:sa-east-1:111122223333:key/bdk"
	c.ReceiptsSecret, c.TransparencySecret = nil, nil
	productionSigner(c)
}

func productionSigner(c *Config) {
	c.SignerURL, c.SignerTLS = "https://signer.internal:8446", &TLSFiles{CA: "signer-ca.pem", Cert: "platform.pem", Key: "platform.key"}
}

// productionPix fills the PSP, payout, relay and claim-page settings production requires,
// and the onboarding ones: the KYB registry and the sanctions lists.
func productionPix(c *Config) {
	tls := &TLSFiles{CA: "psp-ca.pem", Cert: "c.pem", Key: "k.pem"}
	c.PixBaseURL, c.PixTLS, c.PixClientID, c.PixKey = "https://psp.example/api/v2", tls, "client", "12345678000195"
	c.PixWebhookAddr, c.PixWebhookTLS = ":8443", tls
	c.PayoutBaseURL, c.Relays, c.ClaimBase = "https://psp.example/pagamentos", []string{"wss://relay.goonerspay.com.br"}, "https://r.goonerspay.com.br/c"
	c.KYBRegistry, c.SanctionsLists = "brasilapi", []string{"/etc/platform/sdn.csv"}
	c.Operators = OperatorSSO{Issuer: "https://login.microsoftonline.com/tenant/v2.0", ClientID: "operators-cli", Domains: []string{"goonerspay.com.br"}}
	c.AuditExportBucket = "goonerspay-audit"
}

func TestProductionDigitalAssetsNeedAuthorization(t *testing.T) {
	prod := func() *Config {
		c := base()
		productionPix(c)
		c.Env, c.PublicURL = Production, "https://api.goonerspay.example"
		c.Routes[0].TLS, c.Routes[0].DialectFile = &TLSFiles{CA: "ca.pem"}, "/etc/platform/sponsor.json"
		productionKeys(c)
		c.RegistrarURL, c.PlatformDocument = "https://registrar.internal", "99999999000191"
		c.AppAttestRoots, c.AppAttestAppID, c.AndroidAttestationRoots = "a.pem", "T.app", "g.pem"
		return c
	}
	for want, mod := range map[string]func(*Config){
		"do not run in production": func(c *Config) { c.Exchanges = []string{"sandbox"} },
		"CRYPTO_AUTHORIZATION":     func(c *Config) { c.Exchanges = []string{"binance"} },
		"FX_AUTHORIZATION":         func(c *Config) { c.FXProvider = "wise" },
		"SANCTIONS_LISTS": func(c *Config) {
			c.Exchanges, c.CryptoAuthorization, c.SanctionsLists = []string{"binance"}, "SPSAV", nil
		},
		"REPORTING_URL": func(c *Config) {
			c.Exchanges, c.CryptoAuthorization, c.SanctionsLists = []string{"binance"}, "SPSAV", []string{"/etc/platform/sdn.csv"}
		},
		"SENDER_LOOKUP_URL": func(c *Config) {
			c.Exchanges, c.CryptoAuthorization, c.SanctionsLists, c.ReportingURL = []string{"binance"}, "SPSAV", []string{"/etc/platform/sdn.csv"}, "https://x.example"
			c.SenderLookups = map[string]string{"bitcoin": "https://esplora.internal"}
		},
		"TRAVEL_RULE_INBOUND_SECRET": func(c *Config) {
			c.Exchanges, c.CryptoAuthorization, c.SanctionsLists, c.ReportingURL = []string{"binance"}, "SPSAV", []string{"/etc/platform/sdn.csv"}, "https://x.example"
			c.SenderLookupURL, c.TravelRuleURL = "https://chain-analytics.internal/v1/senders", "https://travel-rule.internal"
		},
		"PLATFORM_LEI": func(c *Config) {
			c.Exchanges, c.CryptoAuthorization, c.SanctionsLists, c.ReportingURL = []string{"binance"}, "SPSAV", []string{"/etc/platform/sdn.csv"}, "https://x.example"
			c.SenderLookupURL, c.TravelRuleURL, c.TravelRuleSecret, c.PlatformLEI = "https://a.internal", "https://b.internal", "whsec_x", "506700GE1G29325QX364"
		},
	} {
		c := prod()
		mod(c)
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
	c := prod()
	c.Exchanges, c.CryptoAuthorization, c.FXProvider, c.FXAuthorization = []string{"binance"}, "SPSAV autorizada pelo BCB", "wise", "Banco parceiro de câmbio"
	c.ScreeningURL, c.ReportingURL, c.SanctionsLists = "https://screening.internal/v1/screen", "https://goonerspay.example", nil
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "SANCTIONS_LISTS") {
		t.Errorf("a provider's address screening alone leaves names unscreened: %v", err)
	}
	c.SanctionsLists = []string{"/etc/platform/sdn.csv"}
	c.SenderLookups = map[string]string{"bitcoin": "https://esplora.internal", "ethereum": "https://eth.internal", "polygon": "https://polygon.internal", "tron": "https://tron.internal"}
	c.TravelRuleURL, c.TravelRuleSecret, c.PlatformLEI = "https://travel-rule.internal", "whsec_x", "506700GE1G29325QX363"
	if err := c.Validate(); err != nil {
		t.Errorf("with the authorizations and the providers, production starts: %v", err)
	}
}

// The integrations report: the sandbox runs on simulators and is not ready for production; a
// platform with every provider configured is.
func TestIntegrationsReport(t *testing.T) {
	c := base()
	c.Exchanges, c.FXProvider = []string{"sandbox"}, "sandbox"
	is := c.Integrations()
	state := map[string]string{}
	for _, i := range is {
		state[i.Name] = i.State
		if len(i.Settings) == 0 || i.For == "" {
			t.Fatalf("%s: no settings or purpose", i.Name)
		}
	}
	if state["Scheme host (ISO 8583)"] != Simulated || state["Crypto exchanges"] != Simulated || state["FX provider"] != Simulated ||
		state["Pix PSP (API Pix)"] != Off || state["KEK (KMS)"] != Simulated || state["Payment HSM (card data)"] != Simulated || state["Signer (receipts and transparency keys)"] != Off || state["Travel rule network"] != Off {
		t.Fatalf("the sandbox: %v", state)
	}
	if Ready(is) {
		t.Fatal("the sandbox reported ready for production")
	}

	tls := &TLSFiles{CA: "ca.pem", Cert: "c.pem", Key: "k.pem"}
	p := &Config{Env: Production, Routes: []Route{{Name: "sponsor-a", Addrs: []string{"10.0.0.1:8583"}, TLS: tls, DialectFile: "/etc/visa.json"}},
		PixBaseURL: "https://pix.psp.example/api", PixTLS: tls, PixClientID: "id", PixKey: "12345678000195", PixWebhookAddr: ":8443", PixWebhookTLS: tls,
		PayoutBaseURL: "https://pix.psp.example/pagamentos", RegistrarURL: "https://registradora.example", PlatformDocument: "12345678000195",
		AppAttestRoots: "apple.pem", AppAttestAppID: "TEAM.br.com.gooners.pay", AndroidAttestationRoots: "google.pem",
		Exchanges: []string{"binance"}, BinanceKey: "k", BinanceSecret: "s", CryptoAuthorization: "BCB 519",
		SanctionsLists: []string{"https://lists.example/sdn.csv"}, SenderLookupURL: "https://chain.example", TravelRuleURL: "https://tr.example", TravelRuleSecret: "whsec_x",
		ReportingURL: "https://goonerspay.com.br", PublicURL: "https://api.goonerspay.com.br", KYBRegistry: "brasilapi",
		Operators:         OperatorSSO{Issuer: "https://accounts.google.com", ClientID: "ops", Group: "payments-ops"},
		AuditExportBucket: "goonerspay-audit",
		Relays:            []string{"wss://relay.goonerspay.com.br"}, ClaimBase: "https://r.goonerspay.com.br/c"}
	productionKeys(p)
	is = p.Integrations()
	for _, i := range is {
		if i.Production && i.State != Live {
			t.Fatalf("%s is %s: %s", i.Name, i.State, i.Detail)
		}
	}
	if !Ready(is) {
		t.Fatal("a platform with every provider and key adapter configured is not ready")
	}
	q := *p
	q.CardDataHSMKeyARN, q.CardDataBDK = "", []byte("0123456789abcdef")
	if Ready(q.Integrations()) {
		t.Fatal("ready with the BDK in memory")
	}

	// What the report used to get wrong: payouts without the API Pix connection they ride on,
	// a receipt QR without relays or with the placeholder claim page.
	p.PixBaseURL, p.Relays, p.ClaimBase = "", nil, "https://r.goonerspay.example/c"
	got := map[string]string{}
	for _, i := range p.Integrations() {
		got[i.Name] = i.State
	}
	if got["Pix payouts"] != Partial || got["Nostr relays"] != Off || got["Receipt claim page"] != Off || got["Payment links"] != Off {
		t.Fatalf("payouts %s, relays %s, claim page %s, links %s", got["Pix payouts"], got["Nostr relays"], got["Receipt claim page"], got["Payment links"])
	}
}

// Payment links begin at /l on a public host of the platform.
func TestPaymentLinkBase(t *testing.T) {
	for _, tc := range []struct {
		env, base string
		ok        bool
	}{
		{Sandbox, "", true}, {Sandbox, "http://localhost:8080/l", true}, {Sandbox, "https://pay.goonerspay.com.br/l", true},
		{Sandbox, "https://pay.goonerspay.com.br", false}, {Sandbox, "https://pay.goonerspay.com.br/links", false}, {Sandbox, "https://pay.goonerspay.com.br/l?x=1", false},
		{Sandbox, "ftp://pay.goonerspay.com.br/l", false}, {Sandbox, "pay.goonerspay.com.br/l", false}, {Sandbox, "https:///l", false},
	} {
		c := base()
		c.Env, c.LinkBase = tc.env, tc.base
		if err := c.Validate(); (err == nil) != tc.ok || err != nil && !strings.Contains(err.Error(), "PAYMENT_LINK_BASE") {
			t.Errorf("%s %q: %v", tc.env, tc.base, err)
		}
	}
	c := base()
	c.LinkBase = "https://pay.goonerspay.com.br/l"
	for _, i := range c.Integrations() {
		if i.Name == "Payment links" && (i.State != Live || i.Detail != c.LinkBase) {
			t.Fatalf("%+v", i)
		}
	}
}

// A route's test sale is checked when the program starts, not when the first one fails.
func TestTestSaleSettings(t *testing.T) {
	load := func(testSale string) (*Config, error) {
		file := filepath.Join(t.TempDir(), "routes.json")
		if err := os.WriteFile(file, []byte(`[{"name": "sponsor", "addrs": ["127.0.0.1:8583"], "dialect": "generic-1987-ascii", "schemes": ["visa"]`+testSale+`}]`), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DATABASE_URL", "postgres://x")
		t.Setenv("PLATFORM_ENV", "sandbox")
		t.Setenv("VAULT_KEK_HEX", strings.Repeat("ab", 32))
		t.Setenv("VAULT_FINGERPRINT_KEY_HEX", strings.Repeat("ab", 32))
		t.Setenv("CARDDATA_DEV_KEY_HEX", strings.Repeat("ab", 32))
		t.Setenv("ROUTES_FILE", file)
		return Load()
	}
	detail := func(c *Config) string {
		for _, i := range c.Integrations() {
			if i.Name == "Scheme host (ISO 8583)" {
				return i.Detail
			}
		}
		return ""
	}
	const good = `, "test_sale": {"pan": "4111111111111111", "expiry": "2912", "brand": "visa", "amount": 100, "merchant_id": "000000004127731", "mcc": "5999", "terminal_id": "TEST0001", "merchant_name": "Teste", "merchant_city": "Sao Paulo"}`
	c, err := load("")
	if err != nil || c.Routes[0].TestSale != nil || !strings.HasSuffix(detail(c), "; no test sale (test_sale) on sponsor") {
		t.Errorf("without one: %v; %q", err, detail(c))
	}
	if c, err = load(good); err != nil {
		t.Fatal(err)
	}
	if x := c.Routes[0].TestSale; x.Funding != "credit" || x.EntryMode != "071" || len(x.Expect) != 1 || x.Expect[0] != "00" || x.Amount != 100 || strings.Contains(detail(c), "test") {
		t.Errorf("%+v; %q", x, detail(c))
	}
	for change, want := range map[string]string{
		`"4111111111111111"|"4111111111111112"`: "pan", `"2912"|"2913"`: "expiry", `"2912"|"2900"`: "expiry", `"2912"|"12/29"`: "expiry", `"brand": "visa"|"brand": "elo"`: "brand", `"brand": "visa", |`: "brand",
		`"amount": 100|"amount": 10001`: "amount", `"amount": 100|"amount": -1`: "amount", `"amount": 100|"amount": 100, "funding": "voucher"`: "funding",
		`"amount": 100|"amount": 100, "entry_mode": "71"`: "entry_mode", `"amount": 100|"amount": 100, "emv": "9F2"`: "emv", `"amount": 100|"amount": 100, "expect": ["0"]`: "expect",
		`"000000004127731"|"0000000041277310"`: "merchant_id", `"000000004127731"|""`: "merchant_id", `"TEST0001"|"TEST00012"`: "terminal_id", `"5999"|"599"`: "mcc", `"Teste"|""`: "merchant_name", `"Sao Paulo"|""`: "merchant_city",
	} {
		from, to, _ := strings.Cut(change, "|")
		if !strings.Contains(good, from) {
			t.Fatal(from)
		}
		if _, err := load(strings.Replace(good, from, to, 1)); err == nil || !strings.Contains(err.Error(), "config: route sponsor: test_sale: ") || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", change, err)
		} else if strings.Contains(err.Error(), "4111") {
			t.Errorf("the message shows the card: %v", err)
		}
	}
	if _, err := load(strings.Replace(good, `"amount": 100`, `"amount": 0, "funding": "debit", "entry_mode": "051", "emv": "9F02", "expect": ["85", "00"]`, 1)); err != nil {
		t.Error(err)
	}
}

// Nostr addresses are looked up at https://<host>/.well-known/nostr.json: a plain host, by default the API's.
func TestNostrHost(t *testing.T) {
	for api, want := range map[string]string{
		"": "", "https://api.goonerspay.com.br": "api.goonerspay.com.br", "https://api.goonerspay.com.br/": "api.goonerspay.com.br",
		"https://goonerspay.com.br/api": "", "https://localhost:8443": "", "http://localhost": "",
	} {
		if got := plainHost(api); got != want {
			t.Errorf("%q: %q, want %q", api, got, want)
		}
	}
	c := base()
	if c.NostrHost = "goonerspay.com.br"; c.Validate() != nil {
		t.Error(c.Validate())
	}
	for _, host := range []string{"https://goonerspay.com.br", "goonerspay.com.br:443", "goonerspay.com.br/x", "GoonersPay.com.br", "a b"} {
		c := base()
		c.NostrHost = host
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "NOSTR_HOST") {
			t.Errorf("%q: %v", host, err)
		}
	}
}

// Production refuses to start without each connection the report marks required, so the
// report and the startup check cannot drift apart.
func TestProductionRequiresWhatTheReportRequires(t *testing.T) {
	tls := &TLSFiles{CA: "ca.pem", Cert: "c.pem", Key: "k.pem"}
	full := func() *Config {
		c := base()
		productionPix(c)
		c.Env, c.PublicURL = Production, "https://api.goonerspay.com.br"
		c.Routes[0].TLS, c.Routes[0].DialectFile = tls, "/etc/platform/sponsor.json"
		productionKeys(c)
		c.RegistrarURL, c.PlatformDocument = "https://registrar.internal", "99999999000191"
		c.AppAttestRoots, c.AppAttestAppID, c.AndroidAttestationRoots = "a.pem", "T.app", "g.pem"
		c.AndroidAttestationStatus = "https://android.googleapis.com/attestation/status"
		return c
	}
	if err := full().Validate(); err != nil {
		t.Fatalf("a complete configuration refused: %v", err)
	}
	if !Ready(full().Integrations()) {
		t.Fatal("a complete configuration reported not ready")
	}
	for name, unset := range map[string]func(*Config){
		"Pix PSP (API Pix)":  func(c *Config) { c.PixBaseURL = "" },
		"Pix payouts":        func(c *Config) { c.PayoutBaseURL = "" },
		"Nostr relays":       func(c *Config) { c.Relays = nil },
		"Receipt claim page": func(c *Config) { c.ClaimBase = "https://r.goonerspay.example/c" },
		"Public API (HTTPS)": func(c *Config) { c.PublicURL = "http://api.internal" },
		"KEK (KMS)":          func(c *Config) { c.KEKProvider, c.VaultKEK = "local", make([]byte, 32) },
		"Payment HSM (card data)": func(c *Config) {
			c.CardDataHSMKeyARN, c.CardDataBDK = "", make([]byte, 16)
		},
		"Signer (receipts and transparency keys)": func(c *Config) {
			c.SignerURL, c.SignerTLS, c.ReceiptsSecret = "", nil, make([]byte, 32)
		},
		"KYB registry (Receita Federal CNPJ data)": func(c *Config) { c.KYBRegistry = "sandbox" },
		"Sanctions screening":                      func(c *Config) { c.SanctionsLists = nil },
		"Operator identity (SSO)":                  func(c *Config) { c.Operators.Domains = nil },
		"Audit copies (WORM)":                      func(c *Config) { c.AuditExportBucket = "" },
	} {
		c := full()
		unset(c)
		var required bool
		for _, i := range c.Integrations() {
			if i.Name == name {
				required = i.Production && i.State != Live
			}
		}
		if !required {
			t.Errorf("%s: the report does not flag it", name)
		}
		if err := c.Validate(); err == nil {
			t.Errorf("%s: production starts without it", name)
		}
	}
}

// The terminal CA: its certificate and exactly one key, a KMS key needing its region.
func TestTerminalCASettings(t *testing.T) {
	for _, tc := range []struct {
		cert, key, kms, region, want string
	}{
		{"", "", "", "", ""},
		{"ca.pem", "ca.key", "", "", ""},
		{"ca.pem", "", "alias/terminal-ca", "sa-east-1", ""},
		{"", "ca.key", "", "", "TERMINAL_CA_CERT"},
		{"ca.pem", "", "", "", "set one"},
		{"ca.pem", "ca.key", "alias/terminal-ca", "sa-east-1", "set one"},
		{"ca.pem", "", "alias/terminal-ca", "", "AWS_REGION"},
	} {
		c := base()
		c.TerminalCACert, c.TerminalCAKey, c.TerminalCAKMSKeyID, c.AWSRegion = tc.cert, tc.key, tc.kms, tc.region
		err := c.Validate()
		if (tc.want == "" && err != nil) || (tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want))) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

// OpenTimestamps calendars are of no use without the blocks to check them against.
func TestOpenTimestampsSettings(t *testing.T) {
	c := base()
	c.OTSCalendars = []string{"https://calendar.example"}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "OTS_EXPLORER") {
		t.Fatalf("calendars without an explorer: %v", err)
	}
	c.OTSExplorer = "https://explorer.example/api"
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

// The network's PIN key goes where the readers' BDK is: in memory beside an in-memory BDK, or in
// the payment HSM beside the HSM's BDK.
func TestPINKeyFollowsTheBDK(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(*Config)
		want string
	}{
		{"a short key", func(c *Config) { c.CardDataPINKey = make([]byte, 8) }, "double-length"},
		{"in memory beside the HSM", func(c *Config) {
			c.CardDataHSMKeyARN, c.AWSRegion, c.CardDataPINKey = "arn:aws:payment-cryptography:sa-east-1:111122223333:key/bdk", "sa-east-1", make([]byte, 16)
		}, "CARDDATA_PIN_KEY_ARN"},
		{"in the HSM with no BDK there", func(c *Config) {
			c.CardDataPINKeyARN = "arn:aws:payment-cryptography:sa-east-1:111122223333:key/pek"
		}, "CARDDATA_HSM_KEY_ARN"},
		{"in memory beside the in-memory BDK", func(c *Config) { c.CardDataBDK, c.CardDataPINKey = make([]byte, 16), make([]byte, 16) }, ""},
		{"in the HSM beside its BDK", func(c *Config) {
			c.CardDataHSMKeyARN, c.AWSRegion = "arn:aws:payment-cryptography:sa-east-1:111122223333:key/bdk", "sa-east-1"
			c.CardDataPINKeyARN = "arn:aws:payment-cryptography:sa-east-1:111122223333:key/pek"
		}, ""},
	} {
		cfg := base()
		c.set(cfg)
		err := cfg.Validate()
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	cfg := base()
	state := func() string {
		for _, i := range cfg.Integrations() {
			if i.Name == "Payment HSM (online PIN)" {
				return i.State
			}
		}
		return "missing"
	}
	if s := state(); s != Off {
		t.Errorf("no PIN key: %s", s)
	}
	cfg.CardDataPINKey = make([]byte, 16)
	if s := state(); s != Simulated {
		t.Errorf("PIN key in memory: %s", s)
	}
	cfg.CardDataPINKey, cfg.CardDataPINKeyARN = nil, "arn:aws:payment-cryptography:sa-east-1:111122223333:key/pek"
	if s := state(); s != Live {
		t.Errorf("PEK in the HSM: %s", s)
	}
}

// The back-office signs operators in at their identity provider with its own web client, at
// an https address (localhost while developing): its session cookie is Secure.
func TestBackOfficeSettings(t *testing.T) {
	sso := OperatorSSO{Issuer: "https://accounts.google.com", ClientID: "ops-cli", Domains: []string{"goonerspay.com.br"}}
	for _, tc := range []struct {
		name string
		set  func(*Config)
		want string
	}{
		{"off", func(*Config) {}, ""},
		{"complete", func(c *Config) { c.OpsPublicURL, c.OpsClientID = "https://ops.goonerspay.example", "ops-web" }, ""},
		{"localhost while developing", func(c *Config) { c.OpsPublicURL, c.OpsClientID = "http://localhost:8090", "ops-web" }, ""},
		{"no identity provider", func(c *Config) {
			c.Operators, c.OpsPublicURL, c.OpsClientID = OperatorSSO{}, "https://ops.goonerspay.example", "ops-web"
		}, "OPERATOR_OIDC_ISSUER"},
		{"no web client", func(c *Config) { c.OpsPublicURL = "https://ops.goonerspay.example" }, "OPS_OIDC_CLIENT_ID"},
		{"no public address", func(c *Config) { c.OpsClientID = "ops-web" }, "OPS_PUBLIC_URL"},
		{"plain http elsewhere", func(c *Config) { c.OpsPublicURL, c.OpsClientID = "http://ops.internal", "ops-web" }, "https://"},
		{"a look-alike of localhost", func(c *Config) { c.OpsPublicURL, c.OpsClientID = "http://localhost.evil.example", "ops-web" }, "https://"},
		{"TLS without a key", func(c *Config) {
			c.OpsPublicURL, c.OpsClientID, c.OpsTLS = "https://ops.goonerspay.example", "ops-web", &TLSFiles{Cert: "ops.pem"}
		}, "OPS_TLS_KEY"},
	} {
		c := base()
		c.Operators = sso
		if tc.name != "off" {
			c.OpsAddr = ":8090"
		}
		tc.set(c)
		err := c.Validate()
		if (tc.want == "" && err != nil) || (tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want))) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	// Production: https and a confidential client.
	c := base()
	productionPix(c)
	c.Env, c.PublicURL = Production, "https://api.goonerspay.com.br"
	c.Routes[0].TLS, c.Routes[0].DialectFile = &TLSFiles{CA: "ca.pem", Cert: "c.pem", Key: "k.pem"}, "/etc/platform/sponsor.json"
	productionKeys(c)
	c.RegistrarURL, c.PlatformDocument = "https://registrar.internal", "99999999000191"
	c.AppAttestRoots, c.AppAttestAppID, c.AndroidAttestationRoots = "a.pem", "T.app", "g.pem"
	c.AndroidAttestationStatus = "https://android.googleapis.com/attestation/status"
	if err := c.Validate(); err != nil {
		t.Fatalf("production without the back-office: %v", err)
	}
	c.OpsAddr, c.OpsClientID, c.OpsPublicURL = ":8090", "ops-web", "http://localhost:8090"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "https://") {
		t.Fatalf("production back-office on http: %v", err)
	}
	c.OpsPublicURL = "https://ops.goonerspay.example"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "OPS_OIDC_CLIENT_SECRET") {
		t.Fatalf("production back-office as a public client: %v", err)
	}
	c.OpsClientSecret = "from-the-secret-manager"
	if err := c.Validate(); err != nil {
		t.Fatalf("a complete production back-office: %v", err)
	}
	var b Integration
	for _, i := range c.Integrations() {
		if i.Name == "Back-office (operators' web UI)" {
			b = i
		}
	}
	if b.State != Live || b.Detail != "https://ops.goonerspay.example" || b.Production {
		t.Fatalf("%+v", b)
	}
}
