package payments

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/authswitch"
	"github.com/monolito123/Gooners/payments/platform/internal/carddata"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/pricing"
	"github.com/monolito123/Gooners/payments/platform/internal/risk"
	"github.com/monolito123/Gooners/payments/platform/internal/vault"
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

	link *PaymentLink // the one the customer opened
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
	// CancellationReason is the caller's reason, or expired or compliance when nobody canceled it.
	CancellationReason string `json:"cancellation_reason,omitempty"`
	// LatePayments are Pix that arrived when nobody was waiting for them, on their way back.
	LatePayments  []LatePayment  `json:"late_payments,omitempty"`
	Receipt       map[string]any `json:"receipt"`
	Splits        []Split        `json:"splits,omitempty"`
	SplitReversal string         `json:"split_reversal,omitempty"`
	PaymentLinkID string         `json:"payment_link_id,omitempty"`
	CreatedAt     string         `json:"created_at"`
	UpdatedAt     string         `json:"updated_at"`

	splits                                                []storedSplit
	tenantID, authID, panToken, txid, e2e, brand, funding string
	codeTxid                                              string // the static code's it was paid with
	installments                                          int
	installmentType                                       string
	descriptor, recipient                                 string
	capturedAt, pixExpiresAt                              time.Time
	pixOpen                                               bool // the PSP may still take a Pix for it
}

const intentCols = `id, tenant_id::text, merchant_id, status, amount, amount_captured, amount_refunded, currency, channel, capture_method,
	installments, installment_type, COALESCE(description, ''), COALESCE(metadata, '{}'::jsonb), COALESCE(auth_id, ''), COALESCE(card_brand, ''),
	COALESCE(card_last4, ''), COALESCE(card_funding, ''), COALESCE(pan_token, ''), COALESCE(pix_txid, ''), COALESCE(pix_e2e, ''),
	COALESCE(pix_copia_e_cola, ''), COALESCE(decline_code, ''), COALESCE(receipt_event_id, ''), COALESCE(receipt_claim_url, ''), created_at, updated_at,
	COALESCE(statement_descriptor, ''), COALESCE(receipt_recipient, ''), COALESCE(splits, 'null'::jsonb), COALESCE(split_reversal, ''), captured_at,
	COALESCE(cancellation_reason, ''), pix_open, pix_expires_at, COALESCE(pix_code_txid, ''), COALESCE(payment_link_id, '')`

func scanIntent(row pgx.Row) (*Intent, error) {
	in := &Intent{Object: "payment_intent", CaptureMethod: "automatic"}
	var meta, splits []byte
	var last4, copia, decline, receiptID, claim string
	var created, updated time.Time
	var captured, expires *time.Time
	err := row.Scan(&in.ID, &in.tenantID, &in.MerchantID, &in.Status, &in.Amount, &in.AmountCaptured, &in.AmountRefunded, &in.Currency, &in.Channel,
		&in.CaptureMethod, &in.installments, &in.installmentType, &in.Description, &meta, &in.authID, &in.brand, &last4, &in.funding,
		&in.panToken, &in.txid, &in.e2e, &copia, &decline, &receiptID, &claim, &created, &updated, &in.descriptor, &in.recipient, &splits, &in.SplitReversal, &captured,
		&in.CancellationReason, &in.pixOpen, &expires, &in.codeTxid, &in.PaymentLinkID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if captured != nil {
		in.capturedAt = *captured
	}
	if expires != nil {
		in.pixExpiresAt = *expires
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
			if in.Status == StatusFailed {
				att["customer_message"] = failureMessage(decline)
			}
		}
		in.LatestAttempt = att
	}
	if in.txid != "" || in.e2e != "" {
		att := map[string]any{"type": "pix"}
		if txid := cmp.Or(in.txid, in.codeTxid); txid != "" {
			att["txid"] = txid
		}
		if in.codeTxid != "" {
			att["static_code"] = true
		}
		if in.e2e != "" {
			att["end_to_end_id"] = in.e2e
		}
		in.LatestAttempt = att
		if in.Status == StatusRequiresAction {
			in.NextAction = map[string]any{"type": "pix_qr", "txid": in.txid, "br_code": copia, "expires_at": in.pixExpiresAt.UTC().Format(time.RFC3339)}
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
	link := cmp.Or(in.link, &PaymentLink{})
	id := ids.New("pi")
	if _, err := s.pool.Exec(ctx, `INSERT INTO payment_intents (id, tenant_id, merchant_id, status, amount, currency, channel, capture_method, installments, installment_type, description, metadata, statement_descriptor, receipt_recipient, splits, split_reversal,
			payment_link_id, link_paid_once)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'automatic', $8, $9, NULLIF($10, ''), $11, NULLIF($12, ''), NULLIF($13, ''), $14, NULLIF($15, ''), NULLIF($16, ''), $17)`,
		id, tenantID, in.MerchantID, StatusRequiresPaymentMethod, in.Amount, in.Currency, in.Channel, in.Installments, in.InstallmentType, in.Description, meta, in.StatementDescriptor, recipient,
		splitsJSON, reversal, link.ID, link.SingleUse); err != nil {
		return nil, err
	}
	return s.GetIntent(ctx, tenantID, id)
}

// GetIntent loads a payment intent.
func (s *Service) GetIntent(ctx context.Context, tenantID, id string) (*Intent, error) {
	in, err := scanIntent(s.pool.QueryRow(ctx, `SELECT `+intentCols+` FROM payment_intents WHERE tenant_id = $1 AND id = $2`, tenantID, id))
	if err == nil && in.txid != "" && in.Status != StatusRequiresAction {
		in.LatePayments, err = s.latePayments(ctx, in)
	}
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
	// Gone reports whether the terminal is no longer waiting for the answer. A sale it cannot
	// be told about is not made.
	Gone func() bool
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
	// Waited is how much of the time went into waiting for the card host.
	Waited time.Duration `json:"-"`
}

var emvAID = regexp.MustCompile(`^[0-9A-F]{10,32}$`)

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
		if _, err := s.failPayment(ctx, tenantID, pi.ID, code); err != nil {
			s.log.Error("fail a payment", "payment_intent", pi.ID, "code", code, "err", err) // FinishInterruptedPayments ends it
		}
	}

	card, err := s.dec.Decrypt(ctx, ta.Format, ta.KSN, ta.Ciphertext)
	if err != nil {
		fail(declineProcessing)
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
			fail(declineProcessing)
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
	switch {
	case errors.Is(err, vault.ErrNumber):
		fail("invalid_number")
		return nil, invalid("card: %v", err)
	case err != nil: // the vault's KMS or database, not the card
		fail(declineProcessing)
		return nil, err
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
		fail(declineProcessing)
		return nil, err
	}
	cardView := map[string]any{"brand": brand, "last4": stored.Last4, "funding": funding}
	method := map[string]any{"type": "card", "brand": brand, "funding": funding, "last4": stored.Last4, "entry_mode": "contactless", "cvm": cvm}
	if aid := strings.ToUpper(card.AID); emvAID.MatchString(aid) {
		method["aid"] = aid
	}
	if card.Label != "" {
		method["application_label"] = card.Label
	}
	if act := ra.act(); act.Declines() || (act.StepsUp() && card.PINBlockHex == "") {
		card = carddata.Card{}
		out := &TerminalResult{PaymentIntentID: pi.ID, Status: "declined", DeclineCode: declineRisk, Card: cardView, CustomerMessage: failureMessage(declineRisk)}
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
			if err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return s.openReview(ctx, tx, tenantID, m.ID, ta.TerminalID, pi.ID, ra) }); err != nil {
				s.log.Error("open risk review", "assessment", ra.id, "err", err)
			}
		}
		mAuthorizations.Inc("risk_" + out.Status)
		return out, nil
	}

	gone := func() bool { return ta.Gone != nil && ta.Gone() }
	lost := &TerminalResult{PaymentIntentID: pi.ID, Status: "declined", DeclineCode: declineConnectionLost, Card: cardView, CustomerMessage: failureMessage(declineConnectionLost)}
	if gone() {
		card = carddata.Card{}
		fail(declineConnectionLost)
		s.riskOutcome(ctx, ra, "risk_connection_lost")
		mAuthorizations.Inc("connection_lost")
		return lost, nil
	}
	// Written before anything is sent: whatever happens next, the payment leads to its
	// authorization.
	authID := ids.New("auth")
	if _, err := s.pool.Exec(ctx, `UPDATE payment_intents SET auth_id = $3, card_brand = $4, card_last4 = $5, card_funding = $6, pan_token = $7, updated_at = now()
		WHERE tenant_id = $1 AND id = $2`, tenantID, pi.ID, authID, brand, stored.Last4, funding, stored.Token); err != nil {
		fail(declineProcessing)
		return nil, err
	}
	res, err := s.sw.Authorize(ctx, authswitch.Request{
		AuthID: authID, TenantID: tenantID, PaymentIntentID: pi.ID, Kind: authswitch.Purchase, Amount: pi.Amount,
		CurrencyNumeric: s.cfg.CurrencyNumeric, Channel: "card_present", TerminalID: ta.TerminalID, TerminalSTAN: ta.TerminalSTAN,
		TerminalLocal: ta.LocalTime, AcquirerID: s.cfg.AcquirerID, MDRCents: mdr, InterchangeCents: ic,
		Card: authswitch.Card{PAN: card.PAN, PANRef: stored.Token, Expiry: card.Expiry, Track2: card.Track2, PANSequence: card.PANSequence,
			EntryMode: "071", EMVHex: card.EMVHex, AID: card.AID, PINBlockHex: card.PINBlockHex, Funding: funding, Brand: brand},
		Merchant: authswitch.Merchant{SchemeMID: m.SchemeMID, MCC: m.MCC, Name: firstNonEmpty(pi.descriptor, m.TradeName), City: m.City, Country: "BR"},
	})
	card = carddata.Card{} // drop clear card data as soon as the switch has it
	if errors.Is(err, authswitch.ErrInFlight) || errors.Is(err, authswitch.ErrSTANReused) {
		// Nothing was sent for this payment: release it so the terminal can retry with a fresh STAN.
		_, _ = s.pool.Exec(ctx, `UPDATE payment_intents SET status = $3, auth_id = NULL, card_brand = NULL, card_last4 = NULL, card_funding = NULL, pan_token = NULL, updated_at = now()
			WHERE tenant_id = $1 AND id = $2 AND status = $4`, tenantID, pi.ID, StatusRequiresPaymentMethod, StatusProcessing)
		return nil, fmt.Errorf("%w: terminal STAN %s is already used today (%v)", ErrConflict, ta.TerminalSTAN, err)
	}
	out := &TerminalResult{PaymentIntentID: pi.ID, ResponseCode: res.ResponseCode, AuthCode: res.AuthCode, RRN: res.RRN, Card: cardView, Waited: res.Waited}
	// notWritten answers for a sale that was undone because the platform could not write it down.
	notWritten := func() *TerminalResult {
		s.riskOutcome(ctx, ra, "risk_processing_error")
		mAuthorizations.Inc("given_up")
		out.Status, out.DeclineCode, out.CustomerMessage, out.IssuerResponse = "declined", declineProcessing, failureMessage(declineProcessing), nil
		return out
	}
	if err != nil {
		// What the bank answered is not known, nor whether that was written down: an approval nobody
		// knows of would stay on the customer's card.
		s.log.Error("authorize", "payment_intent", pi.ID, "authorization", authID, "err", err)
		if _, gerr := s.giveUp(ctx, tenantID, pi.ID, declineProcessing); gerr != nil {
			return nil, errors.Join(err, gerr) // FinishInterruptedPayments gives it up
		}
		return notWritten(), nil
	}
	if res.IssuerEMVHex != "" {
		out.IssuerResponse = &IssuerResponse{ARPCAndScripts: strings.ToUpper(res.IssuerEMVHex)}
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
		if res.Status == authswitch.StatusError {
			// No route could take it. That is the platform's own failure: no bank declined the card, and
			// a terminal is no card tester for having been switched on during an outage.
			s.riskOutcome(ctx, ra, "risk_not_sent")
			mAuthorizations.Inc("not_sent")
			return out, nil
		}
		s.riskOutcome(ctx, ra, out.Status)
		mAuthorizations.Inc(out.Status)
		return out, nil
	}

	if gone() {
		// The bank approved, but the terminal that would show it has left. The cashier will charge
		// again, so this sale is undone before it exists.
		s.riskOutcome(ctx, ra, "risk_connection_lost")
		mAuthorizations.Inc("connection_lost")
		lost.Waited = res.Waited
		if _, err := s.giveUp(ctx, tenantID, pi.ID, declineConnectionLost); err != nil {
			return nil, err // FinishInterruptedPayments goes on with it
		}
		return lost, nil
	}
	receipt := receiptInput{
		Method:         method,
		Authorization:  map[string]any{"code": res.AuthCode, "rrn": res.RRN, "stan": res.NetworkSTAN, "terminal_id": ta.TerminalID, "approved_at": s.cfg.Now().UTC().Format(time.RFC3339)},
		JournalEventID: ta.JournalEventID, At: s.cfg.Now(),
	}
	settle, err := s.capture(ctx, tenantID, pi, m, cardSale{brand: brand, funding: funding, mdr: mdr, interchange: ic, receipt: receipt,
		hold: ra.act().Holds(), terminal: ta.TerminalID, assessment: ra})
	if errors.Is(err, errGivenUp) {
		return notWritten(), nil
	}
	if err != nil {
		return nil, err
	}
	out.Status = "approved"
	if cvm == "online_pin" {
		out.CVM = cvm
	}
	s.riskOutcome(ctx, ra, out.Status)
	mAuthorizations.Inc(out.Status)
	out.Settlement = settle
	out.Receipt = s.issueReceipt(ctx, tenantID, pi, m, receipt)
	return out, nil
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
	for n > 0 && !utf8.RuneStart(s[n]) {
		n-- // never half an accented letter
	}
	return s[:n]
}
