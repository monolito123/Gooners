// Package payments is the business core: payment intents, card-present authorizations,
// Pix charges, refunds, receivables, risk-priced payouts and the ledger journals for each.
package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/monolito123/Gooners/payments/platform/internal/attest"
	"github.com/monolito123/Gooners/payments/platform/internal/authswitch"
	"github.com/monolito123/Gooners/payments/platform/internal/brokerage"
	"github.com/monolito123/Gooners/payments/platform/internal/carddata"
	"github.com/monolito123/Gooners/payments/platform/internal/db"
	"github.com/monolito123/Gooners/payments/platform/internal/exchange"
	"github.com/monolito123/Gooners/payments/platform/internal/fx"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/kyb"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/ots"
	"github.com/monolito123/Gooners/payments/platform/internal/pixout"
	"github.com/monolito123/Gooners/payments/platform/internal/pricing"
	"github.com/monolito123/Gooners/payments/platform/internal/receipts"
	"github.com/monolito123/Gooners/payments/platform/internal/registrar"
	"github.com/monolito123/Gooners/payments/platform/internal/risk"
	"github.com/monolito123/Gooners/payments/platform/internal/taxid"
	"github.com/monolito123/Gooners/payments/platform/internal/terminalpki"
	"github.com/monolito123/Gooners/payments/platform/internal/tsa"
	"github.com/monolito123/Gooners/payments/platform/internal/vault"
	"github.com/monolito123/Gooners/payments/platform/internal/webhooks"
	"github.com/monolito123/Gooners/payments/platform/internal/worm"
	"github.com/monolito123/Gooners/payments/platform/pkg/apipix"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// Config of the service.
type Config struct {
	Env             string // sandbox or production
	Currency        string // BRL
	CurrencyNumeric string // 986
	AcquirerID      string
	PixKey          string        // the platform's receiving key at its PSP (merchants are credited in the ledger)
	PixExpiry       time.Duration // charge validity
	Costs           pricing.Costs
	QuoteTTL        time.Duration
	// Limits bound what is advanced to each risk tier; ReserveDays is how long the rolling
	// reserve is held; Programmes are the schemes' monitoring thresholds. Zero values take the
	// defaults (pricing.DefaultLimits, 90 days, risk.DefaultProgrammes).
	Limits      pricing.Limits
	ReserveDays int
	Programmes  []risk.Programme
	// RebindHold is how long money may not leave a merchant after its root key was replaced
	// (docs/03 §4.4). Default 24 hours.
	RebindHold time.Duration
	RelayURL   string
	// InboxAddress is the NIP-05 name of whoever writes to merchants on Nostr (notices.go):
	// inbox@ the host that serves /.well-known/nostr.json.
	InboxAddress string
	// PublicRelays are the relays anybody can read (RELAYS_PUBLIC): a merchant's public profile
	// names them (publicprofile.go).
	PublicRelays []string
	// LinkBase is where payment links begin (PAYMENT_LINK_BASE): https://pay.goonerspay.example/l.
	// Without it there are none.
	LinkBase string
	// RootMirrors are public relays the platform does not run, which get the daily public
	// roots and the hourly heads of the audit trail too (docs/03 §6.6).
	RootMirrors []string
	// TransparencyKeys are the public keys (hex) that signed what the audit trail is compared with:
	// the transparency signer's, which New adds, and those it had before.
	TransparencyKeys []string
	// TerminalURL is the terminal listener's address (https), sent with each certificate.
	TerminalURL string
	Now         func() time.Time
	// MaxPaymentAmount caps one payment intent (centavos), limiting what a stolen credential
	// can charge or move in one request. Default R$ 1.000.000,00; never above MaxAmount.
	MaxPaymentAmount int64
	// TransparencyPadTo pads each day's transparency log to a multiple of this many leaves
	// (docs/03 §6.4). Default 4096.
	TransparencyPadTo int
	// PlatformDocument is the platform's CNPJ: the beneficiary of the assignments it registers,
	// and the declarant of the DeCripto.
	PlatformDocument string
	// ReportingName and ReportingURL identify the platform in the DeCripto (record 0000).
	ReportingName, ReportingURL string
	// RiskMode is how the fraud shield acts on card-present sales: enforce (default),
	// shadow (assess and record only) or off.
	RiskMode string
	// TestSales show every minute that the card routes work (testsales.go).
	TestSales []TestSale
	// Crypto and FX pricing in basis points (docs/09); zero takes the defaults.
	CryptoFeeBps, CryptoSpreadBps int
	FXFeeBps, FXSpreadBps         int
	// IOF on foreign exchange, in basis points: reais going abroad, currency coming in.
	IOFOutBps, IOFInBps int
	// PlatformLEI is the platform's Legal Entity Identifier, sent as the originating
	// provider's in travel-rule messages when it has one (its CNPJ goes otherwise).
	PlatformLEI string
	// TravelRuleThreshold is the value (centavos) from which a withdrawal carries
	// travel-rule data. Zero, the default, is every withdrawal: Resolução BCB 520/2025 sets
	// no minimum.
	TravelRuleThreshold int64
	// TravelRuleReview is the value (centavos) from which a deposit that arrived with no
	// identification of its originator opens a compliance review. Default R$ 5.000,00.
	TravelRuleReview int64
	// TravelRuleRetention is how long the personal data of the travel rule is kept before it
	// is redacted. Default ten years (Circular BCB 3.978/2020, art. 67).
	TravelRuleRetention time.Duration
	// RequireKYB starts new merchants in kyb_in_review outside production too (production
	// always does). KYBAutoApprove activates a merchant whose KYB check comes back approved;
	// without it an operator activates it. KYBPolicy tunes the check.
	RequireKYB, KYBAutoApprove bool
	KYBPolicy                  kyb.Policy
	// SignsElsewhere is an operator's command: it holds no signing key, and the running platform
	// signs the receipts of the sales it books.
	SignsElsewhere bool
	// AuditExportPrefix is put before the audit copies' keys in the WORM store ("prod/").
	AuditExportPrefix string
}

// MaxAmount is the largest amount the rails carry: DE 4 is n12 (twelve digits of centavos)
// and an API Pix valor has at most ten integer digits; both stop at R$ 9.999.999.999,99.
const MaxAmount int64 = 999_999_999_999

// Service wires the components.
type Service struct {
	cfg          Config
	pool         *pgxpool.Pool
	ledger       *ledger.Ledger
	sw           *authswitch.Switch
	vault        *vault.Vault
	dec          carddata.Decryptor
	pins         carddata.PINTranslator
	pix          *apipix.Client
	payout       pixout.Sender
	receipts     *receipts.Issuer
	publisher    *receipts.Publisher
	inbox        nostr.Author
	attest       Attestor
	transparency nostr.Author
	registrar    registrar.Registrar
	log          *slog.Logger
	baselines    sync.Map // tenant/merchant → baseline (risk.go)
	volumes      sync.Map // tenant/merchant → volumeCache (advances.go)
	exchanges    *exchange.Router
	fx           fx.Provider
	broker       brokerage.Broker
	screener     AddressScreener
	senders      SenderLookup
	travelRule   TravelRuleProvider
	terminalCA   *terminalpki.CA
	kyb          kyb.Registry
	stamps       []*tsa.Client
	ots          *ots.Client
	worm         worm.Store
	play         *attest.PlayIntegrity
	outside      *http.Client  // to addresses somebody else gave: public ones only, outside the sandbox
	nostrDue     chan struct{} // something was queued for the relays (nostr.go)
	opened       sync.Map      // tenant/account → true: ledger accounts opened (crypto.go)
	blocks       blockCache    // app versions stopped (versions.go)
	tests        testSales
}

// Deps are the service's collaborators. Pix, Payout, Receipts and Publisher are optional.
type Deps struct {
	Pool      *pgxpool.Pool
	Ledger    *ledger.Ledger
	Switch    *authswitch.Switch
	Vault     *vault.Vault
	Decryptor carddata.Decryptor
	// PINs translates readers' online PIN blocks to the network's PIN key; nil refuses them.
	PINs      carddata.PINTranslator
	Pix       *apipix.Client
	Payout    pixout.Sender
	Receipts  *receipts.Issuer
	Publisher *receipts.Publisher
	// Inbox writes to merchants on Nostr (notices.go); nil writes to nobody.
	Inbox    nostr.Author
	Attestor Attestor // device attestation; required in production
	// Transparency signs the daily public roots (kind 7715) and the hourly heads of the audit trail
	// (kind 7716). With Receipts, it turns on daily statements; in production it is the attested
	// enclave signer.
	Transparency nostr.Author
	// Registrar registers receivable units and the platform's contract effects before any
	// advance (docs/07 §1.6). Required in production; the sandbox uses an in-memory one.
	Registrar registrar.Registrar
	// Exchanges trade and hold crypto-assets (docs/09); nil turns crypto off.
	Exchanges *exchange.Router
	// FX converts currency and holds merchants' international accounts; nil turns it off.
	FX fx.Provider
	// Broker routes merchants' orders to B3; nil turns investments off.
	Broker brokerage.Broker
	// Screener checks withdrawal addresses against sanctions lists before anything is sent
	// (docs/09 §6.1). Without one, withdrawals are refused.
	Screener AddressScreener
	// Senders finds who sent each crypto deposit, so screening can clear them before the
	// deposit settles (docs/09 §6.5). Without one, every deposit is held for compliance.
	Senders SenderLookup
	// TravelRule sends travel-rule data to the provider receiving a withdrawal (docs/09
	// §6.6). Without one, withdrawals to other providers are refused.
	TravelRule TravelRuleProvider
	// TerminalCA issues terminals' client certificates from their CSRs (docs/05 §2.4); nil
	// leaves certificates to an external terminal PKI.
	TerminalCA *terminalpki.CA
	// KYB reads new merchants' CNPJ registrations (docs/04 §2.5); with Config.RequireKYB, the
	// periodic job checks every merchant in kyb_in_review. nil leaves KYB to operators.
	KYB kyb.Registry
	// Timestamps are the RFC 3161 authorities that date each daily transparency root.
	Timestamps []*tsa.Client
	// OpenTimestamps dates the same roots in Bitcoin's blocks.
	OpenTimestamps *ots.Client
	// Audit copies each hour's audit rows to WORM storage (S3 Object Lock); nil keeps them in
	// the database only.
	Audit worm.Store
	// PlayIntegrity checks the Google verdict each Android card sale carries; nil skips it.
	PlayIntegrity *attest.PlayIntegrity
	Logger        *slog.Logger
}

// New returns the service.
func New(cfg Config, d Deps) *Service {
	if cfg.Currency == "" {
		cfg.Currency, cfg.CurrencyNumeric = "BRL", "986"
	}
	if cfg.PixExpiry == 0 {
		cfg.PixExpiry = 30 * time.Minute
	}
	if cfg.QuoteTTL == 0 {
		cfg.QuoteTTL = 15 * time.Minute
	}
	if cfg.Costs.TierSpread == nil {
		cfg.Costs = pricing.DefaultCosts
	}
	if cfg.Limits == nil {
		cfg.Limits = pricing.DefaultLimits
	}
	if cfg.ReserveDays <= 0 {
		cfg.ReserveDays = pricing.ReserveDays
	}
	if cfg.RebindHold <= 0 {
		cfg.RebindHold = 24 * time.Hour
	}
	if cfg.Programmes == nil {
		cfg.Programmes = risk.DefaultProgrammes
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MaxPaymentAmount <= 0 || cfg.MaxPaymentAmount > MaxAmount {
		cfg.MaxPaymentAmount = 100_000_000
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.Transparency != nil {
		cfg.TransparencyKeys = append([]string{d.Transparency.Public()}, cfg.TransparencyKeys...)
	}
	if cfg.TravelRuleReview <= 0 {
		cfg.TravelRuleReview = 500_000
	}
	if cfg.TravelRuleRetention <= 0 {
		cfg.TravelRuleRetention = 10 * 365 * 24 * time.Hour
	}
	s := &Service{cfg: cfg, pool: d.Pool, ledger: d.Ledger, sw: d.Switch, vault: d.Vault, dec: d.Decryptor, pins: d.PINs,
		pix: d.Pix, payout: d.Payout, receipts: d.Receipts, publisher: d.Publisher, inbox: d.Inbox, attest: d.Attestor, transparency: d.Transparency, registrar: d.Registrar, log: d.Logger,
		exchanges: d.Exchanges, fx: d.FX, broker: d.Broker, screener: d.Screener, senders: d.Senders, travelRule: d.TravelRule, terminalCA: d.TerminalCA, kyb: d.KYB, stamps: d.Timestamps, ots: d.OpenTimestamps, worm: d.Audit, play: d.PlayIntegrity, nostrDue: make(chan struct{}, 1)}
	s.outside = s.WebhookPolicy().Client(10 * time.Second)
	s.tests.worked, s.tests.broken = map[string]time.Time{}, map[string]bool{}
	for _, t := range cfg.TestSales {
		for _, site := range t.Sites {
			s.tests.worked[site] = time.Now()
		}
	}
	return s
}

// Errors surfaced to the API as problem details.
var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
	ErrInvalid  = errors.New("invalid request")
	ErrDisabled = errors.New("not configured")
	ErrDeclined = errors.New("declined")
	ErrFunds    = errors.New("insufficient funds")
	ErrExpired  = errors.New("expired")
	// ErrUnavailable is an upstream the operation needs (the receivables registrar) not answering.
	ErrUnavailable = errors.New("upstream unavailable")
	ErrSandboxed   = errors.New("not allowed outside the sandbox")
	// ErrScreened is a destination sanctions screening refused.
	ErrScreened = errors.New("refused by sanctions screening")
	// ErrTravelRuleRejected is a withdrawal the receiving provider refused on its travel-rule
	// data (an unknown account, a beneficiary that does not match).
	ErrTravelRuleRejected = errors.New("refused by the receiving provider")
)

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// ---------------------------------------------------------------- tenants and merchants

// BootstrapTenant creates the tenant's platform accounts. In the sandbox it also funds the
// settlement bank account with opening capital so instant releases can be backed.
func (s *Service) BootstrapTenant(ctx context.Context, tenantID string, sandboxCapital int64) error {
	if err := s.ledger.BootstrapTenant(ctx, tenantID, s.cfg.Currency); err != nil {
		return err
	}
	if sandboxCapital > 0 {
		if s.cfg.Env == "production" {
			return ErrSandboxed
		}
		j := ledger.NewJournal(tenantID, ids.New("jr"), "opening-capital", "opening_capital", "",
			[]ledger.Posting{{Account: ledger.AccSettlementBank, Direction: ledger.Debit, Amount: sandboxCapital}, {Account: ledger.AccEquityCapital, Direction: ledger.Credit, Amount: sandboxCapital}})
		if _, err := s.ledger.Post(ctx, j); err != nil {
			return err
		}
	}
	return nil
}

// MerchantInput creates a merchant.
type MerchantInput struct {
	LegalName, TradeName, Document, MCC, SchemeMID, City string
	RootNpub                                             string
	PixKey, PixKeyType                                   string
	Plan                                                 pricing.Plan
	KYB                                                  map[string]any // address, representatives, contact
}

// Merchant as returned by the API.
type Merchant struct {
	ID        string       `json:"id"`
	Object    string       `json:"object"`
	AccountID string       `json:"account_id"`
	LegalName string       `json:"legal_name"`
	TradeName string       `json:"trade_name"`
	MCC       string       `json:"mcc"`
	SchemeMID string       `json:"scheme_mid"`
	City      string       `json:"city"`
	RootNpub  string       `json:"root_npub,omitempty"`
	Plan      pricing.Plan `json:"plan"`
	// RiskTier prices and limits the merchant's advances now: its plan's tier, lowered one
	// level by each of RiskReasons.
	RiskTier    string   `json:"risk_tier"`
	RiskReasons []string `json:"risk_reasons,omitempty"`
	Status      string   `json:"status"`
	StatusNote  string   `json:"status_reason,omitempty"`
	// PayoutsFrozen is why money may not leave the merchant's accounts now (rootkeys.go).
	PayoutsFrozen *PayoutFreeze `json:"payouts_frozen,omitempty"`
	// KYB is the onboarding check's outcome and what the partner may see of it.
	KYB *KYBResult `json:"kyb,omitempty"`
	// NostrNotices say where the merchant is told what happens to it (notices.go).
	NostrNotices *NostrNotices `json:"nostr_notices,omitempty"`
	CreatedAt    string        `json:"created_at,omitempty"`
	rootPubHex   string
	document     string
	pixKey       string
	pixKeyType   string
}

// CreateMerchant registers a merchant and opens its ledger accounts. KYB happens before
// this call (in production the merchant starts as kyb_in_review).
func (s *Service) CreateMerchant(ctx context.Context, tenantID string, in MerchantInput) (*Merchant, error) {
	if in.LegalName == "" || in.TradeName == "" || len(in.MCC) != 4 || in.City == "" {
		return nil, invalid("legal_name, trade_name, mcc (4 digits) and city (legal.city or legal.address.city) are required")
	}
	if in.SchemeMID == "" {
		// Sub-acquirer model: the platform assigns the merchant ID sent in DE 42 (registered with the sponsor).
		u := ids.ULID()
		mid := make([]byte, 0, 15)
		for i := len(u) - 1; i >= 0 && len(mid) < 15; i-- {
			mid = append(mid, '0'+u[i]%10)
		}
		in.SchemeMID = string(mid)
	}
	if !taxid.CPF(in.Document) && !taxid.CNPJ(in.Document) {
		return nil, invalid("document must be a valid CPF (11 digits) or CNPJ (14 characters, letters in capitals) without punctuation")
	}
	if in.PixKey != "" || in.PixKeyType != "" {
		var err error
		if in.PixKeyType, in.PixKey, err = normalizePixKey(in.PixKeyType, in.PixKey); err != nil {
			return nil, err
		}
	}
	rootHex := ""
	if in.RootNpub != "" {
		h, err := nostr.DecodeNpub(in.RootNpub)
		if err != nil {
			return nil, invalid("root_npub: %v", err)
		}
		rootHex = h
	}
	if in.Plan.CreditBps == 0 && in.Plan.DebitBps == 0 {
		in.Plan = pricing.DefaultPlan
	}
	if s.cfg.Env != "sandbox" && pricing.Better(in.Plan.Tier, pricing.DefaultPlan.Tier) {
		// The tier decides how much of the platform's money the merchant is advanced: a partner
		// may ask for a lower one, and operators raise it once the merchant has a history.
		return nil, invalid("a new merchant starts at tier %s or lower: operators raise its tier once it has a history", pricing.DefaultPlan.Tier)
	}
	id := ids.New("mer")
	m := &Merchant{ID: id, Object: "merchant", AccountID: "acc_" + id[4:], LegalName: in.LegalName, TradeName: in.TradeName, MCC: in.MCC,
		SchemeMID: in.SchemeMID, City: in.City, RootNpub: in.RootNpub, Plan: in.Plan, RiskTier: pricing.Lower(in.Plan.Tier, 0), Status: "active", rootPubHex: rootHex}
	if s.cfg.Env == "production" || s.cfg.RequireKYB {
		m.Status = "kyb_in_review"
	}
	plan, _ := json.Marshal(in.Plan)
	var kyb []byte
	if len(in.KYB) > 0 {
		kyb, _ = json.Marshal(in.KYB)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO merchants (id, tenant_id, account_id, legal_name, trade_name, document, mcc, scheme_mid, city, root_pubkey, pix_key, pix_key_type, plan, kyb, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NULLIF($10, ''), NULLIF($11, ''), NULLIF($12, ''), $13, $14, $15)`,
		m.ID, tenantID, m.AccountID, m.LegalName, m.TradeName, in.Document, m.MCC, m.SchemeMID, m.City, rootHex, in.PixKey, in.PixKeyType, plan, kyb, m.Status); err != nil {
		return nil, err
	}
	if err := s.ledger.OpenMerchant(ctx, tenantID, m.ID, s.cfg.Currency); err != nil {
		return nil, err
	}
	return m, nil
}

func (s *Service) merchant(ctx context.Context, q pgx.Row) (*Merchant, error) {
	m := &Merchant{Object: "merchant"}
	var plan []byte
	var created time.Time
	var kybResult []byte
	var frozen *string
	var frozenUntil, stopped *time.Time
	var noticeKey *string
	var noticeRelays, noticeEvents []string
	err := q.Scan(&m.ID, &m.AccountID, &m.LegalName, &m.TradeName, &m.document, &m.MCC, &m.SchemeMID, &m.City, &m.rootPubHex, &m.pixKey, &m.pixKeyType, &plan, &m.Status, &m.StatusNote, &created, &kybResult,
		&frozen, &frozenUntil, &stopped, &noticeKey, &noticeRelays, &noticeEvents, &m.RiskReasons)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(plan, &m.Plan)
	m.RiskTier = pricing.Lower(m.Plan.Tier, len(m.RiskReasons))
	m.PayoutsFrozen = s.stopFreeze(freezeInForce(frozen, frozenUntil, s.cfg.Now()), stopped)
	m.KYB = kybSummary(kybResult)
	m.NostrNotices = s.nostrNotices(noticeKey, noticeRelays, noticeEvents)
	m.CreatedAt = created.UTC().Format(time.RFC3339)
	if m.rootPubHex != "" {
		m.RootNpub, _ = nostr.EncodeNpub(m.rootPubHex)
	}
	return m, nil
}

const merchantCols = `id, account_id, legal_name, trade_name, document, mcc, scheme_mid, city, COALESCE(root_pubkey, ''), COALESCE(pix_key, ''), COALESCE(pix_key_type, ''), plan, status, COALESCE(status_reason, ''), created_at, kyb_result,
	payouts_frozen_reason, payouts_frozen_until, ` + stoppedDevice + `, notice_pubkey, notice_relays, notice_events,
	ARRAY(SELECT d.reason FROM risk_downgrades d WHERE d.merchant_id = merchants.id AND d.cleared_at IS NULL ORDER BY d.created_at, d.reason)`

// GetMerchant loads a merchant.
func (s *Service) GetMerchant(ctx context.Context, tenantID, id string) (*Merchant, error) {
	return s.merchant(ctx, s.pool.QueryRow(ctx, `SELECT `+merchantCols+` FROM merchants WHERE tenant_id = $1 AND id = $2`, tenantID, id))
}

func (s *Service) merchantByAccount(ctx context.Context, tenantID, accountID string) (*Merchant, error) {
	return s.merchant(ctx, s.pool.QueryRow(ctx, `SELECT `+merchantCols+` FROM merchants WHERE tenant_id = $1 AND account_id = $2`, tenantID, accountID))
}

// Terminal is a registered acceptance device.
type Terminal struct {
	ID         string `json:"terminal_id"`
	Object     string `json:"object"`
	MerchantID string `json:"merchant_id"`
	Type       string `json:"type"`
	Status     string `json:"status"`
	// Certificate is the client certificate the platform just issued (PEM), returned once,
	// when issued; the SHA-256 and expiry stay on the terminal.
	Certificate          string     `json:"certificate,omitempty"`
	CertificateSHA256    string     `json:"certificate_sha256,omitempty"`
	CertificateExpiresAt *time.Time `json:"certificate_expires_at,omitempty"`
	KeySecurityLevel     string     `json:"key_security_level,omitempty"`
	// URL is where the terminal sends its card sales over mutual TLS with that certificate.
	URL string `json:"terminal_url,omitempty"`
}

// RegisterTerminal creates a terminal ID (DE 41) bound to a certificate the terminal PKI
// issued elsewhere (certFingerprint, its SHA-256), or to none yet; RegisterTerminalCSR has
// the platform issue it.
func (s *Service) RegisterTerminal(ctx context.Context, tenantID, merchantID, typ, certFingerprint string) (*Terminal, error) {
	return s.registerTerminal(ctx, tenantID, merchantID, typ, certFingerprint, nil)
}

func (s *Service) registerTerminal(ctx context.Context, tenantID, merchantID, typ, certFingerprint string, req *TerminalCertificateRequest) (*Terminal, error) {
	m, err := s.GetMerchant(ctx, tenantID, merchantID)
	if err != nil {
		return nil, err
	}
	if m.Status != MerchantActive && m.Status != MerchantKYBInReview {
		return nil, fmt.Errorf("%w: merchant %s is %s", ErrMerchantInactive, m.ID, m.Status)
	}
	if typ == "" {
		typ = "mpoc_cots"
	}
	if req != nil && s.terminalCA == nil {
		return nil, ErrNoTerminalCA
	}
	if certFingerprint != "" {
		// A certificate belongs to one terminal, of whichever partner: one registered twice would
		// authenticate as the terminal the lookup found, so another merchant's sales could land here.
		var taken bool
		if err := s.pool.QueryRow(db.Everywhere(ctx), `SELECT EXISTS (SELECT 1 FROM terminals WHERE cert_fingerprint = $1 OR prev_cert_fingerprint = $1)`, certFingerprint).
			Scan(&taken); err != nil {
			return nil, err
		}
		if taken {
			return nil, fmt.Errorf("%w: that certificate is already registered to a terminal", ErrConflict)
		}
	}
	var t *Terminal
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		for i := 0; ; i++ {
			u := ids.ULID()
			id := "T" + u[len(u)-7:]
			res, err := tx.Exec(ctx, `INSERT INTO terminals (id, tenant_id, merchant_id, type, cert_fingerprint) VALUES ($1, $2, $3, $4, NULLIF($5, ''))
				ON CONFLICT (id) DO NOTHING`, id, tenantID, merchantID, typ, certFingerprint)
			if db.IsUniqueViolation(err) {
				return fmt.Errorf("%w: that certificate is already registered to a terminal", ErrConflict)
			}
			if err != nil {
				return err
			}
			if res.RowsAffected() == 1 {
				t = &Terminal{ID: id, Object: "terminal", MerchantID: merchantID, Type: typ, Status: "active", CertificateSHA256: certFingerprint}
				break
			}
			if i == 4 {
				return errors.New("could not allocate a terminal ID")
			}
		}
		if req == nil {
			return nil
		}
		// The certificate names the new terminal ID, so it is issued inside the transaction:
		// a refused CSR or an unreachable CA leaves no terminal without its certificate.
		return s.certify(ctx, tx, tenantID, t, *req, "")
	})
	if err != nil {
		return nil, err
	}
	return t, nil
}

// TerminalByFingerprint finds the terminal bound to a client certificate: its current one,
// or the one its last renewal replaced until the terminal first presents the new one. A
// phone's terminal also names its device, whose attestation rules still apply to its sales.
func (s *Service) TerminalByFingerprint(ctx context.Context, fp string) (tenantID, terminalID, deviceID string, err error) {
	var current, pending bool
	err = s.pool.QueryRow(ctx, `SELECT tenant_id::text, id, COALESCE(device_id, ''), cert_fingerprint = $1, prev_cert_fingerprint IS NOT NULL FROM terminals
		WHERE (cert_fingerprint = $1 OR prev_cert_fingerprint = $1) AND status = 'active' ORDER BY cert_fingerprint = $1 DESC LIMIT 1`, fp).
		Scan(&tenantID, &terminalID, &deviceID, &current, &pending)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", "", ErrNotFound
	}
	if err == nil && current && pending {
		// The terminal holds its new certificate: the one it replaced stops working.
		_, err = s.pool.Exec(ctx, `UPDATE terminals SET prev_cert_fingerprint = NULL WHERE id = $1 AND cert_fingerprint = $2`, terminalID, fp)
	}
	return tenantID, terminalID, deviceID, err
}

// ---------------------------------------------------------------- journals with safeguarding legs

// Every journal that creates client money (e-money) also moves the same amount into the
// safeguarding reserve, so invariant L5 holds after every posting (docs/04 §3.6).

func releaseInstant(m string, payable, fee, reserve int64) []ledger.Posting {
	ps := ledger.InstantRelease(m, payable, fee, reserve)
	if payable == fee {
		return ps
	}
	return append(ps, ledger.SafeguardTopup(payable-fee)...) // the reserve is client money too
}

func releaseScheduled(m string, payable int64) []ledger.Posting {
	return append(ledger.ScheduledRelease(m, payable), ledger.SafeguardTopup(payable)...)
}

func pixReceived(m string, n, fee int64) []ledger.Posting {
	ps := ledger.PixReceived(m, n, fee)
	return append(ps, ledger.Posting{Account: ledger.AccSafeguardingReserve, Direction: ledger.Debit, Amount: n - fee},
		ledger.Posting{Account: ledger.AccPixSettlement, Direction: ledger.Credit, Amount: n - fee})
}

func outflowConfirmed(n int64) []ledger.Posting {
	return []ledger.Posting{{Account: ledger.AccPixInTransit, Direction: ledger.Debit, Amount: n}, {Account: ledger.AccSafeguardingReserve, Direction: ledger.Credit, Amount: n}}
}

// cardRefund debits the shares of a refund of n from their merchants' wallets (one share, the
// merchant's, without splits) and owes n to the scheme.
func cardRefund(brand string, shares []share, n int64) []ledger.Posting {
	ps := append(walletDebits(shares), ledger.Posting{Account: ledger.SchemePayable(brand), Direction: ledger.Credit, Amount: n})
	return append(ps, ledger.SafeguardRelease(n)...)
}

func (s *Service) post(ctx context.Context, tenantID, key, typ, ref string, ps []ledger.Posting) error {
	_, err := s.postAlso(ctx, tenantID, key, typ, ref, ps, nil)
	return err
}

// postAlso posts a journal together with what also writes, in one transaction: both or neither
// (ledger.Journal.Also). It reports false when the journal had been posted before.
func (s *Service) postAlso(ctx context.Context, tenantID, key, typ, ref string, ps []ledger.Posting, also func(context.Context, pgx.Tx) error) (bool, error) {
	return s.postAfter(ctx, nil, tenantID, key, typ, ref, ps, also)
}

// postAfter is postAlso for a journal that posts together with those before it, in other books.
func (s *Service) postAfter(ctx context.Context, before []ledger.Journal, tenantID, key, typ, ref string, ps []ledger.Posting, also func(context.Context, pgx.Tx) error) (bool, error) {
	j := ledger.NewJournal(tenantID, ids.New("jr"), key, typ, ref, ps)
	j.EffectiveDate, j.Also = s.cfg.Now(), also
	res, err := s.ledger.PostAfter(ctx, before, j)
	var ife *ledger.InsufficientFundsError
	if errors.As(err, &ife) {
		return false, fmt.Errorf("%w: %v", ErrFunds, err)
	}
	return err == nil && !res.Replayed, err
}

// postThen is postAlso for a journal an earlier version may have posted without what also writes:
// also then runs by itself, so it must do nothing when its work is already done.
func (s *Service) postThen(ctx context.Context, tenantID, key, typ, ref string, ps []ledger.Posting, also func(context.Context, pgx.Tx) error) error {
	posted, err := s.postAlso(ctx, tenantID, key, typ, ref, ps, also)
	if err != nil || posted {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return also(ctx, tx) })
}

// notify updates nothing but the webhook outbox, in its own transaction.
func (s *Service) notify(ctx context.Context, tenantID, typ string, data any) {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return webhooks.Enqueue(ctx, tx, tenantID, typ, data) })
	if err != nil {
		s.log.Error("enqueue webhook", "type", typ, "err", err)
	}
}
