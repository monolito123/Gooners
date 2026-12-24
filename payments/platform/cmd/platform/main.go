// Command platform runs the goonersPAY platform: API, terminal and Pix webhook listeners,
// the authorization switch with its store-and-forward worker, webhook delivery, scheduled
// releases and payout reconciliation.
//
//	platform serve                          run everything (configuration from the environment)
//	platform migrate                        apply database migrations
//	platform apikey -tenant UUID -name N    create an API key (printed once)
//	platform verify-ledger                  check invariants L1–L9 of the ledger; only reads (exit 1 on violation)
//	platform release-due [-date YYYY-MM-DD] release receivables due on a date
//	platform settle -tenant UUID -brand visa -report ID -amount CENTS -actor A   record a scheme settlement by hand
//
// Operations (payments/integration/operations-runbook.md). Every command that changes
// access or money needs -actor, the operator's SSO identity, for the audit trail:
//
//	platform merchant-status -tenant UUID -merchant ID -status active|restricted|closed -reason R -actor A
//	platform merchant-risk -tenant UUID -merchant ID             (what is advanced to a merchant, and why)
//	platform merchant-tier -tenant UUID -merchant ID -tier A|B|C|D -reason R -actor A
//	platform downgrades -tenant UUID                             (the reasons lowering merchants' risk tiers)
//	platform downgrade-clear -tenant UUID -merchant ID -cause C -reason R -actor A
//	platform root-rebinds -tenant UUID [-merchant ID]            (root key replacements waiting, or one merchant's)
//	platform root-rebind -tenant UUID -merchant ID -cause lost|compromised -reason R -actor A
//	platform root-rebind-decide -tenant UUID -rebind ID -decision approve|reject -reason R -actor B
//	platform root-rebind-code -tenant UUID -rebind ID -actor A   (the code for the phone that brings the new key)
//	platform app-versions                                        (what the merchants' phones run, and the versions stopped)
//	platform app-block -component android|ios|SDK [-from V] [-to V] -effect no_card|update [-dry-run] -reason R -actor A
//	platform app-unblock -block ID -reason R -actor A
//	platform login                                               (operator SSO: the identity provider's device login)
//	platform whoami                                              (the identity operator commands record)
//	platform kyb -tenant UUID -merchant ID                       (a merchant's full KYB result)
//	platform kyb-recheck -tenant UUID -merchant ID -reason R -actor A
//	platform device-revoke -tenant UUID -device dev_… -reason R -actor A   (a merchant's lost or stolen phone)
//	platform payout-schedules -tenant UUID [-merchant ID]        (the standing payouts of a partner's merchants, or all one merchant had)
//	platform payout-schedule-stop -tenant UUID -id psch_… -reason R -actor A
//	platform public-name -name N                                 (whose the name in a payment link's address is)
//	platform public-name-withdraw -name N -reason R -actor A     (it passes for somebody else: its addresses stop at once)
//	platform terminal-revoke -tenant UUID -terminal ID -reason R -actor A
//	platform apikey-list -tenant UUID
//	platform apikey-revoke -tenant UUID -id ak_… -reason R -actor A
//	platform signing-key -tenant UUID -name N -key public.pem [-reason R -actor A]   (what a partner signs with, docs/02 §1.7; without -reason, how the partner confirmed its ID, it only shows the ID)
//	platform signing-key-list -tenant UUID
//	platform signing-key-revoke -tenant UUID -id sig_… -reason R -actor A
//	platform disputes-import -tenant UUID -file chargebacks.csv
//	platform disputes-list -tenant UUID [-view to_file|unanswered|filed|closed]
//	platform dispute-show -tenant UUID -id dp_…                  (a dispute with its evidence, as the sponsor needs it)
//	platform dispute-filed -tenant UUID -id dp_… -reference PROTOCOL -actor A
//	platform write-off -tenant UUID -merchant ID -reason R -actor A
//	platform recon-card -tenant UUID -report ID -date YYYY-MM-DD -file report.csv
//	platform recon-pix -tenant UUID [-date YYYY-MM-DD]
//	platform recon-exceptions -tenant UUID
//	platform recon-resolve -tenant UUID -id N -resolution R -actor A
//	platform recon-allocate -tenant UUID -amount CENTS -to ACCOUNT -reason R -actor A
//	platform recon-custody                  compare the venues' balances with the ledger now
//	platform outcomes                       what a venue was asked for and never told the outcome of
//	platform outcome-decide -id ID [-part N] -as done|failed [-ref R] [-txid T] [-executed AMOUNT] [-reais CENTS] [-fee AMOUNT] [-fee-asset CODE] -reason R -actor A
//	platform deposit-decide -id VENUE/ID -as returned|credited [-merchant ID] -reason R -actor A   coins nobody waited for
//	platform credit-decide -id PROVIDER/ID -as returned|credited [-merchant ID] -reason R -actor A   money from abroad that names no merchant
//	platform pix-decide -id E2EID -as returned|credited|own [-merchant ID] -reason R -actor A   a Pix nobody could be credited with
//	platform decripto [-month YYYY-MM] [-out FILE]   write a month's DeCripto for filing
//	platform decripto-filed -month YYYY-MM -sha256 H -receipt N -actor A
//	platform compliance-cases -tenant T [-status open|all]   held deposits and travel-rule reviews
//	platform partner-keys [-tenant T]       the partners' encryption keys, or one with what stands in the way of its destruction
//	platform partner-key-destroy -tenant T -reason R -actor A   ask for the key of a partner that left to be destroyed
//	platform partner-key-decide -tenant T -decision approve|reject -reason R -actor B
//	platform partner-key-restore -tenant T -reason R -actor A   the KMS brought a destroyed key back: use it again
//	platform partner-key-create -tenant T -reason R -actor A    where the platform's servers may not create keys
//	platform audit-verify                   check the audit trail's hash chain against the published heads
//	platform compliance-decide -tenant T -case C -action release|block|close -reason R -actor A
package main

import (
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/monolito123/Gooners/payments/platform/dialects"
	"github.com/monolito123/Gooners/payments/platform/internal/api"
	"github.com/monolito123/Gooners/payments/platform/internal/attest"
	"github.com/monolito123/Gooners/payments/platform/internal/authswitch"
	"github.com/monolito123/Gooners/payments/platform/internal/awsauth"
	"github.com/monolito123/Gooners/payments/platform/internal/backoffice"
	"github.com/monolito123/Gooners/payments/platform/internal/brokerage"
	"github.com/monolito123/Gooners/payments/platform/internal/carddata"
	"github.com/monolito123/Gooners/payments/platform/internal/chain"
	"github.com/monolito123/Gooners/payments/platform/internal/config"
	"github.com/monolito123/Gooners/payments/platform/internal/db"
	"github.com/monolito123/Gooners/payments/platform/internal/exchange"
	"github.com/monolito123/Gooners/payments/platform/internal/fx"
	"github.com/monolito123/Gooners/payments/platform/internal/gcpauth"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/kyb"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/metrics"
	"github.com/monolito123/Gooners/payments/platform/internal/ots"
	"github.com/monolito123/Gooners/payments/platform/internal/pan"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/internal/pixout"
	"github.com/monolito123/Gooners/payments/platform/internal/receipts"
	"github.com/monolito123/Gooners/payments/platform/internal/registrar"
	"github.com/monolito123/Gooners/payments/platform/internal/scheme"
	"github.com/monolito123/Gooners/payments/platform/internal/screening"
	"github.com/monolito123/Gooners/payments/platform/internal/signer"
	"github.com/monolito123/Gooners/payments/platform/internal/terminalpki"
	"github.com/monolito123/Gooners/payments/platform/internal/trace"
	"github.com/monolito123/Gooners/payments/platform/internal/travelrule"
	"github.com/monolito123/Gooners/payments/platform/internal/tsa"
	"github.com/monolito123/Gooners/payments/platform/internal/vault"
	"github.com/monolito123/Gooners/payments/platform/internal/webhooks"
	"github.com/monolito123/Gooners/payments/platform/internal/worm"
	"github.com/monolito123/Gooners/payments/platform/pkg/apipix"
	"github.com/monolito123/Gooners/payments/platform/pkg/iso8583"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

var log = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo, ReplaceAttr: pan.Hide}))

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: platform serve|migrate|apikey|integrations|login|whoami|verify-ledger|release-due|settle|close-day|merchant-status|merchant-risk|merchant-tier|downgrades|downgrade-clear|root-rebinds|root-rebind|root-rebind-decide|root-rebind-code|app-versions|app-block|app-unblock|device-revoke|payout-schedules|payout-schedule-stop|public-name|public-name-withdraw|terminal-revoke|apikey-list|apikey-revoke|oauth-client|signing-key|signing-key-list|signing-key-revoke|kyb|kyb-recheck|disputes-import|disputes-list|dispute-show|dispute-filed|write-off|recon-card|recon-pix|recon-exceptions|recon-resolve|recon-allocate|recon-custody|nostr-republish|outcomes|outcome-decide|deposit-decide|credit-decide|pix-decide|decripto|decripto-filed|compliance-cases|compliance-decide|partner-keys|partner-key-create|partner-key-destroy|partner-key-decide|partner-key-restore|audit-verify|audit-accept")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(ctx)
	case "migrate":
		err = withDB(ctx, func(pool *pgxpool.Pool) error { return db.Migrate(ctx, pool) })
	case "apikey":
		err = apikey(ctx, os.Args[2:])
	case "verify-ledger":
		err = verifyLedger(ctx)
	case "release-due":
		err = releaseDue(ctx, os.Args[2:])
	case "settle":
		err = settle(ctx, os.Args[2:])
	case "close-day":
		err = closeDay(ctx, os.Args[2:])
	case "integrations":
		err = integrations(ctx, os.Args[2:])
	default:
		if cmd, ok := opsCommands[os.Args[1]]; ok {
			err = cmd(ctx, os.Args[2:])
			break
		}
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		log.Error("platform", "err", err)
		os.Exit(1)
	}
}

func withDB(ctx context.Context, f func(*pgxpool.Pool) error) error {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		return errors.New("DATABASE_URL is required")
	}
	pool, err := db.Open(ctx, url)
	if err != nil {
		return err
	}
	defer pool.Close()
	return f(pool)
}

func apikey(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("apikey", flag.ExitOnError)
	tenant := fs.String("tenant", "", "tenant UUID")
	name := fs.String("name", "default", "key name")
	scopes := fs.String("scopes", "*", "comma-separated scopes")
	live := fs.Bool("live", false, "issue a sk_live_ key")
	expires := fs.Duration("expires", 365*24*time.Hour, "how long the key works (0: until revoked)")
	_ = fs.Parse(args)
	if *tenant == "" {
		return errors.New("-tenant is required")
	}
	var until time.Time
	if *expires > 0 {
		until = time.Now().Add(*expires)
	}
	return withDB(ctx, func(pool *pgxpool.Pool) error {
		key, err := api.NewAPIKeyUntil(ctx, pool, *tenant, *name, strings.Split(*scopes, ","), *live, until)
		if err == nil {
			fmt.Println(key)
		}
		return err
	})
}

func verifyLedger(ctx context.Context) error {
	return withDB(ctx, func(pool *pgxpool.Pool) error {
		v, err := payments.VerifyBooks(ctx, pool, log)
		if err != nil {
			return err
		}
		for _, x := range v {
			log.Error("ledger invariant violated", "invariant", x.Invariant, "detail", x.Detail)
		}
		if len(v) > 0 {
			return fmt.Errorf("%d violations", len(v))
		}
		log.Info("ledger invariants L1–L9 hold")
		return nil
	})
}

func loadTLS(f *config.TLSFiles, server bool) (*tls.Config, error) {
	if f == nil {
		return nil, nil
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS13}
	if f.Cert != "" {
		c, err := tls.LoadX509KeyPair(f.Cert, f.Key)
		if err != nil {
			return nil, err
		}
		cfg.Certificates = []tls.Certificate{c}
	}
	if f.CA != "" {
		b, err := os.ReadFile(f.CA)
		if err != nil {
			return nil, err
		}
		p := x509.NewCertPool()
		if !p.AppendCertsFromPEM(b) {
			return nil, fmt.Errorf("no certificates in %s", f.CA)
		}
		if server {
			cfg.ClientCAs, cfg.ClientAuth = p, tls.RequireAndVerifyClientCert
		} else {
			cfg.RootCAs = p
		}
	}
	cfg.ServerName = f.ServerName
	return cfg, nil
}

func buildRoutes(c *config.Config) ([]*authswitch.Route, []*scheme.Pool, error) {
	var routes []*authswitch.Route
	var pools []*scheme.Pool
	for _, rc := range c.Routes {
		var spec *iso8583.Spec
		var err error
		if rc.DialectFile != "" {
			spec, err = iso8583.LoadSpecFile(rc.DialectFile)
		} else {
			spec, err = dialects.Load(rc.Dialect)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("route %s: %w", rc.Name, err)
		}
		if spec.Status != iso8583.StatusVerified && c.Env != config.Sandbox {
			return nil, nil, fmt.Errorf("route %s: dialect %s is %s; replace it with the licensed specification", rc.Name, spec.Name, spec.Status)
		}
		tlsCfg, err := loadTLS(rc.TLS, false)
		if err != nil {
			return nil, nil, fmt.Errorf("route %s: %w", rc.Name, err)
		}
		codec := iso8583.NewCodec(spec)
		stan := scheme.NewSTANSource()
		var sessions []*scheme.Session
		for i, addr := range rc.Addrs {
			signOn := true
			if rc.SignOn != nil {
				signOn = *rc.SignOn
			}
			sessions = append(sessions, scheme.NewSession(scheme.Config{
				Name: fmt.Sprintf("%s-%d", rc.Name, i), Addr: addr, TLS: tlsCfg, Codec: codec, AcquirerID: rc.AcquirerID, SignOn: signOn,
				EchoInterval: time.Duration(rc.EchoSeconds) * time.Second, STAN: stan, Logger: log,
			}))
		}
		pool := scheme.NewPool(rc.Name, sessions...)
		pools = append(pools, pool)
		schemes := map[string]bool{}
		for _, s := range rc.Schemes {
			schemes[s] = true
		}
		if len(schemes) == 0 {
			schemes = nil
		}
		routes = append(routes, &authswitch.Route{Name: rc.Name, Pool: pool, Codec: codec, Schemes: schemes, AcquirerID: rc.AcquirerID,
			ApprovalPrior: rc.ApprovalPrior, STAN: stan, Fees: authswitch.Fees{BasisPoints: rc.FeeBps, FixedCents: rc.FixedCents, PerAttemptCents: rc.PerAttempt}})
	}
	return routes, pools, nil
}

// testSales are the routes' test sales, through every site.
func testSales(c *config.Config, pools []*scheme.Pool) []payments.TestSale {
	var out []payments.TestSale
	for i, r := range c.Routes {
		if t := r.TestSale; t != nil {
			out = append(out, payments.TestSale{Route: r.Name, Sites: pools[i].Sites(), TerminalID: t.TerminalID, Amount: t.Amount, Expect: t.Expect,
				Card:     authswitch.Card{PAN: t.PAN, Expiry: t.Expiry, Track2: t.Track2, EntryMode: t.EntryMode, EMVHex: t.EMV, Funding: t.Funding, Brand: t.Brand},
				Merchant: authswitch.Merchant{SchemeMID: t.MerchantID, MCC: t.MCC, Name: t.Name, City: t.City, Country: "BR"}})
		}
	}
	return out
}

// pixClients builds the API Pix client and the payout sender, when configured.
func pixClients(c *config.Config) (*apipix.Client, pixout.Sender, error) {
	if c.PixBaseURL == "" {
		return nil, nil, nil
	}
	pixTLS, err := loadTLS(c.PixTLS, false)
	if err != nil {
		return nil, nil, fmt.Errorf("pix tls: %w", err)
	}
	pix := apipix.New(apipix.Config{BaseURL: c.PixBaseURL, TokenURL: c.PixTokenURL, ClientID: c.PixClientID, ClientSecret: c.PixClientSecret,
		Scopes: []string{"cob.write", "cob.read", "pix.write", "pix.read", "webhook.write", "webhook.read"}, TLS: pixTLS, Logger: log, Wrap: trace.Transport})
	var sender pixout.Sender
	if c.PayoutBaseURL != "" {
		sender = pixout.NewHTTPSender(pixout.HTTPConfig{BaseURL: c.PayoutBaseURL, Token: pix.Token, TLS: pixTLS})
	}
	return pix, sender, nil
}

// cardDecryptor accepts each card-data format the settings configure: the phones' development
// format, readers' DUKPT in the payment HSM, or (sandbox and certification) DUKPT with the BDK
// in memory. Readers' online PIN blocks are translated where their BDK is; pins is nil when no
// PIN key is configured, and PIN blocks are refused.
func cardDecryptor(c *config.Config) (dec carddata.Decryptor, pins carddata.PINTranslator, err error) {
	f, p := carddata.Formats{}, carddata.PINFormats{}
	if len(c.CardDataDevKey) > 0 {
		d, err := carddata.NewDev(c.CardDataDevKey)
		if err != nil {
			return nil, nil, err
		}
		d.NetworkPINKey = c.CardDataPINKey
		f[carddata.DevFormat] = d
	}
	switch {
	case c.CardDataHSMKeyARN != "":
		h := carddata.NewAWSPaymentCryptography(c.CardDataHSMKeyARN, c.AWSRegion)
		h.PINKeyARN = c.CardDataPINKeyARN
		f[carddata.FormatDUKPTTDES], f[carddata.FormatDUKPTAES128] = h, h
		if h.PINKeyARN != "" {
			p[carddata.PINFormatDUKPTTDES], p[carddata.PINFormatDUKPTAES128] = h, h
		}
	case len(c.CardDataBDK) > 0:
		sw := carddata.SoftwareDUKPT{BDK: c.CardDataBDK, NetworkPINKey: c.CardDataPINKey}
		f[carddata.FormatDUKPTTDES] = sw
		if len(sw.NetworkPINKey) > 0 {
			p[carddata.PINFormatDUKPTTDES] = sw
		}
	}
	if len(p) == 0 {
		return f, nil, nil
	}
	return f, p, nil
}

// signers are the platform's Nostr keys; one that is not configured is nil.
type signers struct{ receipts, transparency, inbox nostr.Author }

// authors returns the platform's keys: the signer service's when SIGNER_URL is set, otherwise keys in
// memory (the sandbox). A signer service without an inbox key turns off messages to merchants, and
// nothing else.
func authors(ctx context.Context, c *config.Config) (out signers, err error) {
	keys := []struct {
		name   string
		secret []byte
		to     *nostr.Author
	}{{"receipts", c.ReceiptsSecret, &out.receipts}, {"transparency", c.TransparencySecret, &out.transparency}, {"inbox", c.InboxSecret, &out.inbox}}
	if c.SignerURL != "" {
		tlsCfg, err := loadTLS(c.SignerTLS, false)
		if err != nil {
			return out, fmt.Errorf("signer tls: %w", err)
		}
		for _, k := range keys {
			r, err := signer.Dial(ctx, c.SignerURL, k.name, tlsCfg, time.Minute)
			if errors.Is(err, signer.ErrNoKey) && k.name == "inbox" {
				continue
			}
			if err != nil {
				return out, err
			}
			*k.to = r
		}
		return out, nil
	}
	for _, k := range keys {
		if len(k.secret) == 32 {
			own, err := nostr.KeysFromSecret(k.secret)
			if err != nil {
				return out, err
			}
			*k.to = own
		}
	}
	return out, nil
}

func serve(ctx context.Context) error {
	c, err := config.Load()
	if err != nil {
		return err
	}
	tracing, err := trace.ReadSettings()
	if err != nil {
		return err
	}
	defer trace.Run(tracing, "goonerspay-platform", c.Env, log)()
	pool, err := db.Open(ctx, c.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		return err
	}
	routes, pools, err := buildRoutes(c)
	if err != nil {
		return err
	}
	for _, p := range pools {
		go p.Run(ctx)
	}
	kek, err := vault.FromSettings(vault.ForVault, c.KEKProvider, c.KEKKeyID, c.VaultKEK, c.AWSRegion)
	if err != nil {
		return err
	}
	log.Info("vault KEK", "kek", kek.ID())
	v, err := vault.New(pool, kek, c.VaultFingerprintKey, log)
	if err != nil {
		return err
	}
	sw := authswitch.New(routes, authswitch.NewPgStore(pool), v, authswitch.Config{CardPresentTimeout: c.CardPresentTimeout, Logger: log})
	go sw.RunReversals(ctx, time.Second)

	dec, pins, err := cardDecryptor(c)
	if err != nil {
		return err
	}
	deps := payments.Deps{Pool: pool, Ledger: ledger.New(pool, log), Switch: sw, Vault: v, Decryptor: dec, PINs: pins, Logger: log}
	if deps.Pix, deps.Payout, err = pixClients(c); err != nil {
		return err
	}
	keys, err := authors(ctx, c)
	if err != nil {
		return err
	}
	if keys.receipts != nil {
		deps.Receipts = &receipts.Issuer{Author: keys.receipts, ClaimBase: c.ClaimBase}
	}
	deps.Transparency, deps.Inbox = keys.transparency, keys.inbox
	if len(c.Relays) > 0 {
		deps.Publisher = &receipts.Publisher{Relays: c.Relays, Login: keys.inbox}
	}
	identity := api.NostrIdentity{Relays: c.RelaysPublic, Names: map[string]string{}}
	for name, key := range map[string]nostr.Author{"receipts": keys.receipts, "transparency": keys.transparency, "inbox": keys.inbox} {
		if key != nil {
			identity.Names[name] = key.Public()
			npub, _ := nostr.EncodeNpub(key.Public())
			log.Info("signs on Nostr", "key", name, "npub", npub, "remote", c.SignerURL != "")
		}
	}
	if deps.Attestor, err = attestor(ctx, c); err != nil {
		return err
	}
	if deps.TerminalCA, err = terminalCA(ctx, c); err != nil {
		return err
	}
	switch {
	case c.RegistrarURL != "":
		deps.Registrar = &registrar.Client{BaseURL: c.RegistrarURL}
	case c.Env == config.Sandbox:
		deps.Registrar = registrar.NewMemory() // the sandbox's own registrar: advances still register first
	}
	if deps.Exchanges, err = exchanges(c); err != nil {
		return err
	}
	deps.FX = currencyProvider(c)
	switch {
	case c.BrokerURL != "":
		cl := &brokerage.Client{BaseURL: c.BrokerURL, Token: c.BrokerToken, BrokerName: c.BrokerName}
		if c.BrapiToken != "" {
			cl.Quotes = &brokerage.Brapi{Token: c.BrapiToken}
		}
		deps.Broker = cl
	case c.Env == config.Sandbox:
		deps.Broker = brokerage.NewMemory()
	}
	// Sanctions screening: merchants' names at KYB, and with crypto, addresses, senders and
	// travel-rule names.
	if deps.Exchanges != nil || c.KYBRegistry != "" || len(c.SanctionsLists) > 0 {
		var set screening.Set
		if len(c.SanctionsLists) > 0 {
			l := &screening.List{Sources: c.SanctionsLists}
			if err := l.Load(ctx); err != nil {
				// Withdrawals are refused (fail closed) until a refresh succeeds.
				log.Error("sanctions lists not loaded", "err", err)
			} else {
				log.Info("sanctions lists loaded", "addresses", l.Size(), "names", l.HasNames())
				if !l.HasNames() && c.Env == config.Production {
					log.Error("no sanctions list holds names: travel-rule names go unscreened; add OFAC's SDN.CSV to SANCTIONS_LISTS")
				}
			}
			go l.Refresh(ctx, 6*time.Hour, log.Error)
			set = append(set, l)
		}
		if c.ScreeningURL != "" {
			set = append(set, &screening.Service{URL: c.ScreeningURL, Token: c.ScreeningToken})
		}
		if len(set) == 0 && c.Env == config.Sandbox {
			set = screening.Set{screening.SandboxAddresses, screening.SandboxNames}
		}
		if len(set) > 0 {
			deps.Screener = set
		}
	}
	if c.PlayIntegrity {
		tokens, err := gcpauth.FromEnvironment(attest.PlayIntegrityScope)
		if err != nil {
			return fmt.Errorf("PLAY_INTEGRITY: Google credentials: %w", err)
		}
		deps.PlayIntegrity = &attest.PlayIntegrity{PackageName: c.AndroidPackage, SigningDigests: c.AndroidSigningDigests, Strong: c.PlayIntegrityStrong, Tokens: tokens}
	}
	if c.AuditExportBucket != "" {
		deps.Audit = &worm.S3{Bucket: c.AuditExportBucket, Region: c.AWSRegion, Endpoint: c.AuditExportEndpoint, Credentials: awsauth.FromEnvironment()}
	}
	if len(c.TSAURLs) > 0 {
		roots, err := tsaRoots(c.TSARoots)
		if err != nil {
			return err
		}
		for _, u := range c.TSAURLs {
			deps.Timestamps = append(deps.Timestamps, &tsa.Client{URL: u, Roots: roots})
		}
	}
	if len(c.OTSCalendars) > 0 {
		deps.OpenTimestamps = &ots.Client{Calendars: c.OTSCalendars, Explorer: c.OTSExplorer}
	}
	switch c.KYBRegistry {
	case "brasilapi":
		deps.KYB = &kyb.BrasilAPI{BaseURL: c.KYBRegistryURL}
	case "sandbox":
		deps.KYB = kyb.Sandbox
	}
	if deps.Exchanges != nil {
		// Who sent each deposit, read from each network (docs/09 §6.5).
		lookups := chain.Router{}
		for network, urls := range c.SenderLookups {
			// Several URLs, comma-separated, are independent sources asked together (chain.All).
			var all chain.All
			for _, u := range strings.Split(urls, ",") {
				if u = strings.TrimSpace(u); u == "" {
					continue
				}
				switch network {
				case "bitcoin":
					all = append(all, &chain.Esplora{URL: u})
				case "ethereum", "polygon":
					all = append(all, &chain.EVM{URL: u})
				case "tron":
					all = append(all, &chain.Tron{URL: u, APIKey: c.TronAPIKey})
				}
			}
			if len(all) == 1 {
				lookups[network] = all[0]
			} else if len(all) > 1 {
				lookups[network] = all
			}
		}
		if c.SenderLookupURL != "" {
			svc := &chain.Service{URL: c.SenderLookupURL, Token: c.SenderLookupToken}
			for _, network := range []string{"bitcoin", "ethereum", "polygon", "tron", "solana"} {
				if _, ok := lookups[network]; !ok {
					lookups[network] = svc
				}
			}
		}
		if c.Env == config.Sandbox {
			// The sandbox exchange knows who sent its simulated deposits.
			for _, v := range deps.Exchanges.Venues {
				if m, ok := v.(*exchange.Memory); ok {
					for _, network := range []string{"bitcoin", "ethereum", "polygon", "tron", "solana"} {
						if _, ok := lookups[network]; !ok {
							lookups[network] = m
						}
					}
				}
			}
		}
		if len(lookups) > 0 {
			deps.Senders = lookups
		}
		switch {
		case c.TravelRuleURL != "":
			deps.TravelRule = &travelrule.Service{URL: c.TravelRuleURL, Token: c.TravelRuleToken}
		case c.Env == config.Sandbox:
			deps.TravelRule = travelrule.Sandbox{}
		}
	}
	inbox := ""
	if c.NostrHost != "" {
		inbox = "inbox@" + c.NostrHost
	}
	svc := payments.New(payments.Config{Env: c.Env, AcquirerID: c.AcquirerID, PixKey: c.PixKey, RelayURL: firstOr(c.RelaysPublic, ""), InboxAddress: inbox, PublicRelays: c.RelaysPublic, LinkBase: c.LinkBase, RootMirrors: c.RootMirrors, TransparencyKeys: c.FormerTransparencyKeys, MaxPaymentAmount: c.MaxPaymentAmount, TransparencyPadTo: c.TransparencyPadTo, PlatformDocument: c.PlatformDocument, RiskMode: c.RiskMode,
		Limits: c.Advances.Limits, ReserveDays: c.Advances.ReserveDays, Programmes: c.Advances.Programmes, RebindHold: c.RebindHold,
		ReportingName: c.ReportingName, ReportingURL: c.ReportingURL, PlatformLEI: c.PlatformLEI, TravelRuleThreshold: c.TravelRuleThreshold, TravelRuleReview: c.TravelRuleReview, TravelRuleRetention: c.TravelRuleRetention,
		CryptoFeeBps: c.CryptoFeeBps, CryptoSpreadBps: c.CryptoSpreadBps, FXFeeBps: c.FXFeeBps, FXSpreadBps: c.FXSpreadBps, IOFOutBps: c.IOFOutBps, IOFInBps: c.IOFInBps,
		RequireKYB: deps.KYB != nil, KYBAutoApprove: c.KYBAutoApprove, AuditExportPrefix: c.AuditExportPrefix, TerminalURL: c.TerminalPublicURL, TestSales: testSales(c, pools)}, deps)
	if c.BootstrapTenant != "" {
		if err := svc.BootstrapTenant(ctx, c.BootstrapTenant, c.BootstrapCapital); err != nil {
			return fmt.Errorf("bootstrap tenant: %w", err)
		}
	}
	if deps.Pix != nil && c.PixWebhookPublicURL != "" {
		if err := deps.Pix.ConfigureWebhook(ctx, c.PixKey, c.PixWebhookPublicURL); err != nil {
			log.Warn("could not register the Pix webhook (retry with the PSP)", "err", err)
		}
	}

	srv := api.New(api.Config{Env: c.Env, RatePerSecond: c.RatePerSecond, RateBurst: c.RateBurst, AuthFailuresPerMinute: c.AuthFailuresPerMinute,
		TrustProxy: c.TrustProxy, PublicURL: c.PublicURL, TravelRuleSecret: c.TravelRuleSecret, Nostr: identity, ClientCertHeader: c.ClientCertHeader,
		DisputeAlertsSecret: c.DisputeAlertsSecret}, svc, pool, log)
	disp := &webhooks.Dispatcher{Pool: pool, Logger: log, Policy: svc.WebhookPolicy(), Secrets: v}
	sender := make(chan struct{})
	go func() { defer close(sender); disp.Run(ctx, time.Second) }()
	go svc.RunNostr(ctx)
	holder := fmt.Sprintf("%s-%d-%s", hostname(), os.Getpid(), ids.ULID()[20:])
	go every(ctx, time.Minute, func() { svc.RunPeriodic(ctx, holder) })
	go every(ctx, time.Minute, func() { svc.MakeTestSales(ctx) })
	go every(ctx, time.Minute, func() { svc.WatchBooks(ctx, holder) })
	svc.RegisterMetrics(metrics.Default)
	metrics.Default.Logger = log

	servers := []*http.Server{newServer(c.HTTPAddr, srv.Handler(), c.CardPresentTimeout)}
	if c.HTTPTLS != nil {
		if servers[0].TLSConfig, err = loadTLS(c.HTTPTLS, false); err != nil {
			return err
		}
		servers[0].TLSConfig.RootCAs = nil
		if c.HTTPRequestClientCerts {
			// Partners' certificates are checked against their registered thumbprints, not a CA.
			servers[0].TLSConfig.ClientAuth = tls.RequestClientCert
		}
	}
	if c.TerminalAddr != "" {
		t, err := loadTLS(c.TerminalTLS, true)
		if err != nil || t == nil {
			return fmt.Errorf("terminal listener needs TERMINAL_TLS_CERT/KEY/CA: %v", err)
		}
		ts := newServer(c.TerminalAddr, srv.Handler(), c.CardPresentTimeout)
		ts.TLSConfig = t
		servers = append(servers, ts)
	}
	if c.PixWebhookAddr != "" {
		t, err := loadTLS(c.PixWebhookTLS, true)
		if err != nil {
			return err
		}
		t.MinVersion = tls.VersionTLS12 // PSPs' webhook clients may still negotiate TLS 1.2
		ps := newServer(c.PixWebhookAddr, srv.PixWebhookHandler(), c.CardPresentTimeout)
		ps.TLSConfig = t
		servers = append(servers, ps)
	}
	if c.MetricsAddr != "" {
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", metrics.Default.Handler())
		servers = append(servers, newServer(c.MetricsAddr, mux, c.CardPresentTimeout))
	}
	if c.OpsAddr != "" {
		// The back-office: the operator commands in a browser, behind the operators' SSO.
		bo, err := backoffice.New(backoffice.Config{Env: c.Env, PublicURL: c.OpsPublicURL, Issuer: c.Operators.Issuer, ClientID: c.OpsClientID,
			ClientSecret: c.OpsClientSecret, Domains: c.Operators.Domains, Group: c.Operators.Group}, svc, pool, log)
		if err != nil {
			return err
		}
		ops := newServer(c.OpsAddr, bo.Handler(), c.CardPresentTimeout)
		if c.OpsTLS != nil {
			// With OPS_TLS_CA, only devices holding a certificate from that CA (operators'
			// managed laptops) reach the sign-in at all.
			if ops.TLSConfig, err = loadTLS(c.OpsTLS, c.OpsTLS.CA != ""); err != nil {
				return err
			}
		}
		servers = append(servers, ops)
	}
	errc := make(chan error, len(servers))
	for _, s := range servers {
		go func(s *http.Server) {
			log.Info("listening", "addr", s.Addr, "tls", s.TLSConfig != nil)
			if s.TLSConfig != nil {
				errc <- s.ListenAndServeTLS("", "")
			} else {
				errc <- s.ListenAndServe()
			}
		}(s)
	}
	select {
	case <-ctx.Done():
	case err := <-errc:
		return err
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(shutdown)
	}
	select { // the webhooks on their way, so that none is sent twice
	case <-sender:
	case <-shutdown.Done():
	}
	return nil
}

// newServer sets every timeout, so slow or idle clients (slowloris) cannot hold connections.
// Writes may take as long as a card-present authorization plus a margin.
func newServer(addr string, h http.Handler, authTimeout time.Duration) *http.Server {
	return &http.Server{
		Addr: addr, Handler: h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      authTimeout + 20*time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}
}

func firstOr(xs []string, d string) string {
	if len(xs) > 0 {
		return xs[0]
	}
	return d
}

func every(ctx context.Context, d time.Duration, f func()) {
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			f()
		}
	}
}

func releaseDue(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("release-due", flag.ExitOnError)
	date := fs.String("date", time.Now().Format("2006-01-02"), "release receivables due on or before this date")
	_ = fs.Parse(args)
	day, err := time.Parse("2006-01-02", *date)
	if err != nil {
		return err
	}
	return withDB(ctx, func(pool *pgxpool.Pool) error {
		svc := payments.New(payments.Config{}, payments.Deps{Pool: pool, Ledger: ledger.New(pool, log), Logger: log})
		n, err := svc.ReleaseDue(ctx, day.Add(12*time.Hour))
		log.Info("released", "count", n)
		return err
	})
}

func settle(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("settle", flag.ExitOnError)
	tenant := fs.String("tenant", "", "tenant UUID")
	brand := fs.String("brand", "visa", "scheme")
	report := fs.String("report", "", "settlement report ID (idempotency key)")
	amount := fs.Int64("amount", 0, "amount received, centavos")
	actor := fs.String("actor", "", "operator identity, kept in the audit trail")
	_ = fs.Parse(args)
	if *tenant == "" || *report == "" || *amount <= 0 {
		return errors.New("-tenant, -report and -amount are required (recon-card is the normal path)")
	}
	who, err := operatorIdentity(ctx, *actor)
	if err != nil {
		return err
	}
	*actor = who
	return withDB(ctx, func(pool *pgxpool.Pool) error {
		svc := payments.New(payments.Config{}, payments.Deps{Pool: pool, Ledger: ledger.New(pool, log), Logger: log})
		return svc.RecordSchemeSettlement(ctx, *tenant, *brand, *report, *amount, *actor)
	})
}

// tsaRoots is the pool the time-stamping authorities must chain to: TSA_ROOTS, or the
// system's roots.
func tsaRoots(path string) (*x509.CertPool, error) {
	if path == "" {
		return x509.SystemCertPool()
	}
	b, err := os.ReadFile(path) // #nosec G304 G703 -- set by the operator
	if err != nil {
		return nil, fmt.Errorf("TSA_ROOTS: %w", err)
	}
	p := x509.NewCertPool()
	if !p.AppendCertsFromPEM(b) {
		return nil, fmt.Errorf("TSA_ROOTS: no certificates in %s", path)
	}
	return p, nil
}

// terminalCA builds the terminal CA from its certificate and its key: a KMS key in production,
// a PEM file outside it. nil without TERMINAL_CA_CERT.
func terminalCA(ctx context.Context, c *config.Config) (*terminalpki.CA, error) {
	if c.TerminalCACert == "" {
		return nil, nil
	}
	cert, err := terminalpki.LoadCert(c.TerminalCACert)
	if err != nil {
		return nil, fmt.Errorf("TERMINAL_CA_CERT: %w", err)
	}
	var signer crypto.Signer
	if c.TerminalCAKMSKeyID != "" {
		signer, err = terminalpki.NewAWSKMSSigner(ctx, c.TerminalCAKMSKeyID, c.AWSRegion)
	} else {
		signer, err = terminalpki.LoadKey(c.TerminalCAKey)
	}
	if err != nil {
		return nil, err
	}
	ca, err := terminalpki.New(cert, signer)
	if err != nil {
		return nil, err
	}
	if c.TerminalTLS != nil && c.TerminalTLS.CA != "" {
		if err := ca.TrustedBy(c.TerminalTLS.CA); err != nil {
			return nil, err
		}
	}
	return ca, nil
}

// attestor builds the device attestation verifier from the configured roots; nil keeps the
// sandbox behaviour (evidence recorded, not verified).
// exchanges builds the crypto venues EXCHANGES names; the sandbox runs its own when none is.
func exchanges(c *config.Config) (*exchange.Router, error) {
	names := c.Exchanges
	if len(names) == 0 && c.Env == config.Sandbox {
		names = []string{"sandbox"}
	}
	if len(names) == 0 {
		return nil, nil
	}
	r := &exchange.Router{}
	for _, n := range names {
		switch n {
		case "sandbox":
			r.Venues = append(r.Venues, exchange.NewMemory("simex"))
		case "binance":
			r.Venues = append(r.Venues, &exchange.Binance{APIKey: c.BinanceKey, SecretKey: c.BinanceSecret})
		case "kraken":
			r.Venues = append(r.Venues, &exchange.Kraken{APIKey: c.KrakenKey, SecretKey: c.KrakenSecret, WithdrawKeys: c.KrakenWithdrawKeys})
		case "coinbase":
			k, err := exchange.ParseCoinbaseKey(c.CoinbaseKeyPEM)
			if err != nil {
				return nil, err
			}
			r.Venues = append(r.Venues, &exchange.Coinbase{KeyName: c.CoinbaseKeyName, Key: k})
		default:
			return nil, fmt.Errorf("EXCHANGES: unknown venue %q (binance, kraken, coinbase, sandbox)", n)
		}
	}
	log.Info("crypto venues", "venues", names)
	return r, nil
}

// currencyProvider is where foreign currency is held and paid from, or nil.
func currencyProvider(c *config.Config) fx.Provider {
	switch {
	case c.FXProvider == "wise":
		return &fx.Wise{BaseURL: c.WiseURL, Token: c.WiseToken, ProfileID: c.WiseProfile}
	case c.FXProvider == "sandbox" || (c.FXProvider == "" && c.Env == config.Sandbox):
		return fx.NewMemory()
	}
	return nil
}

func attestor(ctx context.Context, c *config.Config) (payments.Attestor, error) {
	if c.AppAttestRoots == "" && c.AndroidAttestationRoots == "" {
		return nil, nil
	}
	pool := func(file string) (*x509.CertPool, error) {
		pem, err := os.ReadFile(file) // #nosec G304 -- a path the operator configures
		if err != nil {
			return nil, err
		}
		p := x509.NewCertPool()
		if !p.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s holds no PEM certificates", file)
		}
		return p, nil
	}
	var a payments.VerifyingAttestor
	if c.AppAttestRoots != "" {
		roots, err := pool(c.AppAttestRoots)
		if err != nil {
			return nil, err
		}
		a.AppAttest = &attest.AppAttestConfig{Roots: roots, AppID: c.AppAttestAppID, Production: c.AppAttestProduction}
	}
	if c.AndroidAttestationRoots != "" {
		roots, err := pool(c.AndroidAttestationRoots)
		if err != nil {
			return nil, err
		}
		a.KeyAttestation = &attest.KeyAttestationConfig{Roots: roots, PackageName: c.AndroidPackage, SigningDigests: c.AndroidSigningDigests}
		if c.AndroidAttestationStatus != "off" {
			// Google's certificate status list, refreshed hourly; attestations are refused
			// while it is missing or older than three days.
			src := &attest.RevocationSource{Location: c.AndroidAttestationStatus}
			first, cancel := context.WithTimeout(ctx, 15*time.Second) // never hold the start for long
			if err := src.Refresh(first); err != nil {
				log.Error("attestation status list", "location", src.Location, "err", err)
			}
			cancel()
			go func() {
				t := time.NewTicker(time.Hour)
				defer t.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-t.C:
						if err := src.Refresh(ctx); err != nil {
							log.Error("attestation status list", "location", src.Location, "err", err)
						}
					}
				}
			}()
			a.KeyAttestation.Revocations = src.Current
		}
	}
	log.Info("device attestation", "app_attest", a.AppAttest != nil, "android_key_attestation", a.KeyAttestation != nil,
		"android_status_list", a.KeyAttestation != nil && a.KeyAttestation.Revocations != nil)
	return a, nil
}

// closeDay closes a Brasília business day into statements and a transparency root by hand
// (the serve process does it every night after StatementHour, and it sends what this command
// signs). Closing a day twice is a no-op.
func closeDay(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("close-day", flag.ExitOnError)
	date := fs.String("date", time.Now().In(payments.BRT).AddDate(0, 0, -1).Format("2006-01-02"), "Brasília business day to close")
	_ = fs.Parse(args)
	day, err := time.ParseInLocation("2006-01-02", *date, payments.BRT)
	if err != nil {
		return err
	}
	c, err := config.Read()
	if err != nil {
		return err
	}
	keys, err := authors(ctx, c)
	if err != nil {
		return err
	}
	if keys.receipts == nil || keys.transparency == nil {
		return errors.New("close-day signs statements and the root: set SIGNER_URL (with SIGNER_TLS_*), or RECEIPTS_SECRET_HEX and TRANSPARENCY_SECRET_HEX in the sandbox")
	}
	return withDB(ctx, func(pool *pgxpool.Pool) error {
		deps := payments.Deps{Pool: pool, Ledger: ledger.New(pool, log), Logger: log, Transparency: keys.transparency, Inbox: keys.inbox,
			Receipts: &receipts.Issuer{Author: keys.receipts}}
		if len(c.Relays) > 0 {
			deps.Publisher = &receipts.Publisher{Relays: c.Relays} // the running platform sends
		}
		root, err := payments.New(payments.Config{RelayURL: firstOr(c.RelaysPublic, ""), RootMirrors: c.RootMirrors, TransparencyPadTo: c.TransparencyPadTo}, deps).CloseDay(ctx, day)
		if err != nil {
			return err
		}
		log.Info("day closed", "date", root.Date, "root", root.Root, "tree_size", root.TreeSize, "root_event", root.Event.ID)
		return nil
	})
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "platform"
	}
	return h
}
