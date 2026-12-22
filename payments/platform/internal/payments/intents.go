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
	"github.com/monolito123/Gooners/payments/platform/internal/risk"
	"github.com/monolito123/Gooners/payments/platform/internal/webhooks"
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
	capturedAt                                            time.Time
}

const intentCols = `id, tenant_id::text, merchant_id, status, amount, amount_captured, amount_refunded, currency, channel, capture_method,
	installments, installment_type, COALESCE(description, ''), COALESCE(metadata, '{}'::jsonb), COALESCE(auth_id, ''), COALESCE(card_brand, ''),
	COALESCE(card_last4, ''), COALESCE(card_funding, ''), COALESCE(pan_token, ''), COALESCE(pix_txid, ''), COALESCE(pix_e2e, ''),
	COALESCE(pix_copia_e_cola, ''), COALESCE(decline_code, ''), COALESCE(receipt_event_id, ''), COALESCE(receipt_claim_url, ''), created_at, updated_at,
	COALESCE(statement_descriptor, ''), COALESCE(receipt_recipient, ''), COALESCE(splits, 'null'::jsonb), COALESCE(split_reversal, ''), captured_at`

func scanIntent(row pgx.Row) (*Intent, error) {
	in := &Intent{Object: "payment_intent", CaptureMethod: "automatic"}
	var meta, splits []byte
	var last4, copia, decline, receiptID, claim string
	var created, updated time.Time
	var captured *time.Time
	err := row.Scan(&in.ID, &in.tenantID, &in.MerchantID, &in.Status, &in.Amount, &in.AmountCaptured, &in.AmountRefunded, &in.Currency, &in.Channel,
		&in.CaptureMethod, &in.installments, &in.installmentType, &in.Description, &meta, &in.authID, &in.brand, &last4, &in.funding,
		&in.panToken, &in.txid, &in.e2e, &copia, &decline, &receiptID, &claim, &created, &updated, &in.descriptor, &in.recipient, &splits, &in.SplitReversal, &captured)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if captured != nil {
		in.capturedAt = *captured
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
		fail(declineProcessing)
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
			if err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return s.openReview(ctx, tx, tenantID, m.ID, ta.TerminalID, pi.ID, ra) }); err != nil {
				s.log.Error("open risk review", "assessment", ra.id, "err", err)
			}
		}
		mAuthorizations.Inc("risk_" + out.Status)
		return out, nil
	}

	gone := func() bool { return ta.Gone != nil && ta.Gone() }
	lost := &TerminalResult{PaymentIntentID: pi.ID, Status: "declined", DeclineCode: declineConnectionLost, Card: cardView,
		CustomerMessage: "A conexão caiu e nada foi cobrado. Tente de novo."}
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
			EntryMode: "071", EMVHex: card.EMVHex, PINBlockHex: card.PINBlockHex, Funding: funding, Brand: brand},
		Merchant: authswitch.Merchant{SchemeMID: m.SchemeMID, MCC: m.MCC, Name: firstNonEmpty(pi.descriptor, m.TradeName), City: m.City, Country: "BR"},
	})
	card = carddata.Card{} // drop clear card data as soon as the switch has it
	if errors.Is(err, authswitch.ErrInFlight) || errors.Is(err, authswitch.ErrSTANReused) {
		// Nothing was sent for this payment: release it so the terminal can retry with a fresh STAN.
		_, _ = s.pool.Exec(ctx, `UPDATE payment_intents SET status = $3, auth_id = NULL, card_brand = NULL, card_last4 = NULL, card_funding = NULL, pan_token = NULL, updated_at = now()
			WHERE tenant_id = $1 AND id = $2 AND status = $4`, tenantID, pi.ID, StatusRequiresPaymentMethod, StatusProcessing)
		return nil, fmt.Errorf("%w: terminal STAN %s is already used today (%v)", ErrConflict, ta.TerminalSTAN, err)
	}
	if err != nil {
		fail(declineProcessing) // an authorization that may have been sent is reversed by FinishInterrupted
		return nil, err
	}
	out := &TerminalResult{PaymentIntentID: pi.ID, ResponseCode: res.ResponseCode, AuthCode: res.AuthCode, RRN: res.RRN, Card: cardView}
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
		s.riskOutcome(ctx, ra, out.Status)
		mAuthorizations.Inc(out.Status)
		return out, nil
	}

	if gone() {
		// The bank approved, but the terminal that would show it has left. The cashier will charge
		// again, so this sale is undone before it exists.
		s.riskOutcome(ctx, ra, "risk_connection_lost")
		mAuthorizations.Inc("connection_lost")
		if _, err := s.giveUp(ctx, tenantID, pi.ID, declineConnectionLost); err != nil {
			return nil, err // FinishInterruptedPayments goes on with it
		}
		return lost, nil
	}
	receipt := receiptInput{
		Method:         map[string]any{"type": "card", "brand": brand, "funding": funding, "last4": stored.Last4, "entry_mode": "contactless", "cvm": cvm},
		Authorization:  map[string]any{"code": res.AuthCode, "rrn": res.RRN, "stan": res.NetworkSTAN, "terminal_id": ta.TerminalID, "approved_at": s.cfg.Now().UTC().Format(time.RFC3339)},
		JournalEventID: ta.JournalEventID, At: s.cfg.Now(),
	}
	settle, err := s.capture(ctx, tenantID, pi, m, cardSale{brand: brand, funding: funding, mdr: mdr, interchange: ic, receipt: receipt,
		hold: ra.act().Holds(), terminal: ta.TerminalID, assessment: ra})
	if errors.Is(err, errGivenUp) {
		s.riskOutcome(ctx, ra, "risk_processing_error")
		mAuthorizations.Inc("given_up")
		out.Status, out.DeclineCode, out.CustomerMessage, out.IssuerResponse = "declined", declineProcessing, "Não foi possível concluir a venda e nada foi cobrado. Tente de novo.", nil
		return out, nil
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
	err = s.pool.QueryRow(ctx, `SELECT tenant_id::text, id FROM payment_intents WHERE pix_txid = $1`, p.TxID).Scan(&tenantID, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		s.log.Warn("pix for unknown txid", "txid", p.TxID, "e2e", p.EndToEndID)
		return nil // not ours; acknowledge so the PSP stops retrying
	}
	if err != nil {
		return err // the PSP sends it again
	}
	pi, err := s.GetIntent(ctx, tenantID, id)
	if err != nil {
		return err
	}
	if pi.Status == StatusRequiresAction {
		if err := s.receivePix(ctx, pi, p); err != nil {
			return err
		}
		if pi, err = s.GetIntent(ctx, tenantID, id); err != nil {
			return err
		}
	}
	// What was returned of it comes after the Pix itself, also when both arrive together.
	return s.applyDevolucoes(ctx, pi, p)
}

// receivePix credits a Pix to the merchant whose charge it paid.
func (s *Service) receivePix(ctx context.Context, pi *Intent, p *apipix.Pix) error {
	tenantID := pi.tenantID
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
	receipt := receiptInput{Method: map[string]any{"type": "pix", "end_to_end_id": p.EndToEndID}, At: s.cfg.Now()}
	posted, err := s.postAlso(ctx, tenantID, "pix:"+p.EndToEndID, "pix_received", pi.ID, ps, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE payment_intents SET status = $3, amount_captured = $4, pix_e2e = $5, fee = $7, settlement_mode = 'instant', captured_at = $8, receipt_input = $9, updated_at = now()
			WHERE tenant_id = $1 AND id = $2 AND status = $6`,
			tenantID, pi.ID, StatusCaptured, amount, p.EndToEndID, StatusRequiresAction, fee, receipt.At, s.receiptJSON(receipt))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: the payment changed meanwhile", ErrConflict)
		}
		return webhooks.Enqueue(ctx, tx, tenantID, "payment_intent.captured", capturedEvent(pi, amount))
	})
	if err != nil || !posted {
		return err
	}
	mPixReceived.Inc()
	pi.e2e = p.EndToEndID
	s.issueReceipt(ctx, tenantID, pi, m, receipt)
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
		r, err := s.refundBy(ctx, `tenant_id = $1 AND payment_intent_id = $2 AND devolucao_id = $3`, pi.tenantID, pi.ID, d.ID)
		if errors.Is(err, ErrNotFound) {
			// Made outside the platform (in the bank's own screens): the daily reconciliation
			// raises it, since the merchant was not debited for it.
			s.log.Error("a devolução nobody here asked for", "payment_intent", pi.ID, "e2e", p.EndToEndID, "devolucao", d.ID, "status", d.Status)
			continue
		}
		if err != nil {
			return err
		}
		if r.Status != refundPending {
			continue
		}
		if err := s.applyDevolucao(ctx, r, &d); err != nil {
			return err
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
	var posted bool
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
		posted, err = s.postAlso(ctx, pi.tenantID, key, "pix_med_return", pi.ID, ps, func(ctx context.Context, tx pgx.Tx) error {
			if err := adjust(ctx, tx, adjustment{tenant: pi.tenantID, merchant: pi.MerchantID, paymentIntent: pi.ID, kind: adjMEDReturn, subject: key,
				amount: amount, reason: medReasons[d.Natureza], at: s.cfg.Now()}); err != nil {
				return err
			}
			if err := recountRefunded(ctx, tx, pi.tenantID, pi.ID); err != nil {
				return err
			}
			return webhooks.Enqueue(ctx, tx, pi.tenantID, "payment_intent.med_returned", map[string]any{"id": pi.ID, "object": "payment_intent", "amount": amount, "natureza": d.Natureza, "devolucao_id": d.ID})
		})
		if errors.Is(err, ledger.ErrIdempotencyConflict) {
			break // posted by a concurrent delivery, with the balance it saw
		}
		if err == nil {
			break
		}
		if !errors.Is(err, ErrFunds) || attempt == 2 {
			return err
		}
	}
	if !posted {
		return nil // by a concurrent delivery
	}
	mMED.Inc(d.Natureza)
	s.log.Warn("pix returned under MED", "payment_intent", pi.ID, "e2e", e2e, "natureza", d.Natureza, "amount", amount)
	return nil
}

// medReasons are the reasons a Pix returned under the MED carries.
var medReasons = map[string]string{apipix.NaturezaMEDFraude: "fraud", apipix.NaturezaMEDOperacional: "operational"}
