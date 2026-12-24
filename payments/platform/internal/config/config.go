// Package config loads the platform configuration from environment variables and a routes
// file, and enforces what each environment may run with.
//
// Environments:
//
//	sandbox        simulators, development keys and plain TCP are allowed
//	certification  real counterparties' test environments (scheme test hosts, the bank's
//	               Pix homologation): TLS everywhere and verified dialects only
//	production     additionally refuses every software-only key holder (local KEK, the
//	               development card decryptor, an in-process receipts key): those must be
//	               HSM / enclave adapters (docs/04 §4.2)
package config

import (
	"cmp"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/pan"
	"github.com/monolito123/Gooners/payments/platform/internal/pricing"
	"github.com/monolito123/Gooners/payments/platform/internal/risk"
	"github.com/monolito123/Gooners/payments/platform/internal/taxid"
	"github.com/monolito123/Gooners/payments/platform/internal/travelrule"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// Environments.
const (
	Sandbox       = "sandbox"
	Certification = "certification"
	Production    = "production"
)

// TLSFiles names PEM files.
type TLSFiles struct {
	CA         string `json:"ca"`
	Cert       string `json:"cert"`
	Key        string `json:"key"`
	ServerName string `json:"server_name,omitempty"`
}

// Route is one scheme or sponsor connection (routes file).
type Route struct {
	Name          string    `json:"name"`
	Dialect       string    `json:"dialect,omitempty"`      // embedded dialect name
	DialectFile   string    `json:"dialect_file,omitempty"` // dialect JSON from the licensed spec
	Addrs         []string  `json:"addrs"`                  // one per site
	TLS           *TLSFiles `json:"tls,omitempty"`
	AcquirerID    string    `json:"acquirer_id"`
	Schemes       []string  `json:"schemes"`
	FeeBps        int64     `json:"fee_bps"`
	FixedCents    int64     `json:"fixed_cents"`
	PerAttempt    int64     `json:"per_attempt_cents"`
	ApprovalPrior float64   `json:"approval_prior"`
	SignOn        *bool     `json:"sign_on,omitempty"`
	EchoSeconds   int       `json:"echo_seconds,omitempty"`
	TestSale      *TestSale `json:"test_sale,omitempty"` // made through each address every minute
}

// TestSale is a sale made only to see that a route works, and undone at once (docs/04 §5.3): with a
// test card of the scheme or the sponsor, never with anybody's own. The scheme and the sponsor say
// which card, merchant and terminal numbers to use, and what they answer.
type TestSale struct {
	PAN        string   `json:"pan"`
	Expiry     string   `json:"expiry"` // YYMM
	Brand      string   `json:"brand"`
	Funding    string   `json:"funding,omitempty"`    // credit (the default), debit or prepaid
	EntryMode  string   `json:"entry_mode,omitempty"` // DE 22; 071, contactless, by default
	Track2     string   `json:"track2,omitempty"`     // DE 35
	EMV        string   `json:"emv,omitempty"`        // DE 55, hex
	Amount     int64    `json:"amount"`               // centavos; 0 only asks whether the card is good
	Expect     []string `json:"expect,omitempty"`     // the response codes (DE 39) of a route that works; 00 by default
	MerchantID string   `json:"merchant_id"`          // DE 42
	MCC        string   `json:"mcc"`                  // DE 18
	TerminalID string   `json:"terminal_id"`          // DE 41
	Name       string   `json:"merchant_name"`        // DE 43
	City       string   `json:"merchant_city"`        // DE 43
}

func (t *TestSale) check(r Route) error {
	switch {
	case !pan.Valid(t.PAN):
		return errors.New("pan is not a card number")
	case !digits(t.Expiry, 4) || t.Expiry[2:] < "01" || t.Expiry[2:] > "12":
		return errors.New("expiry is YYMM")
	case t.Brand == "" || len(r.Schemes) > 0 && !slices.Contains(r.Schemes, t.Brand):
		return errors.New("brand is one of the route's schemes")
	case t.Funding != "credit" && t.Funding != "debit" && t.Funding != "prepaid":
		return errors.New("funding is credit, debit or prepaid")
	case !digits(t.EntryMode, 3):
		return errors.New("entry_mode is three digits (DE 22)")
	case t.Amount < 0 || t.Amount > 10_000:
		return errors.New("amount is in centavos: at most 10000, or 0 to ask only whether the card is good")
	case slices.ContainsFunc(t.Expect, func(code string) bool { return len(code) != 2 }):
		return errors.New("expect is a list of two-character response codes (DE 39)")
	case t.MerchantID == "" || len(t.MerchantID) > 15 || t.TerminalID == "" || len(t.TerminalID) > 8 || !digits(t.MCC, 4):
		return errors.New("merchant_id (up to 15 characters), terminal_id (up to 8) and mcc (4 digits) are required")
	case t.Name == "" || t.City == "":
		return errors.New("merchant_name and merchant_city are required")
	}
	if _, err := hex.DecodeString(t.EMV); err != nil {
		return errors.New("emv is DE 55 in hex")
	}
	return nil
}

func digits(s string, n int) bool {
	return len(s) == n && strings.Trim(s, "0123456789") == ""
}

// OperatorSSO is how operators are identified (cmd/platform/operator.go): the identity
// provider's issuer and the operators' client (OPERATOR_OIDC_CLIENT_SECRET only for providers
// that want one even for the device grant), and who may operate: e-mail domains, a group.
type OperatorSSO struct {
	Issuer, ClientID, ClientSecret string
	Domains                        []string
	Group                          string
	Production                     bool
}

// ReadOperatorSSO reads the operator identity settings alone: operator commands need no other
// configuration.
func ReadOperatorSSO() OperatorSSO {
	var domains []string
	for _, d := range strings.Split(os.Getenv("OPERATOR_OIDC_DOMAINS"), ",") {
		if d = strings.ToLower(strings.TrimSpace(d)); d != "" {
			domains = append(domains, d)
		}
	}
	return OperatorSSO{Issuer: os.Getenv("OPERATOR_OIDC_ISSUER"), ClientID: os.Getenv("OPERATOR_OIDC_CLIENT_ID"), ClientSecret: os.Getenv("OPERATOR_OIDC_CLIENT_SECRET"),
		Domains: domains, Group: os.Getenv("OPERATOR_OIDC_GROUP"), Production: os.Getenv("PLATFORM_ENV") == Production}
}

// Config is the complete configuration.
type Config struct {
	Env         string
	DatabaseURL string
	AcquirerID  string

	HTTPAddr     string    // partner and merchant API
	HTTPTLS      *TLSFiles // optional; usually TLS ends at the edge
	TerminalAddr string    // mutual-TLS listener for terminals
	// TerminalPublicURL is that listener's https address as terminals reach it
	// (PUBLIC_TERMINAL_URL): returned with each certificate, so a phone's app learns where
	// to send its card sales.
	TerminalPublicURL string
	TerminalTLS       *TLSFiles // CA = terminal CA
	PixWebhookAddr    string    // mutual-TLS listener for the PSP's webhooks
	PixWebhookTLS     *TLSFiles // CA = the PSP's client CA
	MetricsAddr       string    // internal listener for GET /metrics (Prometheus); empty disables it

	Routes             []Route
	CardPresentTimeout time.Duration

	PixBaseURL, PixTokenURL, PixClientID, PixClientSecret, PixKey string
	PixTLS                                                        *TLSFiles
	PixWebhookPublicURL                                           string
	PayoutBaseURL                                                 string

	VaultKEK, VaultFingerprintKey, CardDataDevKey, ReceiptsSecret []byte
	// InboxSecret is the key that writes to merchants on Nostr (docs/03 §5), in the sandbox; the
	// signer holds it elsewhere.
	InboxSecret        []byte
	TransparencySecret []byte // signs the daily public roots (kind 7715) and the audit trail's heads (7716)

	// Key custody (integration/hsm.md). KEKProvider is local (VAULT_KEK_HEX: the sandbox), aws-kms
	// or gcp-kms, with KEKKeyID. Card data from terminals: the phones' development format
	// (CARDDATA_DEV_KEY_HEX), readers' TDES DUKPT with the BDK in memory (CARDDATA_BDK_HEX: the
	// sandbox and certification), or DUKPT in AWS Payment Cryptography (CARDDATA_HSM_KEY_ARN).
	// Online PIN blocks are translated to the PIN key the acquirer shares with the network: in
	// the payment HSM (CARDDATA_PIN_KEY_ARN, a PEK) or, beside the in-memory BDK, in memory
	// (CARDDATA_PIN_KEY_HEX). SignerURL is the signer service that holds the receipts and
	// transparency keys; SignerTLS is the platform's client certificate and the signer's CA.
	KEKProvider, KEKKeyID, AWSRegion string
	CardDataBDK, CardDataPINKey      []byte
	CardDataHSMKeyARN                string
	CardDataPINKeyARN                string
	SignerURL                        string
	SignerTLS                        *TLSFiles

	// Terminal CA (docs/05 §2.4): signs terminals' client certificates from their CSRs.
	// TerminalCACert is its certificate (also in TERMINAL_TLS_CA, so the terminal listener
	// accepts what it signs); its key is a PEM file outside production (TerminalCAKey) or an
	// AWS KMS ECC_NIST_P256 signing key (TerminalCAKMSKeyID). Unset: an external terminal PKI
	// issues certificates and terminals are registered by their SHA-256.
	TerminalCACert, TerminalCAKey, TerminalCAKMSKeyID string

	// Partner tokens (docs/02 §3.1): the public TLS listener asks clients for a certificate
	// (HTTP_TLS_CLIENT_CERTS=request) so certificate-bound tokens can be issued and checked;
	// behind a TLS-terminating proxy, ClientCertHeader carries it (with TRUST_PROXY).
	HTTPRequestClientCerts bool
	ClientCertHeader       string
	TransparencyPadTo      int // log padding granularity; 0 = 4096

	// Device attestation (docs/05 §2.4, §3.6). Configuring either set of roots turns on strict
	// attestation: devices must prove they are the genuine app on genuine hardware.
	AppAttestRoots, AppAttestAppID          string // PEM file of Apple's App Attestation Root CA; TEAMID.bundle
	AppAttestProduction                     bool
	AndroidAttestationRoots, AndroidPackage string   // PEM file of Google's hardware attestation roots; application ID
	AndroidSigningDigests                   [][]byte // SHA-256 of the app signing certificates
	// PlayIntegrity (PLAY_INTEGRITY=on) has Google decode the integrity token each Android
	// card sale carries (Google credentials from the environment); PlayIntegrityStrong asks for
	// MEETS_STRONG_INTEGRITY.
	PlayIntegrity, PlayIntegrityStrong bool
	// AndroidAttestationStatus is where Google's certificate status list is read (URL or
	// file); "off" skips the check (refused in production).
	AndroidAttestationStatus string

	// Receivables registrar (docs/07 §1.6): an adapter speaking internal/registrar's JSON
	// contract. The sandbox runs an in-memory registrar when it is not set.
	RegistrarURL     string
	PlatformDocument string // the platform's CNPJ, beneficiary of its assignments
	// Digital assets and international accounts (docs/09). Exchanges lists the crypto venues
	// (binance, kraken, coinbase; the sandbox runs its own). FXProvider is wise; the sandbox
	// runs its own. BrokerURL is a B3 broker adapter (the sandbox runs its own broker).
	Exchanges                                      []string
	BinanceKey, BinanceSecret                      string
	KrakenKey, KrakenSecret                        string
	KrakenWithdrawKeys                             map[string]string
	CoinbaseKeyName, CoinbaseKeyPEM                string
	FXProvider, WiseToken, WiseProfile, WiseURL    string
	BrokerURL, BrokerToken, BrokerName, BrapiToken string
	// CryptoAuthorization and FXAuthorization name what lets the platform offer them in
	// production: its own BCB authorization or the licensed partner it acts for.
	CryptoAuthorization, FXAuthorization                                      string
	CryptoFeeBps, CryptoSpreadBps, FXFeeBps, FXSpreadBps, IOFOutBps, IOFInBps int
	// SanctionsLists are sanctions lists (paths or https URLs: OFAC's SDN.CSV, which holds
	// names and addresses, or one address per line); ScreeningURL is a screening provider's
	// adapter. New merchants' names are screened at KYB (docs/04 §2.5), and crypto withdrawals,
	// deposit senders and travel-rule names against them (docs/09 §6.1).
	SanctionsLists               []string
	ScreeningURL, ScreeningToken string
	// KYB (docs/04 §2.5). KYBRegistry is where new merchants' CNPJ registrations are read:
	// brasilapi (BrasilAPI's open Receita Federal data, or the server at KYBRegistryURL with
	// the same answer, such as a self-hosted minhareceita) or sandbox (test companies).
	// KYBAutoApprove (KYB_AUTO_APPROVE=on) activates a merchant whose check comes back
	// approved; otherwise an operator does, with the result in hand.
	KYBRegistry, KYBRegistryURL string
	KYBAutoApprove              bool
	// Operators are identified through the company's identity provider (OpenID Connect).
	Operators OperatorSSO
	// The back-office (internal/backoffice): its listener (OPS_ADDR, off when empty), its
	// address as operators' browsers reach it (OPS_PUBLIC_URL; the redirect URI registered at
	// the provider is that plus /ops/callback), its own web client at the provider
	// (OPS_OIDC_CLIENT_ID and OPS_OIDC_CLIENT_SECRET: the authorization code grant) and,
	// optionally, TLS on the listener (OPS_TLS_CERT/KEY; with OPS_TLS_CA, client
	// certificates from that CA are required: operators' managed devices).
	OpsAddr, OpsPublicURL        string
	OpsClientID, OpsClientSecret string
	OpsTLS                       *TLSFiles
	// TSAURLs are the RFC 3161 time-stamping authorities that date each daily transparency
	// root (an ICP-Brasil ACT, DigiCert, Sectigo...); TSARoots is a PEM bundle of their roots
	// (empty: the system's roots).
	TSAURLs  []string
	TSARoots string
	// OTSCalendars are the OpenTimestamps calendars that date the same roots in Bitcoin, and
	// OTSExplorer the Esplora API their blocks are read from (your own node's, or a public one).
	OTSCalendars []string
	OTSExplorer  string
	// The audit trail's hourly copies (integration point 33): an S3 bucket created with Object
	// Lock (AWS_REGION), a key prefix, and an endpoint only for S3-compatible stores.
	AuditExportBucket, AuditExportPrefix, AuditExportEndpoint string
	// ReportingName and ReportingURL identify the platform in the DeCripto (record 0000).
	ReportingName, ReportingURL string
	// SenderLookups find who sent each crypto deposit, per network (docs/09 §6.5): an
	// Esplora URL for bitcoin, JSON-RPC nodes for ethereum and polygon, a full node's HTTP
	// API for tron. SenderLookupURL is a provider's adapter for the networks left (and
	// solana). Without a lookup for a network, its deposits are held for compliance.
	SenderLookups                      map[string]string
	TronAPIKey                         string
	SenderLookupURL, SenderLookupToken string
	// TravelRuleURL is the travel-rule network's adapter (docs/09 §6.6); TravelRuleSecret
	// ("whsec_…") verifies the messages it posts in. TravelRuleThreshold (centavos; 0 = every
	// withdrawal) and TravelRuleReview (deposits without originator data) set the values.
	TravelRuleURL, TravelRuleToken, TravelRuleSecret string
	// DisputeAlertsSecret verifies the pre-dispute alerts (Ethoca, Verifi) the alerts
	// provider's adapter posts to the platform.
	DisputeAlertsSecret                   string
	TravelRuleThreshold, TravelRuleReview int64
	// TravelRuleRetention is how long the travel rule's personal data is kept (default ten years).
	TravelRuleRetention time.Duration
	// PlatformLEI is the platform's Legal Entity Identifier, when it has one.
	PlatformLEI string
	// RiskMode is how the fraud shield acts (docs/07 §3): enforce, shadow or off.
	RiskMode string
	// Advances bounds what is advanced to merchants (docs/07 §1.4).
	Advances AdvanceSettings
	// RebindHold is how long money may not leave a merchant after its root key was replaced
	// (docs/03 §4.4). Zero is the default, 24 hours.
	RebindHold time.Duration
	Relays     []string
	// RelaysPublic are the relay addresses customers' browsers use (NIP-05, the claim page),
	// when the platform publishes through private ones; the same as Relays by default.
	RelaysPublic []string
	// RootMirrors are public relays that somebody else runs, which get the daily transparency
	// roots and the hourly heads of the audit trail too: the platform cannot take back what is on
	// them (docs/03 §6.6).
	RootMirrors []string
	// FormerTransparencyKeys (hex) signed the roots and heads from before the key was changed.
	FormerTransparencyKeys []string
	ClaimBase              string
	// LinkBase is where payment links begin (docs/02 §4.8): /l on a public host of the platform.
	LinkBase string
	// NostrHost is what follows the @ of the platform's and the shops' Nostr addresses (NIP-05,
	// docs/03 §4.5): a public host whose /.well-known/nostr.json reaches the platform.
	NostrHost string

	BootstrapTenant  string
	BootstrapCapital int64

	RatePerSecond, RateBurst, AuthFailuresPerMinute float64 // per replica; 0 = defaults
	TrustProxy                                      bool    // behind the edge: client IP from X-Forwarded-For
	MaxPaymentAmount                                int64   // centavos per payment intent; 0 = default
	PublicURL                                       string  // the API's external base URL; NIP-98 and DPoP sign it
}

// AdvanceSettings bound what is advanced to merchants. Unset, the service's defaults apply.
type AdvanceSettings struct {
	// Limits are each risk tier's exposure limit and rolling reserve; ReserveDays is how long
	// the reserve is held (docs/07 §1.4).
	Limits      pricing.Limits
	ReserveDays int
	// Programmes are the card schemes' monitoring thresholds for merchants (docs/01 §7.3).
	Programmes []risk.Programme
}

// ReadAdvances reads the settings that bound advances: the platform's, and the operator
// commands' that show them.
func ReadAdvances() (a AdvanceSettings, err error) {
	if v := os.Getenv("ADVANCE_LIMITS"); v != "" {
		if a.Limits, err = pricing.ParseLimits(v); err != nil {
			return a, fmt.Errorf("config: ADVANCE_LIMITS: %w", err)
		}
	}
	if v := os.Getenv("RESERVE_DAYS"); v != "" {
		if a.ReserveDays, err = strconv.Atoi(v); err != nil || a.ReserveDays < 1 || a.ReserveDays > 730 {
			return a, errors.New("config: RESERVE_DAYS is between 1 and 730")
		}
	}
	if v := os.Getenv("DISPUTE_THRESHOLDS"); v != "" {
		if a.Programmes, err = risk.ParseProgrammes(v); err != nil {
			return a, fmt.Errorf("config: DISPUTE_THRESHOLDS: %w", err)
		}
	}
	return a, nil
}

// list reads a comma-separated setting.
func list(name string) (out []string) {
	for _, v := range strings.Split(os.Getenv(name), ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func areRelays(urls []string, schemes ...string) bool {
	for _, r := range urls {
		if u, err := url.Parse(r); err != nil || u.Host == "" || !slices.Contains(schemes, u.Scheme) {
			return false
		}
	}
	return true
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func hexEnv(k string) ([]byte, error) {
	v := os.Getenv(k)
	if v == "" {
		return nil, nil
	}
	b, err := hex.DecodeString(v)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", k, err)
	}
	return b, nil
}

// localURL reports whether u is a plain-http address on this machine, where browsers keep
// Secure cookies.
func localURL(u string) bool {
	for _, p := range []string{"http://localhost:", "http://localhost/", "http://127.0.0.1:", "http://127.0.0.1/", "http://[::1]:"} {
		if strings.HasPrefix(u+"/", p) {
			return true
		}
	}
	return false
}

func tlsEnv(prefix string) *TLSFiles {
	t := &TLSFiles{CA: os.Getenv(prefix + "_CA"), Cert: os.Getenv(prefix + "_CERT"), Key: os.Getenv(prefix + "_KEY"), ServerName: os.Getenv(prefix + "_SERVER_NAME")}
	if t.CA == "" && t.Cert == "" {
		return nil
	}
	return t
}

// Load reads the configuration from the environment and enforces the environment's rules.
func Load() (*Config, error) {
	c, err := Read()
	if err != nil {
		return nil, err
	}
	return c, c.Validate()
}

// Read reads the configuration from the environment without the environment's rules: what
// the integrations report needs to describe an incomplete setup.
func Read() (*Config, error) {
	c := &Config{
		Env: env("PLATFORM_ENV", Sandbox), DatabaseURL: os.Getenv("DATABASE_URL"), AcquirerID: env("ACQUIRER_ID", "12345678"),
		HTTPAddr: env("HTTP_ADDR", ":8080"), HTTPTLS: tlsEnv("HTTP_TLS"),
		TerminalAddr: os.Getenv("TERMINAL_ADDR"), TerminalTLS: tlsEnv("TERMINAL_TLS"),
		PixWebhookAddr: os.Getenv("PIX_WEBHOOK_ADDR"), PixWebhookTLS: tlsEnv("PIX_WEBHOOK_TLS"), MetricsAddr: os.Getenv("METRICS_ADDR"),
		PixBaseURL: os.Getenv("PIX_BASE_URL"), PixTokenURL: os.Getenv("PIX_TOKEN_URL"), PixClientID: os.Getenv("PIX_CLIENT_ID"),
		PixClientSecret: os.Getenv("PIX_CLIENT_SECRET"), PixKey: os.Getenv("PIX_KEY"), PixTLS: tlsEnv("PIX_TLS"),
		PixWebhookPublicURL: os.Getenv("PIX_WEBHOOK_PUBLIC_URL"), PayoutBaseURL: os.Getenv("PAYOUT_BASE_URL"),
		ClaimBase: env("RECEIPT_CLAIM_BASE", "https://r.goonerspay.example/c"), BootstrapTenant: os.Getenv("BOOTSTRAP_TENANT"),
	}
	if c.DatabaseURL == "" {
		return nil, errors.New("config: DATABASE_URL is required")
	}
	var err error
	if c.VaultKEK, err = hexEnv("VAULT_KEK_HEX"); err != nil {
		return nil, err
	}
	if c.VaultFingerprintKey, err = hexEnv("VAULT_FINGERPRINT_KEY_HEX"); err != nil {
		return nil, err
	}
	if c.CardDataDevKey, err = hexEnv("CARDDATA_DEV_KEY_HEX"); err != nil {
		return nil, err
	}
	if c.ReceiptsSecret, err = hexEnv("RECEIPTS_SECRET_HEX"); err != nil {
		return nil, err
	}
	if c.TransparencySecret, err = hexEnv("TRANSPARENCY_SECRET_HEX"); err != nil {
		return nil, err
	}
	if c.InboxSecret, err = hexEnv("INBOX_SECRET_HEX"); err != nil {
		return nil, err
	}
	c.KEKProvider, c.KEKKeyID = env("KEK_PROVIDER", "local"), os.Getenv("KEK_KEY_ID")
	if c.AWSRegion = os.Getenv("AWS_REGION"); c.AWSRegion == "" {
		c.AWSRegion = os.Getenv("AWS_DEFAULT_REGION")
	}
	if c.CardDataBDK, err = hexEnv("CARDDATA_BDK_HEX"); err != nil {
		return nil, err
	}
	c.CardDataHSMKeyARN = os.Getenv("CARDDATA_HSM_KEY_ARN")
	if c.CardDataPINKey, err = hexEnv("CARDDATA_PIN_KEY_HEX"); err != nil {
		return nil, err
	}
	c.CardDataPINKeyARN = os.Getenv("CARDDATA_PIN_KEY_ARN")
	c.SignerURL, c.SignerTLS = os.Getenv("SIGNER_URL"), tlsEnv("SIGNER_TLS")
	c.TerminalCACert, c.TerminalCAKey, c.TerminalCAKMSKeyID = os.Getenv("TERMINAL_CA_CERT"), os.Getenv("TERMINAL_CA_KEY"), os.Getenv("TERMINAL_CA_KMS_KEY_ID")
	c.HTTPRequestClientCerts, c.ClientCertHeader = os.Getenv("HTTP_TLS_CLIENT_CERTS") == "request", os.Getenv("CLIENT_CERT_HEADER")
	if v := os.Getenv("TRANSPARENCY_PAD_TO"); v != "" {
		if c.TransparencyPadTo, err = strconv.Atoi(v); err != nil || c.TransparencyPadTo < 1 {
			return nil, fmt.Errorf("config: TRANSPARENCY_PAD_TO must be a positive number of leaves")
		}
	}
	c.AppAttestRoots, c.AppAttestAppID = os.Getenv("APPATTEST_ROOT_CA"), os.Getenv("APPATTEST_APP_ID")
	c.AppAttestProduction = os.Getenv("APPATTEST_ENVIRONMENT") == "production"
	c.AndroidAttestationRoots, c.AndroidPackage = os.Getenv("ANDROID_ATTESTATION_ROOTS"), env("ANDROID_PACKAGE", "br.com.gooners.pay")
	c.PlayIntegrity, c.PlayIntegrityStrong = os.Getenv("PLAY_INTEGRITY") == "on", os.Getenv("PLAY_INTEGRITY_STRONG") == "on"
	c.AndroidAttestationStatus = env("ANDROID_ATTESTATION_STATUS", "https://android.googleapis.com/attestation/status")
	for _, d := range strings.Split(os.Getenv("ANDROID_SIGNING_DIGESTS"), ",") {
		if d = strings.TrimSpace(d); d == "" {
			continue
		}
		b, err := hex.DecodeString(strings.ReplaceAll(d, ":", "")) // keytool prints AA:BB:…
		if err != nil || len(b) != 32 {
			return nil, fmt.Errorf("config: ANDROID_SIGNING_DIGESTS are SHA-256 digests in hex, comma-separated")
		}
		c.AndroidSigningDigests = append(c.AndroidSigningDigests, b)
	}
	if (c.AppAttestRoots != "") != (c.AppAttestAppID != "") {
		return nil, fmt.Errorf("config: APPATTEST_ROOT_CA and APPATTEST_APP_ID go together")
	}
	if c.PlayIntegrity && len(c.AndroidSigningDigests) == 0 {
		return nil, errors.New("config: PLAY_INTEGRITY needs ANDROID_SIGNING_DIGESTS (the app's signing certificates)")
	}
	if c.AndroidAttestationRoots != "" && len(c.AndroidSigningDigests) == 0 {
		return nil, fmt.Errorf("config: ANDROID_ATTESTATION_ROOTS needs ANDROID_SIGNING_DIGESTS")
	}
	c.RegistrarURL, c.PlatformDocument = os.Getenv("REGISTRAR_URL"), taxid.Clean(os.Getenv("PLATFORM_DOCUMENT"))
	if c.PlatformDocument != "" && !taxid.CNPJ(c.PlatformDocument) {
		return nil, errors.New("config: PLATFORM_DOCUMENT must be the platform's CNPJ")
	}
	for _, x := range strings.Split(os.Getenv("EXCHANGES"), ",") {
		if x = strings.TrimSpace(x); x != "" {
			c.Exchanges = append(c.Exchanges, x)
		}
	}
	c.BinanceKey, c.BinanceSecret = os.Getenv("BINANCE_API_KEY"), os.Getenv("BINANCE_SECRET_KEY")
	c.KrakenKey, c.KrakenSecret = os.Getenv("KRAKEN_API_KEY"), os.Getenv("KRAKEN_SECRET_KEY")
	c.KrakenWithdrawKeys = map[string]string{}
	for _, kv := range strings.Split(os.Getenv("KRAKEN_WITHDRAW_KEYS"), ";") { // address=key name;…
		if a, k, ok := strings.Cut(kv, "="); ok {
			c.KrakenWithdrawKeys[strings.TrimSpace(a)] = strings.TrimSpace(k)
		}
	}
	c.CoinbaseKeyName, c.CoinbaseKeyPEM = os.Getenv("COINBASE_KEY_NAME"), os.Getenv("COINBASE_PRIVATE_KEY")
	c.FXProvider, c.WiseToken, c.WiseProfile, c.WiseURL = os.Getenv("FX_PROVIDER"), os.Getenv("WISE_TOKEN"), os.Getenv("WISE_PROFILE_ID"), os.Getenv("WISE_BASE_URL")
	c.BrokerURL, c.BrokerToken, c.BrokerName, c.BrapiToken = os.Getenv("BROKER_URL"), os.Getenv("BROKER_TOKEN"), env("BROKER_NAME", "broker"), os.Getenv("BRAPI_TOKEN")
	c.CryptoAuthorization, c.FXAuthorization = os.Getenv("CRYPTO_AUTHORIZATION"), os.Getenv("FX_AUTHORIZATION")
	for _, x := range strings.Split(os.Getenv("SANCTIONS_LISTS"), ",") {
		if x = strings.TrimSpace(x); x != "" {
			c.SanctionsLists = append(c.SanctionsLists, x)
		}
	}
	c.ScreeningURL, c.ScreeningToken = os.Getenv("SCREENING_URL"), os.Getenv("SCREENING_TOKEN")
	c.KYBRegistry, c.KYBRegistryURL, c.KYBAutoApprove = os.Getenv("KYB_REGISTRY"), os.Getenv("KYB_REGISTRY_URL"), os.Getenv("KYB_AUTO_APPROVE") == "on"
	c.Operators = ReadOperatorSSO()
	c.OpsAddr, c.OpsPublicURL, c.OpsTLS = os.Getenv("OPS_ADDR"), strings.TrimSuffix(os.Getenv("OPS_PUBLIC_URL"), "/"), tlsEnv("OPS_TLS")
	c.OpsClientID, c.OpsClientSecret = os.Getenv("OPS_OIDC_CLIENT_ID"), os.Getenv("OPS_OIDC_CLIENT_SECRET")
	for _, u := range strings.Split(os.Getenv("TSA_URLS"), ",") {
		if u = strings.TrimSpace(u); u != "" {
			c.TSAURLs = append(c.TSAURLs, u)
		}
	}
	c.TSARoots = os.Getenv("TSA_ROOTS")
	for _, u := range strings.Split(os.Getenv("OTS_CALENDARS"), ",") {
		if u = strings.TrimRight(strings.TrimSpace(u), "/"); u != "" {
			c.OTSCalendars = append(c.OTSCalendars, u)
		}
	}
	c.OTSExplorer = strings.TrimRight(os.Getenv("OTS_EXPLORER"), "/")
	c.AuditExportBucket, c.AuditExportPrefix, c.AuditExportEndpoint = os.Getenv("AUDIT_EXPORT_BUCKET"), os.Getenv("AUDIT_EXPORT_PREFIX"), os.Getenv("AUDIT_EXPORT_ENDPOINT")
	c.ReportingName, c.ReportingURL = env("REPORTING_NAME", "goonersPAY"), os.Getenv("REPORTING_URL")
	c.SenderLookups = map[string]string{}
	for network, k := range map[string]string{"bitcoin": "BITCOIN_ESPLORA_URL", "ethereum": "ETHEREUM_RPC_URL", "polygon": "POLYGON_RPC_URL", "tron": "TRON_API_URL"} {
		if v := os.Getenv(k); v != "" {
			c.SenderLookups[network] = v
		}
	}
	c.TronAPIKey, c.SenderLookupURL, c.SenderLookupToken = os.Getenv("TRON_API_KEY"), os.Getenv("SENDER_LOOKUP_URL"), os.Getenv("SENDER_LOOKUP_TOKEN")
	c.TravelRuleURL, c.TravelRuleToken, c.TravelRuleSecret = os.Getenv("TRAVEL_RULE_URL"), os.Getenv("TRAVEL_RULE_TOKEN"), os.Getenv("TRAVEL_RULE_INBOUND_SECRET")
	c.DisputeAlertsSecret = os.Getenv("DISPUTE_ALERTS_SECRET")
	c.PlatformLEI = os.Getenv("PLATFORM_LEI")
	if v := os.Getenv("TRAVEL_RULE_RETENTION_YEARS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 5 || n > 30 {
			return nil, errors.New("config: TRAVEL_RULE_RETENTION_YEARS is between 5 (Law 9.613/1998, art. 10) and 30")
		}
		c.TravelRuleRetention = time.Duration(n) * 365 * 24 * time.Hour
	}
	for name, dst := range map[string]*int64{"TRAVEL_RULE_THRESHOLD_BRL": &c.TravelRuleThreshold, "TRAVEL_RULE_REVIEW_BRL": &c.TravelRuleReview} {
		if v := os.Getenv(name); v != "" {
			n, err := strconv.ParseFloat(v, 64)
			if err != nil || n < 0 || n > 1e9 {
				return nil, fmt.Errorf("config: %s is an amount in reais", name)
			}
			*dst = int64(n*100 + 0.5)
		}
	}
	for name, dst := range map[string]*int{"CRYPTO_FEE_BPS": &c.CryptoFeeBps, "CRYPTO_SPREAD_BPS": &c.CryptoSpreadBps, "FX_FEE_BPS": &c.FXFeeBps,
		"FX_SPREAD_BPS": &c.FXSpreadBps, "IOF_FX_OUT_BPS": &c.IOFOutBps, "IOF_FX_IN_BPS": &c.IOFInBps} {
		if v := os.Getenv(name); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 || n > 2000 {
				return nil, fmt.Errorf("config: %s is basis points between 0 and 2000", name)
			}
			*dst = n
		}
	}
	switch c.RiskMode = env("RISK_MODE", "enforce"); c.RiskMode {
	case "enforce", "shadow", "off":
	default:
		return nil, fmt.Errorf("config: RISK_MODE must be enforce, shadow or off")
	}
	if v := os.Getenv("ROOT_REBIND_HOLD"); v != "" {
		if c.RebindHold, err = time.ParseDuration(v); err != nil || c.RebindHold < time.Hour || c.RebindHold > 7*24*time.Hour {
			return nil, errors.New("config: ROOT_REBIND_HOLD is between 1h and 168h")
		}
	}
	if c.Advances, err = ReadAdvances(); err != nil {
		return nil, err
	}
	c.Relays, c.RootMirrors = list("RELAYS"), list("TRANSPARENCY_MIRRORS")
	if c.RelaysPublic = list("RELAYS_PUBLIC"); len(c.RelaysPublic) == 0 {
		c.RelaysPublic = c.Relays
	}
	for _, k := range list("TRANSPARENCY_FORMER_KEYS") {
		if k, err = nostr.ParsePublicKey(k); err != nil {
			return nil, fmt.Errorf("config: TRANSPARENCY_FORMER_KEYS: %w", err)
		}
		c.FormerTransparencyKeys = append(c.FormerTransparencyKeys, k)
	}
	for name, dst := range map[string]*float64{"RATE_LIMIT_PER_SECOND": &c.RatePerSecond, "RATE_LIMIT_BURST": &c.RateBurst, "AUTH_FAILURES_PER_MINUTE": &c.AuthFailuresPerMinute} {
		if v := os.Getenv(name); v != "" {
			if *dst, err = strconv.ParseFloat(v, 64); err != nil || *dst <= 0 {
				return nil, fmt.Errorf("config: %s must be a positive number", name)
			}
		}
	}
	c.TrustProxy = os.Getenv("TRUST_PROXY") == "true"
	c.PublicURL = os.Getenv("PUBLIC_API_URL")
	c.TerminalPublicURL = os.Getenv("PUBLIC_TERMINAL_URL")
	if c.LinkBase = strings.TrimRight(os.Getenv("PAYMENT_LINK_BASE"), "/"); c.LinkBase == "" && c.PublicURL != "" {
		c.LinkBase = strings.TrimRight(c.PublicURL, "/") + "/l"
	}
	if c.NostrHost = os.Getenv("NOSTR_HOST"); c.NostrHost == "" {
		c.NostrHost = plainHost(c.PublicURL)
	}
	if v := os.Getenv("MAX_PAYMENT_AMOUNT"); v != "" {
		if c.MaxPaymentAmount, err = strconv.ParseInt(v, 10, 64); err != nil || c.MaxPaymentAmount <= 0 {
			return nil, fmt.Errorf("config: MAX_PAYMENT_AMOUNT must be a positive number of centavos")
		}
	}
	if v := os.Getenv("BOOTSTRAP_CAPITAL"); v != "" {
		if c.BootstrapCapital, err = strconv.ParseInt(v, 10, 64); err != nil {
			return nil, fmt.Errorf("config: BOOTSTRAP_CAPITAL: %w", err)
		}
	}
	c.CardPresentTimeout = 10 * time.Second
	if v := os.Getenv("CARD_PRESENT_TIMEOUT"); v != "" {
		if c.CardPresentTimeout, err = time.ParseDuration(v); err != nil {
			return nil, fmt.Errorf("config: CARD_PRESENT_TIMEOUT: %w", err)
		}
	}
	if f := os.Getenv("ROUTES_FILE"); f != "" {
		b, err := os.ReadFile(f) // #nosec G304 G703 -- ROUTES_FILE is set by the operator
		if err != nil {
			return nil, fmt.Errorf("config: ROUTES_FILE: %w", err)
		}
		if err := json.Unmarshal(b, &c.Routes); err != nil {
			return nil, fmt.Errorf("config: ROUTES_FILE: %w", err)
		}
		for _, r := range c.Routes {
			if t := r.TestSale; t != nil {
				t.Funding, t.EntryMode = cmp.Or(t.Funding, "credit"), cmp.Or(t.EntryMode, "071")
				if len(t.Expect) == 0 {
					t.Expect = []string{"00"}
				}
			}
		}
	}
	return c, nil
}

// plainHost is the host of an https address with nothing else to it, or "": Nostr apps look names up
// at https://<host>/.well-known/nostr.json.
func plainHost(address string) string {
	if u, err := url.Parse(address); err == nil && u.Scheme == "https" && u.Hostname() == u.Host && strings.Trim(u.Path, "/") == "" {
		return u.Host
	}
	return ""
}

// Validate enforces the environment rules.
func (c *Config) Validate() error {
	switch c.Env {
	case Sandbox, Certification, Production:
	default:
		return fmt.Errorf("config: PLATFORM_ENV must be sandbox, certification or production")
	}
	if len(c.Routes) == 0 {
		return errors.New("config: at least one scheme route is required (ROUTES_FILE)")
	}
	strict := c.Env != Sandbox
	for _, r := range c.Routes {
		if r.Name == "" || len(r.Addrs) == 0 {
			return fmt.Errorf("config: route %q needs a name and addresses", r.Name)
		}
		if strict && r.TLS == nil {
			return fmt.Errorf("config: route %s: TLS is required outside the sandbox", r.Name)
		}
		if strict && r.DialectFile == "" && r.Dialect != "generic-1987-ascii" {
			return fmt.Errorf("config: route %s: outside the sandbox use a verified dialect file", r.Name)
		}
		if r.TestSale != nil {
			if err := r.TestSale.check(r); err != nil {
				return fmt.Errorf("config: route %s: test_sale: %w", r.Name, err)
			}
		}
	}
	if c.TerminalPublicURL != "" && !strings.HasPrefix(c.TerminalPublicURL, "https://") {
		return errors.New("config: PUBLIC_TERMINAL_URL is the terminal listener's https:// address")
	}
	if strict && !strings.HasPrefix(c.PublicURL, "https://") {
		return errors.New("config: PUBLIC_API_URL (https) is required outside the sandbox: app logins and DPoP proofs sign the exact URL")
	}
	if u, err := url.Parse(c.LinkBase); c.LinkBase != "" && (err != nil || u.Host == "" || u.Path != "/l" || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "https" && (strict || u.Scheme != "http")) {
		return errors.New("config: PAYMENT_LINK_BASE is https://<a public host of the platform>/l, where payment links begin")
	}
	if u, err := url.Parse("https://" + c.NostrHost + "/"); c.NostrHost != "" && (err != nil || u.Hostname() != c.NostrHost || strings.ToLower(c.NostrHost) != c.NostrHost) {
		return errors.New("config: NOSTR_HOST is a public host in small letters, without a scheme or a port, such as goonerspay.com.br")
	}
	// In every environment: a half-configured PSP connection fails at start, not at the first sale.
	if c.PixBaseURL != "" && (c.PixTLS == nil || c.PixClientID == "" || c.PixKey == "") {
		return errors.New("config: Pix needs PIX_TLS_CERT/KEY/CA, PIX_CLIENT_ID/SECRET and PIX_KEY (API Pix is mutual TLS)")
	}
	if c.PixWebhookAddr != "" && (c.PixWebhookTLS == nil || c.PixWebhookTLS.CA == "") {
		return errors.New("config: the Pix webhook listener needs PIX_WEBHOOK_TLS_CERT/KEY and the PSP's CA in PIX_WEBHOOK_TLS_CA")
	}
	switch c.KEKProvider {
	case "", "local":
	case "aws-kms":
		if c.KEKKeyID == "" || c.AWSRegion == "" {
			return errors.New("config: KEK_PROVIDER=aws-kms needs KEK_KEY_ID (the key's id, ARN or alias) and AWS_REGION")
		}
	case "gcp-kms":
		if !strings.HasPrefix(c.KEKKeyID, "projects/") {
			return errors.New("config: KEK_PROVIDER=gcp-kms needs KEK_KEY_ID, the key's resource name (projects/…/cryptoKeys/…)")
		}
	default:
		return fmt.Errorf("config: KEK_PROVIDER %q: use local, aws-kms or gcp-kms", c.KEKProvider)
	}
	switch {
	case len(c.CardDataBDK) != 0 && len(c.CardDataBDK) != 16:
		return errors.New("config: CARDDATA_BDK_HEX is a double-length TDES key (16 bytes)")
	case len(c.CardDataBDK) != 0 && c.CardDataHSMKeyARN != "":
		return errors.New("config: DUKPT data goes either to the payment HSM (CARDDATA_HSM_KEY_ARN) or to the in-memory BDK (CARDDATA_BDK_HEX), not both")
	case c.CardDataHSMKeyARN != "" && c.AWSRegion == "":
		return errors.New("config: CARDDATA_HSM_KEY_ARN needs AWS_REGION")
	case len(c.CardDataPINKey) != 0 && len(c.CardDataPINKey) != 16:
		return errors.New("config: CARDDATA_PIN_KEY_HEX is a double-length TDES key (16 bytes)")
	case len(c.CardDataPINKey) != 0 && c.CardDataHSMKeyARN != "":
		return errors.New("config: with the payment HSM, the network's PIN key lives in it too: set CARDDATA_PIN_KEY_ARN and unset CARDDATA_PIN_KEY_HEX")
	case c.CardDataPINKeyARN != "" && c.CardDataHSMKeyARN == "":
		return errors.New("config: CARDDATA_PIN_KEY_ARN translates PIN blocks from the readers' BDK in the payment HSM: set CARDDATA_HSM_KEY_ARN")
	case c.SignerURL != "" && (!strings.HasPrefix(c.SignerURL, "https://") || c.SignerTLS == nil || c.SignerTLS.Cert == "" || c.SignerTLS.CA == ""):
		return errors.New("config: the signer is reached over mutual TLS: SIGNER_URL (https) and SIGNER_TLS_CERT/KEY/CA")
	case c.SignerURL != "" && len(c.ReceiptsSecret)+len(c.TransparencySecret)+len(c.InboxSecret) > 0:
		return errors.New("config: with SIGNER_URL the receipts, transparency and inbox keys live in the signer: unset RECEIPTS_SECRET_HEX, TRANSPARENCY_SECRET_HEX and INBOX_SECRET_HEX")
	case !areRelays(c.Relays, "ws", "wss") || !areRelays(c.RelaysPublic, "ws", "wss"):
		return errors.New("config: RELAYS and RELAYS_PUBLIC are relay addresses: wss://…, comma-separated")
	case slices.ContainsFunc(c.RootMirrors, func(m string) bool { return slices.Contains(c.Relays, m) || slices.Contains(c.RelaysPublic, m) }):
		return errors.New("config: TRANSPARENCY_MIRRORS are relays the platform does not run: leave out the ones in RELAYS")
	case !areRelays(c.RootMirrors, "wss") && c.Env == Production || !areRelays(c.RootMirrors, "ws", "wss"):
		return errors.New("config: TRANSPARENCY_MIRRORS are public relays: wss://…, comma-separated")
	case (c.TerminalCAKey != "" || c.TerminalCAKMSKeyID != "") && c.TerminalCACert == "":
		return errors.New("config: the terminal CA needs its certificate: set TERMINAL_CA_CERT")
	case c.TerminalCACert != "" && (c.TerminalCAKey == "") == (c.TerminalCAKMSKeyID == ""):
		return errors.New("config: the terminal CA's key is either a PEM file (TERMINAL_CA_KEY) or a KMS key (TERMINAL_CA_KMS_KEY_ID): set one")
	case c.TerminalCAKMSKeyID != "" && c.AWSRegion == "":
		return errors.New("config: TERMINAL_CA_KMS_KEY_ID needs AWS_REGION")
	case c.KYBRegistry != "" && c.KYBRegistry != "brasilapi" && c.KYBRegistry != "sandbox":
		return fmt.Errorf("config: KYB_REGISTRY %q: use brasilapi (with KYB_REGISTRY_URL for a self-hosted server) or sandbox", c.KYBRegistry)
	case c.KYBRegistryURL != "" && !strings.HasPrefix(c.KYBRegistryURL, "https://") && c.Env != Sandbox:
		return errors.New("config: KYB_REGISTRY_URL must be an https address outside the sandbox")
	case c.Operators.Issuer != "" && (c.Operators.ClientID == "" || !strings.HasPrefix(c.Operators.Issuer, "https://")):
		return errors.New("config: operator SSO needs OPERATOR_OIDC_ISSUER (https) and OPERATOR_OIDC_CLIENT_ID")
	case c.OpsAddr != "" && (c.Operators.Issuer == "" || c.OpsClientID == "" || c.OpsPublicURL == ""):
		return errors.New("config: the back-office (OPS_ADDR) signs operators in at their identity provider: set OPERATOR_OIDC_ISSUER, OPS_OIDC_CLIENT_ID (a web client allowing the authorization code grant) and OPS_PUBLIC_URL")
	case c.OpsAddr != "" && !strings.HasPrefix(c.OpsPublicURL, "https://") && (c.Env == Production || !localURL(c.OpsPublicURL)):
		return errors.New("config: OPS_PUBLIC_URL must be the back-office's https:// address (http://localhost only outside production): its session cookie is Secure")
	case c.OpsAddr != "" && c.Env == Production && c.OpsClientSecret == "":
		return errors.New("config: in production the back-office is a confidential client: set OPS_OIDC_CLIENT_SECRET (from the secret manager)")
	case c.OpsTLS != nil && (c.OpsTLS.Cert == "" || c.OpsTLS.Key == ""):
		return errors.New("config: TLS on the back-office's listener needs OPS_TLS_CERT and OPS_TLS_KEY")
	}
	if c.AuditExportBucket != "" && c.AWSRegion == "" {
		return errors.New("config: AUDIT_EXPORT_BUCKET needs AWS_REGION")
	}
	for _, u := range c.TSAURLs {
		// Time-stamp tokens are signed: plain http (as DigiCert serves it) loses nothing.
		if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
			return fmt.Errorf("config: TSA_URLS: %q is not an http(s) URL", u)
		}
	}
	if len(c.OTSCalendars) > 0 {
		for _, u := range append([]string{c.OTSExplorer}, c.OTSCalendars...) {
			if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
				return fmt.Errorf("config: OTS_CALENDARS and OTS_EXPLORER go together, as http(s) URLs: %q", u)
			}
		}
	}
	if c.BootstrapCapital > 0 && c.Env != Sandbox {
		return errors.New("config: BOOTSTRAP_CAPITAL is a sandbox convenience; fund the settlement account through treasury")
	}
	if c.Env == Production {
		switch {
		case c.KEKProvider == "" || c.KEKProvider == "local" || len(c.VaultKEK) > 0:
			return errors.New("config: production keeps the KEK in a KMS: set KEK_PROVIDER (aws-kms or gcp-kms) and KEK_KEY_ID, and unset VAULT_KEK_HEX (a software KEK)")
		case len(c.CardDataDevKey) > 0 || len(c.CardDataBDK) > 0 || len(c.CardDataPINKey) > 0:
			return errors.New("config: production decrypts card data and translates PINs only in the payment HSM: unset the development card decryptor (CARDDATA_DEV_KEY_HEX), the in-memory BDK (CARDDATA_BDK_HEX) and the in-memory PIN key (CARDDATA_PIN_KEY_HEX)")
		case c.CardDataHSMKeyARN == "":
			return errors.New("config: production decrypts readers' DUKPT data in the payment HSM: set CARDDATA_HSM_KEY_ARN (AWS Payment Cryptography) and AWS_REGION")
		case len(c.ReceiptsSecret)+len(c.TransparencySecret)+len(c.InboxSecret) > 0:
			return errors.New("config: production cannot hold the receipts, transparency or inbox key in process memory: use the signer service (SIGNER_URL)")
		case c.SignerURL == "":
			return errors.New("config: production signs receipts and roots through the signer service: set SIGNER_URL and SIGNER_TLS_CERT/KEY/CA")
		case c.TerminalCAKey != "":
			return errors.New("config: production keeps the terminal CA key in a KMS: set TERMINAL_CA_KMS_KEY_ID and unset TERMINAL_CA_KEY")
		case c.Operators.Issuer == "":
			return errors.New("config: production identifies operators through the company's identity provider: set OPERATOR_OIDC_ISSUER, OPERATOR_OIDC_CLIENT_ID and OPERATOR_OIDC_DOMAINS")
		case len(c.Operators.Domains) == 0 && c.Operators.Group == "":
			return errors.New("config: OPERATOR_OIDC_DOMAINS or OPERATOR_OIDC_GROUP must limit who operates production; any account the identity provider knows would do otherwise")
		case c.AuditExportBucket == "":
			return errors.New("config: production copies the audit trail to WORM storage every hour: set AUDIT_EXPORT_BUCKET (an S3 bucket created with Object Lock) and AWS_REGION")
		case c.KYBRegistry != "brasilapi":
			return errors.New("config: production checks every new merchant's CNPJ at the Receita Federal before it sells: set KYB_REGISTRY=brasilapi (KYB_REGISTRY_URL for a self-hosted minhareceita)")
		case len(c.SanctionsLists) == 0:
			return errors.New("config: production screens merchants' names at onboarding (and, with crypto, addresses, senders and travel-rule names): set SANCTIONS_LISTS with OFAC's SDN.CSV and the UN Security Council list")
		case c.RegistrarURL == "" || c.PlatformDocument == "":
			return errors.New("config: production registers receivables before any advance: set REGISTRAR_URL and PLATFORM_DOCUMENT")
		case c.AppAttestRoots == "" || c.AndroidAttestationRoots == "":
			return errors.New("config: production verifies device attestation: set APPATTEST_ROOT_CA/APPATTEST_APP_ID and ANDROID_ATTESTATION_ROOTS/ANDROID_SIGNING_DIGESTS")
		case c.AndroidAttestationStatus == "off":
			return errors.New("config: production checks Google's attestation status list: unset ANDROID_ATTESTATION_STATUS or point it at a mirror")
		case c.PixBaseURL == "" || c.PixWebhookAddr == "":
			return errors.New("config: production takes Pix through the PSP's API Pix and hears of payments through its webhook: set PIX_BASE_URL with its credentials, and PIX_WEBHOOK_ADDR")
		case c.PayoutBaseURL == "":
			return errors.New("config: production pays merchants out by Pix: set PAYOUT_BASE_URL (the bank's transfer API, through the pixout contract)")
		case len(c.Relays) == 0:
			return errors.New("config: production publishes every receipt for the customer's QR: set RELAYS")
		case !strings.HasPrefix(c.ClaimBase, "https://") || strings.Contains(c.ClaimBase, "goonerspay.example"):
			return errors.New("config: production prints a receipt QR on every sale: host the claim page (docs/03 §3.2) and set RECEIPT_CLAIM_BASE to its https address")
		case slices.Contains(c.Exchanges, "sandbox") || c.FXProvider == "sandbox":
			return errors.New("config: the sandbox exchange and FX provider do not run in production")
		case len(c.Exchanges) > 0 && c.CryptoAuthorization == "":
			return errors.New("config: crypto in production needs CRYPTO_AUTHORIZATION: the BCB authorization (Res. BCB 519/2025) or the authorized provider the platform acts for")
		case len(c.Exchanges) > 0 && len(c.SanctionsLists) == 0:
			// A screening provider's contract answers for addresses only; the names in
			// travel-rule data are screened against a list that holds names (docs/09 §6.6).
			return errors.New("config: crypto in production screens withdrawal addresses and the names in travel-rule data: set SANCTIONS_LISTS with OFAC's SDN.CSV (SCREENING_URL may add a provider for addresses)")
		case len(c.Exchanges) > 0 && (c.PlatformDocument == "" || c.ReportingURL == ""):
			return errors.New("config: crypto in production files the DeCripto, whose record 0000 names the platform: set PLATFORM_DOCUMENT (the CNPJ) and REPORTING_URL (its website)")
		case len(c.Exchanges) > 0 && c.SenderLookupURL == "" && len(c.SenderLookups) < 4:
			return errors.New("config: crypto in production screens who sends each deposit: set BITCOIN_ESPLORA_URL, ETHEREUM_RPC_URL, POLYGON_RPC_URL and TRON_API_URL, or SENDER_LOOKUP_URL (which also covers solana)")
		case len(c.Exchanges) > 0 && (c.TravelRuleURL == "" || c.TravelRuleSecret == ""):
			return errors.New("config: crypto in production carries the travel rule (Res. BCB 520/2025): set TRAVEL_RULE_URL and TRAVEL_RULE_INBOUND_SECRET")
		case c.PlatformLEI != "" && !travelrule.ValidLEI(c.PlatformLEI):
			return errors.New("config: PLATFORM_LEI is not a valid LEI")
		case c.FXProvider != "" && c.FXAuthorization == "":
			return errors.New("config: foreign exchange in production needs FX_AUTHORIZATION: the institution authorized for câmbio that carries the operations")
		case c.RiskMode == "off":
			return errors.New("config: production keeps the fraud shield on: RISK_MODE enforce, or shadow while a new policy is trialled")
		}
	}
	if (c.KEKProvider == "" || c.KEKProvider == "local") && len(c.VaultKEK) != 32 {
		return errors.New("config: VAULT_KEK_HEX (32 bytes) is required with the local KEK (KEK_PROVIDER=local)")
	}
	if len(c.VaultFingerprintKey) < 32 {
		return errors.New("config: VAULT_FINGERPRINT_KEY_HEX (≥ 32 bytes) is required")
	}
	if len(c.CardDataDevKey) != 0 && len(c.CardDataDevKey) != 32 {
		return errors.New("config: CARDDATA_DEV_KEY_HEX is 32 bytes")
	}
	if len(c.CardDataDevKey) == 0 && len(c.CardDataBDK) == 0 && c.CardDataHSMKeyARN == "" {
		return errors.New("config: terminal data needs a decryptor: CARDDATA_DEV_KEY_HEX, CARDDATA_BDK_HEX or CARDDATA_HSM_KEY_ARN")
	}
	return nil
}
