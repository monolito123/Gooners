package payments

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/authswitch"
	"github.com/monolito123/Gooners/payments/platform/internal/carddata"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/pricing"
	"github.com/monolito123/Gooners/payments/platform/internal/receipts"
	"github.com/monolito123/Gooners/payments/platform/internal/risk"
	"github.com/monolito123/Gooners/payments/platform/pkg/apipix"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// Payment intent statuses (docs/02 §4.1).
const (
	StatusRequiresPaymentMethod = "requires_payment_method"
	StatusRequiresAction        = "requires_action"
	StatusProcessing            = "processing"
	StatusCaptured              = "captured"
	StatusFailed                = "failed"
	StatusCanceled              = "canceled"
	StatusPartiallyRefunded     = "partially_refunded"
	StatusRefunded              = "refunded"
)

// IntentInput creates a payment intent.
type IntentInput struct {
	MerchantID      string            `json:"merchant_id"`
	Amount          int64             `json:"amount"`
	Currency        string            `json:"currency"`
	Channel         string            `json:"channel"`
	Installments    int               `json:"-"`
	InstallmentType string            `json:"-"`
	Description     string            `json:"description"`
	Metadata        map[string]string `json:"metadata"`
	// StatementDescriptor overrides the merchant name sent in DE 43 (≤ 22 characters).
	StatementDescriptor string `json:"-"`
	// ReceiptRecipient is a customer npub: the receipt is also gift-wrapped to it.
	ReceiptRecipient string `json:"-"`
	// Splits divide the amount among accounts of the tenant (splits.go).
	Splits        []Split `json:"splits"`
	SplitReversal string  `json:"split_reversal"`
}

// Intent is the API view of a payment intent.
type Intent struct {
	ID             string            `json:"id"`
	Object         string            `json:"object"`
	Status         string            `json:"status"`
	Amount         int64             `json:"amount"`
	AmountCaptured int64             `json:"amount_captured"`
	AmountRefunded int64             `json:"amount_refunded"`
	Currency       string            `json:"currency"`
	MerchantID     string            `json:"merchant_id"`
	Channel        string            `json:"channel"`
	CaptureMethod  string            `json:"capture_method"`
	Installments   map[string]any    `json:"installments"`
	Description    string            `json:"description,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	LatestAttempt  map[string]any    `json:"latest_attempt"`
	NextAction     map[string]any    `json:"next_action,omitempty"`
	Receipt        map[string]any    `json:"receipt"`
	Splits         []Split           `json:"splits,omitempty"`
	SplitReversal  string            `json:"split_reversal,omitempty"`
	CreatedAt      string            `json:"created_at"`
	UpdatedAt      string            `json:"updated_at"`

	splits                                                []storedSplit
	tenantID, authID, panToken, txid, e2e, brand, funding string
	installments                                          int
	installmentType                                       string
	descriptor, recipient                                 string
}

const intentCols = `id, tenant_id::text, merchant_id, status, amount, amount_captured, amount_refunded, currency, channel, capture_method,
	installments, installment_type, COALESCE(description, ''), COALESCE(metadata, '{}'::jsonb), COALESCE(auth_id, ''), COALESCE(card_brand, ''),
	COALESCE(card_last4, ''), COALESCE(card_funding, ''), COALESCE(pan_token, ''), COALESCE(pix_txid, ''), COALESCE(pix_e2e, ''),
	COALESCE(pix_copia_e_cola, ''), COALESCE(decline_code, ''), COALESCE(receipt_event_id, ''), COALESCE(receipt_claim_url, ''), created_at, updated_at,
	COALESCE(statement_descriptor, ''), COALESCE(receipt_recipient, ''), COALESCE(splits, 'null'::jsonb), COALESCE(split_reversal, '')`

func scanIntent(row pgx.Row) (*Intent, error) {
	in := &Intent{Object: "payment_intent", CaptureMethod: "automatic"}
	var meta, splits []byte
	var last4, copia, decline, receiptID, claim string
	var created, updated time.Time
	err := row.Scan(&in.ID, &in.tenantID, &in.MerchantID, &in.Status, &in.Amount, &in.AmountCaptured, &in.AmountRefunded, &in.Currency, &in.Channel,
		&in.CaptureMethod, &in.installments, &in.installmentType, &in.Description, &meta, &in.authID, &in.brand, &last4, &in.funding,
		&in.panToken, &in.txid, &in.e2e, &copia, &decline, &receiptID, &claim, &created, &updated, &in.descriptor, &in.recipient, &splits, &in.SplitReversal)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(meta, &in.Metadata)
	_ = json.Unmarshal(splits, &in.splits)
	in.Splits = publicSplits(in.splits)
	in.Installments = map[string]any{"count": in.installments, "type": in.installmentType}
	in.CreatedAt, in.UpdatedAt = created.UTC().Format(time.RFC3339), updated.UTC().Format(time.RFC3339)
	if in.brand != "" || decline != "" {
		att := map[string]any{"type": "card"}
		if in.brand != "" {
			att["card"] = map[string]any{"brand": in.brand, "last4": last4, "funding": in.funding}
		}
		if decline != "" {
			att["decline_code"] = decline
		}
		in.LatestAttempt = att
	}
	if in.txid != "" {
		att := map[string]any{"type": "pix", "txid": in.txid}
		if in.e2e != "" {
			att["end_to_end_id"] = in.e2e
		}
		in.LatestAttempt = att
		if in.Status == StatusRequiresAction {
			in.NextAction = map[string]any{"type": "pix_qr", "txid": in.txid, "br_code": copia}
		}
	}
	if receiptID != "" {
		in.Receipt = map[string]any{"nostr_event_id": receiptID, "claim_url": claim}
	}
	return in, nil
}

// CreateIntent creates a payment intent.
func (s *Service) CreateIntent(ctx context.Context, tenantID string, in IntentInput) (*Intent, error) {
	if in.Amount <= 0 {
		return nil, invalid("amount must be a positive integer in centavos")
	}
	if in.Amount > s.cfg.MaxPaymentAmount {
		return nil, invalid("amount is above the limit of %d centavos per payment", s.cfg.MaxPaymentAmount)
	}
	if in.Currency == "" {
		in.Currency = s.cfg.Currency
	}
	if in.Currency != s.cfg.Currency {
		return nil, invalid("currency %s is not supported", in.Currency)
	}
	switch in.Channel {
	case "card_present", "pix", "ecommerce", "crypto":
	case "":
		in.Channel = "card_present"
	default:
		return nil, invalid("channel must be card_present, pix, crypto or ecommerce")
	}
	if in.Installments < 1 {
		in.Installments = 1
	}
	if in.InstallmentType == "" {
		in.InstallmentType = "none"
	}
	if in.Installments > 1 && in.InstallmentType != "merchant" && in.InstallmentType != "issuer" {
		return nil, invalid("installments above 1 need type merchant or issuer")
	}
	m, err := s.GetMerchant(ctx, tenantID, in.MerchantID)
	if err != nil {
		return nil, err
	}
	if err := requireActive(m); err != nil {
		return nil, err
	}
	if len(in.StatementDescriptor) > 22 {
		return nil, invalid("statement_descriptor is limited to 22 characters")
	}
	recipient := ""
	if in.ReceiptRecipient != "" {
		h, err := nostr.DecodeNpub(in.ReceiptRecipient)
		if err != nil {
			return nil, invalid("receipt.recipient_npub: %v", err)
		}
		recipient = h
	}
	splits, reversal, err := s.validateSplits(ctx, tenantID, m, in)
	if err != nil {
		return nil, err
	}
	var splitsJSON []byte
	if len(splits) > 0 {
		splitsJSON, _ = json.Marshal(splits)
	}
	meta, _ := json.Marshal(in.Metadata)
	id := ids.New("pi")
	if _, err := s.pool.Exec(ctx, `INSERT INTO payment_intents (id, tenant_id, merchant_id, status, amount, currency, channel, capture_method, installments, installment_type, description, metadata, statement_descriptor, receipt_recipient, splits, split_reversal)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'automatic', $8, $9, NULLIF($10, ''), $11, NULLIF($12, ''), NULLIF($13, ''), $14, NULLIF($15, ''))`,
		id, tenantID, in.MerchantID, StatusRequiresPaymentMethod, in.Amount, in.Currency, in.Channel, in.Installments, in.InstallmentType, in.Description, meta, in.StatementDescriptor, recipient,
		splitsJSON, reversal); err != nil {
		return nil, err
	}
	return s.GetIntent(ctx, tenantID, id)
}

// GetIntent loads a payment intent.
func (s *Service) GetIntent(ctx context.Context, tenantID, id string) (*Intent, error) {
	in, err := scanIntent(s.pool.QueryRow(ctx, `SELECT `+intentCols+` FROM payment_intents WHERE tenant_id = $1 AND id = $2`, tenantID, id))
	if err == nil && in.Channel == "crypto" {
		s.cryptoAction(ctx, in) // the address, amount and price the customer pays with
	}
	return in, err
}

// claim moves an intent from one of `from` to `to`; ErrConflict if it is in another state.
func (s *Service) claim(ctx context.Context, tenantID, id, to string, from ...string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE payment_intents SET status = $3, updated_at = now() WHERE tenant_id = $1 AND id = $2 AND status = ANY($4)`, tenantID, id, to, from)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		if _, err := s.GetIntent(ctx, tenantID, id); err != nil {
			return err
		}
		return fmt.Errorf("%w: payment intent is not in %v", ErrConflict, from)
	}
	return nil
}

// ---------------------------------------------------------------- card present

// EncryptedPIN is a reader's online PIN block, as the terminal sends it.
type EncryptedPIN = carddata.EncryptedPIN

// TerminalAuth is a card-present authorization from a terminal.
type TerminalAuth struct {
	PaymentIntentID string
	TerminalID      string
	TerminalSTAN    string
	LocalTime       time.Time
	Application     string // credit or debit (the AID the kernel selected)
	Format, KSN     string
	Ciphertext      []byte
	// PIN is the reader's encrypted PIN block, when the cardholder entered the PIN (online PIN).
	PIN            *EncryptedPIN
	Device         risk.Device // the phone's own score (docs/07 §3), inside the authenticated request
	JournalEventID string
}

// IssuerResponse is what the issuer sent back for the card (DE 55): the ARPC and any issuer
// scripts, hex, for the terminal to hand to the card.
type IssuerResponse struct {
	ARPCAndScripts string `json:"arpc_and_scripts"`
}

// TerminalResult is returned to the terminal.
type TerminalResult struct {
	Status          string         `json:"status"`
	PaymentIntentID string         `json:"payment_intent_id"`
	ResponseCode    string         `json:"response_code,omitempty"`
	AuthCode        string         `json:"authorization_code,omitempty"`
	RRN             string         `json:"rrn,omitempty"`
	DeclineCode     string         `json:"decline_code,omitempty"`
	CustomerMessage string         `json:"customer_message,omitempty"`
	Card            map[string]any `json:"card,omitempty"`
	// CVM is how the cardholder was verified: online_pin when the issuer approved the PIN.
	CVM            string          `json:"cvm,omitempty"`
	IssuerResponse *IssuerResponse `json:"issuer_response,omitempty"`
	Receipt        map[string]any  `json:"receipt,omitempty"`
	Settlement     map[string]any  `json:"settlement,omitempty"`
}

// AuthorizeTerminal decrypts the card data, authorizes through the switch and, on approval,
// captures: ledger journals, receivables, instant release when eligible, receipt, webhook.
func (s *Service) AuthorizeTerminal(ctx context.Context, tenantID string, ta TerminalAuth) (*TerminalResult, error) {
	pi, err := s.GetIntent(ctx, tenantID, ta.PaymentIntentID)
	if err != nil {
		return nil, err
	}
	if pi.Channel != "card_present" {
		return nil, invalid("payment intent channel is %s", pi.Channel)
	}
	if !terminalSTAN.MatchString(ta.TerminalSTAN) {
		return nil, invalid("stan must be the terminal's 6-digit trace number")
	}
	var termMerchant, termStatus string
	if err := s.pool.QueryRow(ctx, `SELECT merchant_id, status FROM terminals WHERE tenant_id = $1 AND id = $2 AND status IN ('active', 'frozen')`, tenantID, ta.TerminalID).Scan(&termMerchant, &termStatus); err != nil {
		return nil, fmt.Errorf("%w: unknown terminal", ErrNotFound)
	}
	if termStatus == "frozen" {
		return nil, fmt.Errorf("%w: the terminal is frozen for a risk review", ErrConflict)
	}
	if termMerchant != pi.MerchantID {
		return nil, invalid("terminal belongs to another merchant")
	}
	m, err := s.GetMerchant(ctx, tenantID, pi.MerchantID)
	if err != nil {
		return nil, err
	}
	if err := requireActive(m); err != nil {
		return nil, err
	}
	if err := s.claim(ctx, tenantID, pi.ID, StatusProcessing, StatusRequiresPaymentMethod); err != nil {
		return nil, err
	}
	fail := func(code string) {
		_, _ = s.pool.Exec(ctx, `UPDATE payment_intents SET status = $3, decline_code = $4, updated_at = now() WHERE tenant_id = $1 AND id = $2`, tenantID, pi.ID, StatusFailed, code)
	}

	card, err := s.dec.Decrypt(ctx, ta.Format, ta.KSN, ta.Ciphertext)
	if err != nil {
		fail("processing_error")
		return nil, invalid("card data: %v", err)
	}
	if ta.PIN != nil {
		// The reader's PIN block goes to the network's PIN key inside the payment HSM, bound to
		// this card's PAN (carddata/pin.go).
		switch {
		case card.PINBlockHex != "":
			err = errors.New("the card data already carries a PIN")
		case s.pins == nil:
			err = errors.New("online PIN is not set up here")
		default:
			card.PINBlockHex, err = s.pins.TranslatePIN(ctx, *ta.PIN, card.PAN)
		}
		if err != nil {
			card = carddata.Card{}
			fail("processing_error")
			return nil, invalid("pin: %v", err)
		}
	}
	cvm := "no_cvm"
	if card.PINBlockHex != "" {
		cvm = "online_pin"
	}
	brand := carddata.BrandFromAID(card.AID)
	if brand == "" {
		brand = carddata.BrandFromPAN(card.PAN)
	}
	stored, err := s.vault.Store(ctx, tenantID, card.PAN)
	if err != nil {
		fail("invalid_number")
		return nil, invalid("card: %v", err)
	}
	funding := ta.Application
	if funding != "debit" {
		funding = "credit"
	}
	mdr := pricing.MDR(m.Plan, pi.Amount, funding, pi.installments)
	ic := s.cfg.Costs.Interchange(pi.Amount, funding)

	// The fraud shield decides before the issuer sees anything (docs/07 §3.6).
	ra, err := s.assessRisk(ctx, tenantID, pi, m, ta.TerminalID, newRiskCard(stored.Fingerprint, stored.BIN, card.Expiry, card.PANSequence, card.EMVHex), ta.Device)
	if err != nil {
		fail("processing_error")
		return nil, err
	}
	cardView := map[string]any{"brand": brand, "last4": stored.Last4, "funding": funding}
	if act := ra.act(); act.Declines() || (act.StepsUp() && card.PINBlockHex == "") {
		card = carddata.Card{}
		out := &TerminalResult{PaymentIntentID: pi.ID, Status: "declined", DeclineCode: "risk_declined", Card: cardView,
			CustomerMessage: "Venda não autorizada. Use outro meio de pagamento."}
		if !act.Declines() {
			out.Status, out.DeclineCode, out.CustomerMessage = "pin_required", "authentication_required", "Por segurança, este cartão precisa da senha."
		}
		if _, err := s.pool.Exec(ctx, `UPDATE payment_intents SET card_brand = $3, card_last4 = $4, card_funding = $5, pan_token = $6, updated_at = now()
			WHERE tenant_id = $1 AND id = $2`, tenantID, pi.ID, brand, stored.Last4, funding, stored.Token); err != nil {
			return nil, err
		}
		fail(out.DeclineCode)
		s.riskOutcome(ctx, ra, "risk_"+out.Status)
		if act == risk.DeclineFreeze { // a declined or stepped-up sale holds no money to review
			s.openReview(ctx, tenantID, m.ID, ta.TerminalID, pi.ID, ra)
		}
		mAuthorizations.Inc("risk_" + out.Status)
		s.notify(ctx, tenantID, "payment_intent.failed", map[string]any{"id": pi.ID, "decline_code": out.DeclineCode})
		return out, nil
	}

	authID := ids.New("auth")
	res, err := s.sw.Authorize(ctx, authswitch.Request{
		AuthID: authID, TenantID: tenantID, PaymentIntentID: pi.ID, Kind: authswitch.Purchase, Amount: pi.Amount,
		CurrencyNumeric: s.cfg.CurrencyNumeric, Channel: "card_present", TerminalID: ta.TerminalID, TerminalSTAN: ta.TerminalSTAN,
		TerminalLocal: ta.LocalTime, AcquirerID: s.cfg.AcquirerID, MDRCents: mdr, InterchangeCents: ic,
		Card: authswitch.Card{PAN: card.PAN, PANRef: stored.Token, Expiry: card.Expiry, Track2: card.Track2, PANSequence: card.PANSequence,
			EntryMode: "071", EMVHex: card.EMVHex, PINBlockHex: card.PINBlockHex, Funding: funding, Brand: brand},
		Merchant: authswitch.Merchant{SchemeMID: m.SchemeMID, MCC: m.MCC, Name: firstNonEmpty(pi.descriptor, m.TradeName), City: m.City, Country: "BR"},
	})
	card = carddata.Card{} // drop clear card data as soon as the switch has it
	if errors.Is(err, authswitch.ErrInFlight) || errors.Is(err, authswitch.ErrSTANReused) {
		// Nothing was sent for this payment: release it so the terminal can retry with a fresh STAN.
		_ = s.claim(ctx, tenantID, pi.ID, StatusRequiresPaymentMethod, StatusProcessing)
		return nil, fmt.Errorf("%w: terminal STAN %s is already used today (%v)", ErrConflict, ta.TerminalSTAN, err)
	}
	if err != nil {
		fail("processing_error")
		return nil, err
	}
	out := &TerminalResult{PaymentIntentID: pi.ID, ResponseCode: res.ResponseCode, AuthCode: res.AuthCode, RRN: res.RRN, Card: cardView}
	if res.IssuerEMVHex != "" {
		out.IssuerResponse = &IssuerResponse{ARPCAndScripts: strings.ToUpper(res.IssuerEMVHex)}
	}
	if _, err := s.pool.Exec(ctx, `UPDATE payment_intents SET auth_id = $3, card_brand = $4, card_last4 = $5, card_funding = $6, pan_token = $7, updated_at = now()
		WHERE tenant_id = $1 AND id = $2`, tenantID, pi.ID, authID, brand, stored.Last4, funding, stored.Token); err != nil {
		return nil, err
	}
	if !res.Approved {
		code := res.Decline.Code
		out.Status, out.DeclineCode, out.CustomerMessage = "declined", code, res.Decline.CustomerMessage
		if res.Status == authswitch.StatusTimedOut {
			out.Status = "timeout"
		}
		if res.Decline.Retry == authswitch.RetryStepUp {
			out.Status = "pin_required"
		}
		fail(code)
		s.riskOutcome(ctx, ra, out.Status)
		mAuthorizations.Inc(out.Status)
		s.notify(ctx, tenantID, "payment_intent.failed", map[string]any{"id": pi.ID, "decline_code": code})
		return out, nil
	}

	hold := ra.act().Holds()
	settle, err := s.capture(ctx, tenantID, pi, m, brand, funding, mdr, ic, hold)
	if err != nil {
		return nil, err
	}
	out.Status = "approved"
	if cvm == "online_pin" {
		out.CVM = cvm
	}
	s.riskOutcome(ctx, ra, out.Status)
	if hold {
		s.openReview(ctx, tenantID, m.ID, ta.TerminalID, pi.ID, ra)
	}
	mAuthorizations.Inc(out.Status)
	out.Settlement = settle
	out.Receipt = s.issueReceipt(ctx, tenantID, pi, m, map[string]any{
		"type": "card", "brand": brand, "funding": funding, "last4": stored.Last4, "entry_mode": "contactless", "cvm": cvm,
	}, map[string]any{"code": res.AuthCode, "rrn": res.RRN, "stan": res.NetworkSTAN, "terminal_id": ta.TerminalID, "approved_at": s.cfg.Now().UTC().Format(time.RFC3339)}, ta.JournalEventID)
	s.notify(ctx, tenantID, "payment_intent.captured", map[string]any{"id": pi.ID, "object": "payment_intent", "status": StatusCaptured, "amount": pi.Amount, "currency": pi.Currency, "merchant_id": pi.MerchantID})
	return out, nil
}

// capture posts the capture journal and the receivables, and releases instantly when the
// merchant is eligible (docs/07 §1). A held sale's receivables wait for its risk review: no
// instant release, no advance, no settlement (docs/07 §3.6).
func (s *Service) capture(ctx context.Context, tenantID string, pi *Intent, m *Merchant, brand, funding string, mdr, ic int64, hold bool) (map[string]any, error) {
	fees := s.cfg.Costs.SchemeFees(pi.Amount)
	// The sale's net goes to the merchant of record; in the same journal, the other split
	// recipients' shares move to them (splits.go).
	others, kept := splitShares(m.ID, pi.splits, pi.Amount, mdr)
	ps := ledger.CardCapture(brand, m.ID, ledger.CardCaptureAmounts{Gross: pi.Amount, MDR: mdr, Interchange: ic, SchemeFees: fees})
	ps = append(ps, splitPostings(ledger.MerchantPayable, m.ID, others)...)
	if err := s.post(ctx, tenantID, "capture:"+pi.ID, "card_capture", pi.ID, ps); err != nil {
		return nil, err
	}
	dates := pricing.SettlementDates(s.cfg.Now(), funding, pi.installments)
	var own settledShare
	if kept > 0 {
		var err error
		if own, err = s.settleShare(ctx, tenantID, pi, m, kept, brand, funding, dates, hold, ""); err != nil {
			return nil, err
		}
	}
	var splitOut []map[string]any
	for _, o := range others {
		r, err := s.GetMerchant(ctx, tenantID, o.merchant)
		if err != nil {
			return nil, err
		}
		sh, err := s.settleShare(ctx, tenantID, pi, r, o.amount, brand, funding, dates, hold, ":"+r.ID)
		if err != nil {
			return nil, err
		}
		splitOut = append(splitOut, sh.show(map[string]any{"account_id": r.AccountID, "amount": o.amount, "mode": settlementModeName(sh.instant), "advance_fee": sh.fee}))
	}
	if _, err := s.pool.Exec(ctx, `UPDATE payment_intents SET status = $3, amount_captured = amount, fee = $4, settlement_mode = $5, captured_at = $6, updated_at = now()
		WHERE tenant_id = $1 AND id = $2`, tenantID, pi.ID, StatusCaptured, mdr, settlementMode(own.instant, len(dates)), s.cfg.Now()); err != nil {
		return nil, err
	}
	out := own.show(map[string]any{"mode": settlementModeName(own.instant), "merchant_discount": mdr, "advance_fee": own.fee, "net_available": kept - own.fee - own.reserve,
		"settles_on": dates[len(dates)-1].Format("2006-01-02")})
	if len(splitOut) > 0 {
		out["splits"] = splitOut
	}
	if hold {
		out["held"] = true // shown to the merchant: the money waits for a review
	}
	return out, nil
}

func settlementModeName(instant bool) string {
	if instant {
		return "instant"
	}
	return "standard"
}

// settledShare is how one merchant's part of a sale settled.
type settledShare struct {
	instant      bool
	fee, reserve int64
	limited      bool // it would have settled instantly, but the merchant's exposure limit is full
}

// show adds to a settlement what the merchant needs to know beyond the usual.
func (sh settledShare) show(out map[string]any) map[string]any {
	if sh.reserve > 0 {
		out["reserve"] = sh.reserve
	}
	if sh.limited {
		out["limited"] = true
	}
	return out
}

// settleShare books one merchant's part of a captured sale: its receivables by settlement date
// and, when its own plan settles instantly and its exposure limit has room, their advance
// (registered first, docs/07 §1.6). A held sale's receivables wait for its risk review
// (docs/07 §3.6). suffix tells the merchant of record's effect ("") from a split recipient's.
func (s *Service) settleShare(ctx context.Context, tenantID string, pi *Intent, m *Merchant, payable int64, brand, funding string, dates []time.Time, hold bool, suffix string) (settledShare, error) {
	parts := pricing.Split(payable, len(dates))
	annual, eligible := s.cfg.Costs.AnnualRate(m.RiskTier)
	out := settledShare{instant: m.Plan.Instant && eligible && !hold}
	arr := arrangement(brand, funding)
	var volume int64
	if out.instant {
		// Read before this sale's receivables exist: a sale does not raise its own limit.
		var err error
		if volume, err = s.volume(ctx, tenantID, m.ID); err != nil {
			return out, err
		}
	}
	var as []advance
	book := func(instant bool) error {
		return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			as = nil
			for i, d := range dates {
				if parts[i] == 0 {
					continue // a share too small for every installment to carry a centavo
				}
				a := advance{amount: parts[i]}
				if err := tx.QueryRow(ctx, `INSERT INTO receivables (tenant_id, merchant_id, payment_intent_id, brand, arrangement, settles_on, amount, status, held)
					VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending', $8) RETURNING id`, tenantID, m.ID, pi.ID, brand, arr, d, a.amount, hold).Scan(&a.id); err != nil {
					return err
				}
				if instant {
					a.fee = pricing.AdvanceFee(a.amount, annual, pricing.BusinessDaysBetween(s.cfg.Now(), d))
					a.reserve = s.cfg.Limits.Reserve(m.RiskTier, a.amount, a.fee)
				}
				as = append(as, a)
			}
			if !instant {
				return nil
			}
			return s.claimAdvances(ctx, tx, tenantID, m.ID, volume, as)
		})
	}
	err := book(out.instant)
	if errors.Is(err, errOverLimit) {
		out.instant, out.limited = false, true
		mAdvanceLimited.Inc("sale")
		err = book(false)
	}
	if err != nil {
		return out, err
	}
	// Instant settlement advances the receivables: their assignment to the platform is
	// registered first. Without it the share settles on schedule.
	if out.instant && s.registrar != nil {
		// The card authorization is waiting: a slow registrar costs the merchant the instant
		// release, never the sale.
		rctx, cancel := context.WithTimeout(ctx, registrarBudget)
		lines, err := s.receivableLines(rctx, tenantID, advanceIDs(as))
		if err == nil {
			err = s.commitAdvance(rctx, tenantID, m.ID, "capture:"+pi.ID+suffix, "instant_release", pi.ID, lines)
		}
		cancel()
		if err != nil {
			s.log.Warn("instant settlement not registered; the share settles on schedule", "payment_intent", pi.ID, "merchant", m.ID, "err", err)
			out.instant = false
			if err := s.dropClaims(ctx, advanceIDs(as)); err != nil {
				return out, err
			}
		}
	}
	if out.instant {
		for _, a := range as {
			if err := s.payAdvance(ctx, tenantID, m.ID, pi.ID, a); err != nil {
				return out, err
			}
			out.fee += a.fee
			out.reserve += a.reserve
		}
	}
	return out, nil
}

func (s *Service) issueReceipt(ctx context.Context, tenantID string, pi *Intent, m *Merchant, method, auth map[string]any, journal string) map[string]any {
	if s.receipts == nil {
		return nil
	}
	r := receipts.Receipt{PaymentIntentID: pi.ID, MerchantID: m.ID, MerchantName: m.TradeName, MerchantRootPub: m.rootPubHex, Amount: pi.Amount,
		Currency: pi.Currency, Method: method, Authorization: auth, Installments: pi.installments, InstallmentType: pi.installmentType,
		SettlementDate: pricing.Date(s.cfg.Now()).Format("2006-01-02"), JournalEventID: journal, RelayURL: s.cfg.RelayURL, CreatedAt: s.cfg.Now()}
	issued, err := s.receipts.Issue(r)
	if err != nil {
		s.log.Error("issue receipt", "payment_intent", pi.ID, "err", err)
		return nil
	}
	_, _ = s.pool.Exec(ctx, `UPDATE payment_intents SET receipt_event_id = $3, receipt_claim_url = $4 WHERE tenant_id = $1 AND id = $2`, tenantID, pi.ID, issued.Receipt.ID, issued.ClaimURL)
	evs := []*nostr.Event{issued.ClaimWrap}
	if issued.MerchantWrap != nil {
		evs = append(evs, issued.MerchantWrap)
	}
	if pi.recipient != "" {
		if _, w, err := nostr.Wrap(issued.Receipt, s.receipts.Author, pi.recipient, nostr.WrapOptions{}); err == nil {
			evs = append(evs, w) // the customer asked for the receipt in their own Nostr inbox
		}
	}
	if s.publisher != nil {
		go func() {
			c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second) // publishing outlives the request
			defer cancel()
			if _, err := s.publisher.Publish(c, evs...); err != nil {
				s.log.Warn("publish receipt", "payment_intent", pi.ID, "err", err) // republished from the archive by the sweeper (docs/03 §9)
			}
		}()
	}
	return map[string]any{"nostr_event_id": issued.Receipt.ID, "claim_qr": issued.ClaimURL}
}

// ---------------------------------------------------------------- Pix

// ConfirmPix creates the immediate charge at the PSP and returns the dynamic BR Code.
func (s *Service) ConfirmPix(ctx context.Context, tenantID, id string) (*Intent, error) {
	if s.pix == nil {
		return nil, fmt.Errorf("%w: Pix PSP", ErrDisabled)
	}
	pi, err := s.GetIntent(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if pi.Channel != "pix" {
		return nil, invalid("payment intent channel is %s", pi.Channel)
	}
	if pi.Status == StatusRequiresAction {
		return pi, nil // idempotent: the same QR
	}
	m, err := s.GetMerchant(ctx, tenantID, pi.MerchantID)
	if err != nil {
		return nil, err
	}
	if err := requireActive(m); err != nil {
		return nil, err
	}
	if err := s.claim(ctx, tenantID, id, StatusProcessing, StatusRequiresPaymentMethod); err != nil {
		return nil, err
	}
	txid := strings.ReplaceAll(strings.ToLower(pi.ID[3:]), "_", "") + "px" // 26 + 2 = 28 alphanumerics, derived from the intent
	cob, err := s.pix.CreateCob(ctx, txid, apipix.CobRequest{
		Calendario: apipix.Calendario{Expiracao: int(s.cfg.PixExpiry.Seconds())}, Valor: apipix.Valor{Original: apipix.FormatValor(pi.Amount)},
		Chave: s.cfg.PixKey, SolicitacaoPagador: truncate(m.TradeName+" "+pi.Description, 140),
		InfoAdicionais: []apipix.InfoAdicional{{Nome: "pedido", Valor: pi.ID}},
	})
	if err != nil {
		_ = s.claim(ctx, tenantID, id, StatusRequiresPaymentMethod, StatusProcessing)
		return nil, err
	}
	if _, err := s.pool.Exec(ctx, `UPDATE payment_intents SET status = $3, pix_txid = $4, pix_copia_e_cola = $5, updated_at = now() WHERE tenant_id = $1 AND id = $2`,
		tenantID, id, StatusRequiresAction, txid, cob.PixCopiaECola); err != nil {
		return nil, err
	}
	s.notify(ctx, tenantID, "payment_intent.requires_action", map[string]any{"id": id, "next_action": "pix_qr"})
	return s.GetIntent(ctx, tenantID, id)
}

var terminalSTAN = regexp.MustCompile(`^[0-9]{6}$`)

// platformSTAN is the terminal-STAN idempotency key of a platform-initiated message: "R" and
// five base-32 characters of the SHA-256 of its ID.
func platformSTAN(id string) string {
	h := sha256.Sum256([]byte(id))
	return "R" + base32.StdEncoding.EncodeToString(h[:])[:5]
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// OnPix handles one webhook item from the PSP. It never trusts the webhook body: the Pix is
// re-read with GET /pix/{e2eid} before any money moves. Safe to call repeatedly.
func (s *Service) OnPix(ctx context.Context, hint apipix.Pix) error {
	if s.pix == nil {
		return ErrDisabled
	}
	p, err := s.pix.GetPix(ctx, hint.EndToEndID)
	if err != nil {
		return err
	}
	var tenantID, id string
	if err := s.pool.QueryRow(ctx, `SELECT tenant_id::text, id FROM payment_intents WHERE pix_txid = $1`, p.TxID).Scan(&tenantID, &id); err != nil {
		s.log.Warn("pix for unknown txid", "txid", p.TxID, "e2e", p.EndToEndID)
		return nil // not ours; acknowledge so the PSP stops retrying
	}
	pi, err := s.GetIntent(ctx, tenantID, id)
	if err != nil {
		return err
	}
	if err := s.applyDevolucoes(ctx, pi, p); err != nil {
		return err
	}
	if pi.Status != StatusRequiresAction {
		return nil // already captured (or canceled): idempotent
	}
	amount, err := apipix.ParseValor(p.Valor)
	if err != nil {
		return err
	}
	if amount != pi.Amount {
		s.log.Error("pix amount differs from the charge", "payment_intent", pi.ID, "paid", amount, "expected", pi.Amount)
	}
	m, err := s.GetMerchant(ctx, tenantID, pi.MerchantID)
	if err != nil {
		return err
	}
	fee := pricing.PixFee(m.Plan, amount)
	ps := pixReceived(m.ID, amount, fee)
	if len(pi.splits) > 0 {
		if amount == pi.Amount {
			others, _ := splitShares(m.ID, pi.splits, amount, fee)
			ps = append(ps, splitPostings(ledger.MerchantWallet, m.ID, others)...)
		} else {
			s.log.Error("a split Pix paid another amount: the merchant of record keeps it all", "payment_intent", pi.ID, "paid", amount, "expected", pi.Amount)
		}
	}
	if err := s.post(ctx, tenantID, "pix:"+p.EndToEndID, "pix_received", pi.ID, ps); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `UPDATE payment_intents SET status = $3, amount_captured = $4, pix_e2e = $5, fee = $7, settlement_mode = 'instant', captured_at = $8, updated_at = now()
		WHERE tenant_id = $1 AND id = $2 AND status = $6`,
		tenantID, pi.ID, StatusCaptured, amount, p.EndToEndID, StatusRequiresAction, fee, s.cfg.Now())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		mPixReceived.Inc()
		pi.e2e = p.EndToEndID
		s.issueReceipt(ctx, tenantID, pi, m, map[string]any{"type": "pix", "end_to_end_id": p.EndToEndID}, nil, "")
		s.notify(ctx, tenantID, "payment_intent.captured", map[string]any{"id": pi.ID, "object": "payment_intent", "status": StatusCaptured, "amount": amount, "currency": pi.Currency, "merchant_id": pi.MerchantID})
	}
	return nil
}

// applyDevolucoes settles Pix refunds whose final status arrived with the webhook, and
// applies returns the payer's PSP made under the MED.
func (s *Service) applyDevolucoes(ctx context.Context, pi *Intent, p *apipix.Pix) error {
	for _, d := range p.Devolucoes {
		if d.Status != apipix.DevolucaoDevolvido && d.Status != apipix.DevolucaoNaoRealizado {
			continue
		}
		if d.Natureza == apipix.NaturezaMEDFraude || d.Natureza == apipix.NaturezaMEDOperacional {
			if d.Status == apipix.DevolucaoDevolvido {
				if err := s.applyMED(ctx, pi, p.EndToEndID, d); err != nil {
					return err
				}
			}
			continue
		}
		var refundID string
		var amount int64
		var status string
		err := s.pool.QueryRow(ctx, `SELECT id, amount, status FROM refunds WHERE tenant_id = $1 AND payment_intent_id = $2 AND devolucao_id = $3`, pi.tenantID, pi.ID, d.ID).Scan(&refundID, &amount, &status)
		if errors.Is(err, pgx.ErrNoRows) || status != "pending" {
			continue
		}
		if err != nil {
			return err
		}
		if d.Status == apipix.DevolucaoDevolvido {
			if err := s.post(ctx, pi.tenantID, "refund-done:"+refundID, "pix_refund_confirm", refundID, outflowConfirmed(amount)); err != nil {
				return err
			}
			_, _ = s.pool.Exec(ctx, `UPDATE refunds SET status = 'succeeded', updated_at = now() WHERE id = $1`, refundID)
			s.notify(ctx, pi.tenantID, "refund.succeeded", map[string]any{"id": refundID, "payment_intent_id": pi.ID, "amount": amount})
		} else {
			if err := s.post(ctx, pi.tenantID, "refund-failed:"+refundID, "pix_refund_returned", refundID, ledger.PayoutReturned(pi.MerchantID, amount)); err != nil {
				return err
			}
			_, _ = s.pool.Exec(ctx, `UPDATE refunds SET status = 'failed', updated_at = now() WHERE id = $1`, refundID)
			_, _ = s.pool.Exec(ctx, `UPDATE payment_intents SET amount_refunded = amount_refunded - $3 WHERE tenant_id = $1 AND id = $2`, pi.tenantID, pi.ID, amount)
			s.notify(ctx, pi.tenantID, "refund.failed", map[string]any{"id": refundID, "payment_intent_id": pi.ID})
		}
	}
	return nil
}

// applyMED debits the merchant for a Pix the payer's PSP returned under the Mecanismo
// Especial de Devolução. The money already left the platform's account, so whatever the
// merchant's balance cannot cover is booked as owed (and recovered by RecoverShortfalls).
func (s *Service) applyMED(ctx context.Context, pi *Intent, e2e string, d apipix.Devolucao) error {
	amount, err := apipix.ParseValor(d.Valor)
	if err != nil {
		return err
	}
	key := "med:" + e2e + ":" + d.ID
	var done bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM journals WHERE tenant_id = $1 AND idempotency_key = $2)`, pi.tenantID, key).Scan(&done); err != nil || done {
		return err
	}
	for attempt := 0; ; attempt++ {
		avail, err := s.ledger.Balance(ctx, pi.tenantID, ledger.MerchantWallet(pi.MerchantID))
		if err != nil {
			return err
		}
		w := min(max(avail, 0), amount)
		ps := []ledger.Posting{}
		if w > 0 {
			ps = append(ps, ledger.Posting{Account: ledger.MerchantWallet(pi.MerchantID), Direction: ledger.Debit, Amount: w},
				ledger.Posting{Account: ledger.AccSafeguardingReserve, Direction: ledger.Credit, Amount: w})
		}
		if r := amount - w; r > 0 {
			ps = append(ps, ledger.Posting{Account: ledger.MerchantRecoverable(pi.MerchantID), Direction: ledger.Debit, Amount: r},
				ledger.Posting{Account: ledger.AccSettlementBank, Direction: ledger.Credit, Amount: r})
		}
		err = s.post(ctx, pi.tenantID, key, "pix_med_return", pi.ID, ps)
		if errors.Is(err, ledger.ErrIdempotencyConflict) {
			return nil // posted by a concurrent delivery with the balance it saw
		}
		if err == nil {
			break
		}
		if !errors.Is(err, ErrFunds) || attempt == 2 {
			return err
		}
	}
	if _, err := s.pool.Exec(ctx, `UPDATE payment_intents SET amount_refunded = LEAST(amount_captured, amount_refunded + $3),
		status = CASE WHEN amount_refunded + $3 >= amount_captured THEN 'refunded' ELSE 'partially_refunded' END, updated_at = now()
		WHERE tenant_id = $1 AND id = $2`, pi.tenantID, pi.ID, amount); err != nil {
		return err
	}
	mMED.Inc(d.Natureza)
	s.log.Warn("pix returned under MED", "payment_intent", pi.ID, "e2e", e2e, "natureza", d.Natureza, "amount", amount)
	s.notify(ctx, pi.tenantID, "payment_intent.med_returned", map[string]any{"id": pi.ID, "object": "payment_intent", "amount": amount, "natureza": d.Natureza, "devolucao_id": d.ID})
	return nil
}

// ---------------------------------------------------------------- cancel and refund

// Cancel reverses a captured card payment before clearing (or cancels an unpaid intent).
func (s *Service) Cancel(ctx context.Context, tenantID, id string) (*Intent, error) {
	pi, err := s.GetIntent(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	switch pi.Status {
	case StatusRequiresPaymentMethod, StatusRequiresAction:
		if err := s.claim(ctx, tenantID, id, StatusCanceled, StatusRequiresPaymentMethod, StatusRequiresAction); err != nil {
			return nil, err
		}
		return s.GetIntent(ctx, tenantID, id)
	case StatusCaptured:
	default:
		return nil, fmt.Errorf("%w: cannot cancel a %s payment intent", ErrConflict, pi.Status)
	}
	if pi.authID == "" {
		return nil, fmt.Errorf("%w: captured Pix payments are refunded, not canceled", ErrConflict)
	}
	// Reverse the ledger first: if the merchant's wallet cannot cover an instant release that
	// was already paid out, the cancellation is refused before anything reaches the network.
	m, err := s.GetMerchant(ctx, tenantID, pi.MerchantID)
	if err != nil {
		return nil, err
	}
	if err := s.reverseCaptureJournals(ctx, tenantID, pi, m); err != nil {
		return nil, err
	}
	// From here on the cancellation is completed even if this process stops: the sale's claims
	// last until finishCancel, and FinishClaims comes back here with those that lapse.
	if _, err := s.sw.Reverse(ctx, pi.authID, 0, "requested_by_merchant"); err != nil && !errors.Is(err, authswitch.ErrAlreadyReversed) {
		return nil, err // reversal_pending is not an error: store-and-forward delivers it
	}
	if err := s.finishCancel(ctx, tenantID, id); err != nil {
		return nil, err
	}
	s.notify(ctx, tenantID, "payment_intent.canceled", map[string]any{"id": id})
	return s.GetIntent(ctx, tenantID, id)
}

func (s *Service) reverseCaptureJournals(ctx context.Context, tenantID string, pi *Intent, m *Merchant) error {
	mdr := pricing.MDR(m.Plan, pi.Amount, pi.funding, pi.installments)
	others, _ := splitShares(m.ID, pi.splits, pi.Amount, mdr)
	var posted bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM journals WHERE tenant_id = $1 AND idempotency_key = $2)`, tenantID, cancelKey(pi.ID)).Scan(&posted); err != nil {
		return err
	}
	if posted { // an earlier attempt stopped after its journal, or is still at work
		if err := s.resumeCancel(ctx, tenantID, pi.ID); err != nil {
			return err
		}
	} else {
		released, err := s.claimCancel(ctx, tenantID, pi.ID)
		if err != nil {
			return err
		}
		capture := ledger.CardCapture(pi.brand, m.ID, ledger.CardCaptureAmounts{
			Gross: pi.Amount, MDR: mdr, Interchange: s.cfg.Costs.Interchange(pi.Amount, pi.funding), SchemeFees: s.cfg.Costs.SchemeFees(pi.Amount)})
		ps := append(released, ledger.Reverse(append(capture, splitPostings(ledger.MerchantPayable, m.ID, others)...))...)
		if err := s.post(ctx, tenantID, cancelKey(pi.ID), "card_capture_reversal", pi.ID, ps); err != nil {
			if errors.Is(err, ErrFunds) {
				// Refused for certain: the receivables go on as they were. After any other
				// error the journal may have been posted, so FinishClaims finds out.
				if err := s.dropCancel(ctx, tenantID, pi.ID); err != nil {
					s.log.Error("give a sale's receivables back", "payment_intent", pi.ID, "err", err) // their claims lapse
				}
			}
			return err
		}
	}
	if s.registrar != nil {
		// The platform no longer finances the reversed sale: free its assignment at the
		// registrar. The unit's lower total is registered by the next SyncReceivableUnits.
		for _, key := range append([]string{"capture:" + pi.ID}, splitKeys(pi.ID, others)...) {
			if err := s.registrar.CancelEffect(ctx, key); err != nil {
				s.log.Error("cancel the registrar effect of a reversed sale", "payment_intent", pi.ID, "key", key, "err", err)
			}
		}
	}
	return nil
}

// Refund is the API view of a refund.
type Refund struct {
	ID              string `json:"id"`
	Object          string `json:"object"`
	PaymentIntentID string `json:"payment_intent_id"`
	Amount          int64  `json:"amount"`
	Currency        string `json:"currency"`
	Status          string `json:"status"`
	Method          string `json:"method"`
}

// CreateRefund refunds a captured payment: an online refund authorization for cards, a
// devolução for Pix. The merchant's wallet funds it. A crypto payment has no way back to the
// payer the platform could know (the sending address may be an exchange's), so it is refused:
// the merchant returns crypto to the address the customer gives (docs/09 §3.2).
func (s *Service) CreateRefund(ctx context.Context, tenantID, piID string, amount int64) (*Refund, error) {
	pi, err := s.GetIntent(ctx, tenantID, piID)
	if err != nil {
		return nil, err
	}
	if pi.Status != StatusCaptured && pi.Status != StatusPartiallyRefunded {
		return nil, fmt.Errorf("%w: only captured payments can be refunded", ErrConflict)
	}
	if pi.Channel == "crypto" {
		return nil, fmt.Errorf("%w: a crypto payment is returned in crypto, to the address the customer gives: "+
			"buy the asset (POST /v1/conversions) and send it (POST /v1/crypto/withdrawals)", ErrConflict)
	}
	if amount <= 0 {
		amount = pi.AmountCaptured - pi.AmountRefunded
	}
	if amount > pi.AmountCaptured-pi.AmountRefunded {
		return nil, invalid("amount exceeds the refundable balance")
	}
	var disputed bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM disputes WHERE tenant_id = $1 AND payment_intent_id = $2 AND status IN ('evidence_required', 'represented', 'pre_arbitration'))`,
		tenantID, piID).Scan(&disputed); err != nil {
		return nil, err
	}
	if disputed {
		// The chargeback already returns the money to the cardholder; a refund would pay twice.
		return nil, fmt.Errorf("%w: the payment has an open dispute", ErrConflict)
	}
	// Reserve the refundable amount atomically, so two concurrent refunds cannot exceed it.
	tag, err := s.pool.Exec(ctx, `UPDATE payment_intents SET amount_refunded = amount_refunded + $3, updated_at = now()
		WHERE tenant_id = $1 AND id = $2 AND amount_refunded + $3 <= amount_captured`, tenantID, piID, amount)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, invalid("amount exceeds the refundable balance")
	}
	unreserve := func() {
		_, _ = s.pool.Exec(ctx, `UPDATE payment_intents SET amount_refunded = amount_refunded - $3 WHERE tenant_id = $1 AND id = $2`, tenantID, piID, amount)
	}
	ref := &Refund{ID: ids.New("re"), Object: "refund", PaymentIntentID: piID, Amount: amount, Currency: pi.Currency}
	if pi.txid != "" {
		ref.Method, ref.Status = "pix_return", "pending"
		devID := strings.ToLower(ref.ID[3:]) // 26 alphanumerics
		shares := reversalShares(pi.MerchantID, pi.splits, pi.SplitReversal, pi.Amount, amount)
		ps := append(walletDebits(shares), ledger.Posting{Account: ledger.AccPixInTransit, Direction: ledger.Credit, Amount: amount})
		if err := s.post(ctx, tenantID, "refund:"+ref.ID, "pix_refund_send", ref.ID, ps); err != nil {
			unreserve()
			return nil, err
		}
		if _, err := s.pix.Devolver(ctx, pi.e2e, devID, apipix.DevolucaoRequest{Valor: apipix.FormatValor(amount), Natureza: "ORIGINAL"}); err != nil {
			_ = s.post(ctx, tenantID, "refund-failed:"+ref.ID, "pix_refund_returned", ref.ID, ledger.PayoutReturned(pi.MerchantID, amount))
			unreserve()
			return nil, err
		}
		if _, err := s.pool.Exec(ctx, `INSERT INTO refunds (id, tenant_id, payment_intent_id, amount, status, method, devolucao_id) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			ref.ID, tenantID, piID, amount, ref.Status, ref.Method, devID); err != nil {
			return nil, err
		}
	} else {
		ref.Method = "card_credit"
		if err := s.refundCard(ctx, tenantID, pi, ref); err != nil {
			unreserve()
			return nil, err
		}
	}
	s.releaseHold(ctx, tenantID, piID)
	newStatus := StatusPartiallyRefunded
	if pi.AmountRefunded+amount == pi.AmountCaptured {
		newStatus = StatusRefunded
	}
	_, _ = s.pool.Exec(ctx, `UPDATE payment_intents SET status = $3 WHERE tenant_id = $1 AND id = $2`, tenantID, piID, newStatus)
	return ref, nil
}

func (s *Service) refundCard(ctx context.Context, tenantID string, pi *Intent, ref *Refund) error {
	var terminal, mcc, mid, name, city string
	if err := s.pool.QueryRow(ctx, `SELECT a.terminal_id, m.mcc, m.scheme_mid, m.trade_name, m.city FROM authorizations a JOIN merchants m ON m.id = $2
		WHERE a.auth_id = $1`, pi.authID, pi.MerchantID).Scan(&terminal, &mcc, &mid, &name, &city); err != nil {
		return err
	}
	pan, err := s.vault.RevealPAN(ctx, pi.panToken)
	if err != nil {
		return err
	}
	// Refunds are not tapped. Their idempotency key on the terminal comes from a namespace the
	// terminal can never use (terminal STANs are digits), derived from the refund ID.
	res, err := s.sw.Authorize(ctx, authswitch.Request{
		AuthID: ids.New("auth"), TenantID: tenantID, PaymentIntentID: pi.ID, Kind: authswitch.Refund, Amount: ref.Amount,
		CurrencyNumeric: s.cfg.CurrencyNumeric, Channel: "card_present", TerminalID: terminal, TerminalSTAN: platformSTAN(ref.ID),
		AcquirerID: s.cfg.AcquirerID,
		Card:       authswitch.Card{PAN: pan, PANRef: pi.panToken, EntryMode: "012", Funding: pi.funding, Brand: pi.brand},
		Merchant:   authswitch.Merchant{SchemeMID: mid, MCC: mcc, Name: name, City: city, Country: "BR"},
	})
	if err != nil {
		return err
	}
	if !res.Approved {
		return fmt.Errorf("%w: refund authorization %s (%s)", ErrDeclined, res.ResponseCode, res.Decline.Code)
	}
	if err := s.post(ctx, tenantID, "refund:"+ref.ID, "refund", ref.ID, cardRefund(pi.brand, reversalShares(pi.MerchantID, pi.splits, pi.SplitReversal, pi.Amount, ref.Amount), ref.Amount)); err != nil {
		return err
	}
	ref.Status = "succeeded"
	if _, err := s.pool.Exec(ctx, `INSERT INTO refunds (id, tenant_id, payment_intent_id, amount, status, method, auth_id) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		ref.ID, tenantID, pi.ID, ref.Amount, ref.Status, ref.Method, res.AuthID); err != nil {
		return err
	}
	s.notify(ctx, tenantID, "refund.succeeded", map[string]any{"id": ref.ID, "payment_intent_id": pi.ID, "amount": ref.Amount})
	return nil
}

// GetRefund loads a refund.
func (s *Service) GetRefund(ctx context.Context, tenantID, id string) (*Refund, error) {
	r := &Refund{Object: "refund", Currency: s.cfg.Currency}
	err := s.pool.QueryRow(ctx, `SELECT id, payment_intent_id, amount, status, method FROM refunds WHERE tenant_id = $1 AND id = $2`, tenantID, id).
		Scan(&r.ID, &r.PaymentIntentID, &r.Amount, &r.Status, &r.Method)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}
