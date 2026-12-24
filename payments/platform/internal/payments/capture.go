package payments

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/authswitch"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/pricing"
	"github.com/monolito123/Gooners/payments/platform/internal/receipts"
	"github.com/monolito123/Gooners/payments/platform/internal/signer"
	"github.com/monolito123/Gooners/payments/platform/internal/webhooks"
)

// An approved card is either sold or given back, never left in between. Everything that makes it
// a sale (its journal, its receivables, the payment's status, what its receipt will say) is
// written in one transaction. When that cannot happen, or the terminal left before it did, the
// payment is given up: the approval is reversed at the network and the payment fails. The
// payment's row decides between the two, so they cannot both happen, and the periodic jobs
// give up what a stopped process left open. Paying the merchant at once and signing the
// receipt come after, and neither can undo the sale.

// interruptedAfter is how long an authorization or a payment stays halfway before it counts as
// left by a process that stopped. No request runs this long (api.requestBudget).
const interruptedAfter = 2 * time.Minute

// Why a payment failed here rather than at the bank, as its decline code.
const (
	declineProcessing     = "processing_error"
	declineConnectionLost = "connection_lost"
	declineRisk           = "risk_declined"
)

// failureMessage is what a failed payment's decline code tells the customer, for the terminal's
// answer and for a phone that never got it and reads the payment instead (docs/02 §4.5).
func failureMessage(code string) string {
	switch code {
	case declineConnectionLost:
		return "A conexão caiu e nada foi cobrado. Tente de novo."
	case declineProcessing:
		return "Não foi possível concluir a venda e nada foi cobrado. Tente de novo."
	case declineRisk:
		return "Venda não autorizada. Use outro meio de pagamento."
	}
	return authswitch.CustomerMessage(code)
}

// cardSale is an approved card about to be captured.
type cardSale struct {
	brand, funding   string
	mdr, interchange int64
	receipt          receiptInput
	hold             bool // the money waits for a risk review (docs/07 §3.6)
	terminal         string
	assessment       *assessment
}

// share of a sale that one merchant receives, and how it settles.
type settledShare struct {
	merchant     *Merchant
	amount       int64
	suffix       string // tells its registrar effect ("" is the merchant of record's)
	eligible     bool   // its own plan and tier settle instantly
	volume       int64
	parts        []advance
	dates        []time.Time
	instant      bool
	fee, reserve int64
	limited      bool // it would have settled instantly, but the merchant's exposure limit is full
}

// show adds to a settlement what the merchant needs to know beyond the usual.
func (sh *settledShare) show(out map[string]any) map[string]any {
	if sh.reserve > 0 {
		out["reserve"] = sh.reserve
	}
	if sh.limited {
		out["limited"] = true
	}
	return out
}

func settlementModeName(instant bool) string {
	if instant {
		return "instant"
	}
	return "standard"
}

// capture turns an approved card into a sale and releases it instantly when the merchant is
// eligible (docs/07 §1). A held sale's receivables wait for its risk review: no instant release,
// no advance, no settlement (docs/07 §3.6). It answers errGivenUp when the sale did not
// happen; the approval is then reversed.
func (s *Service) capture(ctx context.Context, tenantID string, pi *Intent, m *Merchant, c cardSale) (map[string]any, error) {
	now := s.cfg.Now()
	dates := pricing.SettlementDates(now, c.funding, pi.installments)
	// The sale's net goes to the merchant of record; in the same journal, the other split
	// recipients' shares move to them (splits.go).
	others, kept := splitShares(m.ID, pi.splits, pi.Amount, c.mdr)
	own := &settledShare{merchant: m, amount: kept}
	shares := []*settledShare{own}
	ps := ledger.CardCapture(c.brand, m.ID, ledger.CardCaptureAmounts{Gross: pi.Amount, MDR: c.mdr, Interchange: c.interchange, SchemeFees: s.cfg.Costs.SchemeFees(pi.Amount)})
	ps = append(ps, splitPostings(ledger.MerchantPayable, m.ID, others)...)
	err := func() error {
		for _, o := range others {
			r, err := s.GetMerchant(ctx, tenantID, o.merchant)
			if err != nil {
				return err
			}
			shares = append(shares, &settledShare{merchant: r, amount: o.amount, suffix: ":" + r.ID})
		}
		for _, sh := range shares {
			_, instant := s.cfg.Costs.AnnualRate(sh.merchant.RiskTier)
			if sh.eligible = sh.merchant.Plan.Instant && instant && !c.hold; sh.eligible {
				// Read before this sale's receivables exist: a sale does not raise its own limit.
				var err error
				if sh.volume, err = s.volume(ctx, tenantID, sh.merchant.ID); err != nil {
					s.log.Warn("instant settlement: no exposure limit; the share settles on schedule", "payment_intent", pi.ID, "merchant", sh.merchant.ID, "err", err)
					sh.eligible = false
				}
			}
		}
		_, err := s.postAlso(ctx, tenantID, "capture:"+pi.ID, "card_capture", pi.ID, ps, func(ctx context.Context, tx pgx.Tx) error {
			return s.recordSale(ctx, tx, tenantID, pi, c, shares, dates, now)
		})
		return err
	}()
	if err != nil {
		s.log.Error("capture", "payment_intent", pi.ID, "err", err)
		givenUp, gerr := s.giveUp(ctx, tenantID, pi.ID, declineProcessing)
		if gerr != nil {
			return nil, errors.Join(err, gerr) // FinishInterruptedPayments gives it up
		}
		if now, gerr := s.GetIntent(ctx, tenantID, pi.ID); givenUp || gerr != nil || now.Status != StatusCaptured {
			return nil, errors.Join(errGivenUp, gerr)
		}
		// The payment is captured after all: only the answer to the commit was lost.
	}

	for _, sh := range shares {
		if sh.eligible {
			s.releaseNow(ctx, tenantID, pi.ID, sh)
		}
	}
	if own.instant {
		if _, err := s.pool.Exec(ctx, `UPDATE payment_intents SET settlement_mode = 'instant' WHERE tenant_id = $1 AND id = $2`, tenantID, pi.ID); err != nil {
			s.log.Error("record the settlement mode", "payment_intent", pi.ID, "err", err)
		}
	}
	out := own.show(map[string]any{"mode": settlementModeName(own.instant), "merchant_discount": c.mdr, "advance_fee": own.fee, "net_available": kept - own.fee - own.reserve,
		"settles_on": dates[len(dates)-1].Format("2006-01-02")})
	var splitOut []map[string]any
	for _, sh := range shares[1:] {
		splitOut = append(splitOut, sh.show(map[string]any{"account_id": sh.merchant.AccountID, "amount": sh.amount, "mode": settlementModeName(sh.instant), "advance_fee": sh.fee}))
	}
	if len(splitOut) > 0 {
		out["splits"] = splitOut
	}
	if c.hold {
		out["held"] = true // shown to the merchant: the money waits for a review
	}
	return out, nil
}

// errGivenUp is a payment that was given up before its capture.
var errGivenUp = fmt.Errorf("%w: the payment was given up", ErrConflict)

// recordSale writes what a card sale changes besides the ledger, in the capture journal's
// transaction.
func (s *Service) recordSale(ctx context.Context, tx pgx.Tx, tenantID string, pi *Intent, c cardSale, shares []*settledShare, dates []time.Time, now time.Time) error {
	// A decline code on a payment still processing is a payment being given up.
	tag, err := tx.Exec(ctx, `UPDATE payment_intents SET status = $3, amount_captured = amount, fee = $4, settlement_mode = $5, captured_at = $6, receipt_input = $7, updated_at = now()
		WHERE tenant_id = $1 AND id = $2 AND status = $8 AND decline_code IS NULL`,
		tenantID, pi.ID, StatusCaptured, c.mdr, settlementMode(false, len(dates)), now, s.receiptJSON(c.receipt), StatusProcessing)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errGivenUp
	}
	arr := arrangement(c.brand, c.funding)
	for _, sh := range shares {
		sh.parts, sh.dates = nil, nil // a serialization conflict runs this again
		for i, amount := range pricing.Split(sh.amount, len(dates)) {
			if amount == 0 {
				continue // a share too small for every installment to carry a centavo
			}
			a := advance{amount: amount}
			if err := tx.QueryRow(ctx, `INSERT INTO receivables (tenant_id, merchant_id, payment_intent_id, brand, arrangement, settles_on, amount, status, held)
				VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending', $8) RETURNING id`, tenantID, sh.merchant.ID, pi.ID, c.brand, arr, dates[i], a.amount, c.hold).Scan(&a.id); err != nil {
				return err
			}
			sh.parts, sh.dates = append(sh.parts, a), append(sh.dates, dates[i])
		}
	}
	if c.hold {
		if err := s.openReview(ctx, tx, tenantID, pi.MerchantID, c.terminal, pi.ID, c.assessment); err != nil {
			return err
		}
	}
	text := "venda de " + reais(pi.Amount) + " aprovada no cartão"
	if c.hold {
		text += ", com o valor retido até uma análise"
	}
	return s.tell(ctx, tx, tenantID, pi.MerchantID, eventCaptured, capturedEvent(pi, pi.Amount), text+".")
}

// capturedEvent is the payload of payment_intent.captured.
func capturedEvent(pi *Intent, amount int64) map[string]any {
	ev := map[string]any{"id": pi.ID, "object": "payment_intent", "status": StatusCaptured, "amount": amount, "currency": pi.Currency, "merchant_id": pi.MerchantID}
	if pi.PaymentLinkID != "" {
		ev["payment_link_id"] = pi.PaymentLinkID
	}
	return ev
}

// releaseNow pays a share of a sale at once: its receivables are claimed within the merchant's
// exposure limit, their assignment to the platform is registered (docs/07 §1.6), and then they
// are paid. Whatever stops it, the sale stands and the share settles on schedule.
func (s *Service) releaseNow(ctx context.Context, tenantID, piID string, sh *settledShare) {
	m := sh.merchant
	annual, _ := s.cfg.Costs.AnnualRate(m.RiskTier)
	for i := range sh.parts {
		a := &sh.parts[i]
		a.fee = pricing.AdvanceFee(a.amount, annual, pricing.BusinessDaysBetween(s.cfg.Now(), sh.dates[i]))
		a.reserve = s.cfg.Limits.Reserve(m.RiskTier, a.amount, a.fee)
	}
	onSchedule := func(why string, err error) {
		s.log.Warn("instant settlement: "+why+"; the share settles on schedule", "payment_intent", piID, "merchant", m.ID, "err", err)
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return s.claimAdvances(ctx, tx, tenantID, m.ID, sh.volume, sh.parts) })
	if errors.Is(err, errOverLimit) {
		sh.limited = true
		mAdvanceLimited.Inc("sale")
		return
	}
	if err != nil {
		onSchedule("not claimed", err)
		return
	}
	if s.registrar != nil {
		// The terminal is waiting: a slow registrar costs the merchant the instant release,
		// never the sale.
		rctx, cancel := context.WithTimeout(ctx, registrarBudget)
		lines, err := s.receivableLines(rctx, tenantID, advanceIDs(sh.parts))
		if err == nil {
			err = s.commitAdvance(rctx, tenantID, m.ID, "capture:"+piID+sh.suffix, "instant_release", piID, lines)
		}
		cancel()
		if err != nil {
			onSchedule("not registered", err)
			if err := s.dropClaims(ctx, advanceIDs(sh.parts)); err != nil {
				s.log.Error("give receivables back", "payment_intent", piID, "err", err) // their claims lapse
			}
			return
		}
	}
	for _, a := range sh.parts {
		if err := s.payAdvance(ctx, tenantID, m.ID, piID, a); err != nil {
			onSchedule("interrupted", err) // FinishClaims resolves the claims that are left
			return
		}
		sh.fee += a.fee
		sh.reserve += a.reserve
	}
	sh.instant = true
}

// failPayment ends a payment that was being processed, with the code its merchant sees. It
// reports false when the payment was no longer being processed.
func (s *Service) failPayment(ctx context.Context, tenantID, id, code string) (bool, error) {
	failed := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE payment_intents SET status = $3, decline_code = $4, updated_at = now() WHERE tenant_id = $1 AND id = $2 AND status = $5`,
			tenantID, id, StatusFailed, code, StatusProcessing)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		failed = true
		return webhooks.Enqueue(ctx, tx, tenantID, "payment_intent.failed", map[string]any{"id": id, "decline_code": code})
	})
	return failed && err == nil, err
}

// giveUp ends a card payment that was approved, or may have been, and will not be captured: the
// approval is reversed at the network, and the payment fails with code. It reports false when
// the payment was no longer waiting for its capture. A give-up that stops halfway is finished by
// FinishInterruptedPayments.
func (s *Service) giveUp(ctx context.Context, tenantID, id, code string) (bool, error) {
	// The code stops the capture (recordSale), so from here on nothing else decides this payment.
	err := s.pool.QueryRow(ctx, `UPDATE payment_intents SET decline_code = COALESCE(decline_code, $3), updated_at = now() WHERE tenant_id = $1 AND id = $2 AND status = $4 RETURNING decline_code`,
		tenantID, id, code, StatusProcessing).Scan(&code)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	rows, err := s.pool.Query(ctx, `SELECT auth_id FROM authorizations WHERE tenant_id = $1 AND payment_intent_id = $2 AND kind = $3 AND status = 'approved'`, tenantID, id, string(authswitch.Purchase))
	if err != nil {
		return false, err
	}
	approved, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return false, err
	}
	for _, auth := range approved {
		if _, err := s.sw.Reverse(ctx, auth, 0, code); err != nil && !errors.Is(err, authswitch.ErrAlreadyReversed) {
			return false, fmt.Errorf("reverse %s: %w", auth, err)
		}
	}
	if ended, err := s.failPayment(ctx, tenantID, id, code); err != nil {
		return false, err
	} else if ended {
		mGivenUp.Inc(code)
	}
	return true, nil
}

// FinishInterruptedPayments ends what stopped processes left open: authorizations with no
// outcome are reversed, card payments that were never captured are given up, and Pix or crypto
// payments whose charge was never shown can be confirmed again, except one made through a link:
// its customer begins another. It reports how many payments it ended; one that fails does not hold
// up the others.
func (s *Service) FinishInterruptedPayments(ctx context.Context) (int, error) {
	var failed error
	if s.sw != nil {
		if _, err := s.sw.FinishInterrupted(ctx, interruptedAfter); err != nil {
			failed = err
		}
	}
	// A crypto payment held for compliance is processing too, with its charge on record.
	rows, err := s.pool.Query(ctx, `SELECT tenant_id::text, id, channel, payment_link_id IS NOT NULL FROM payment_intents p WHERE status = $1 AND updated_at < now() - make_interval(secs => $2)
			AND NOT EXISTS (SELECT 1 FROM authorizations a WHERE a.payment_intent_id = p.id AND a.status IN ('received', 'sent'))
			AND NOT EXISTS (SELECT 1 FROM crypto_charges c WHERE c.payment_intent_id = p.id)
		ORDER BY updated_at LIMIT 500`, StatusProcessing, interruptedAfter.Seconds())
	if err != nil {
		return 0, errors.Join(failed, err)
	}
	type open struct {
		tenant, id, channel string
		link                bool
	}
	todo, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (open, error) {
		var x open
		return x, r.Scan(&x.tenant, &x.id, &x.channel, &x.link)
	})
	if err != nil {
		return 0, errors.Join(failed, err)
	}
	n := 0
	for _, x := range todo {
		switch {
		case x.channel == "card_present":
			_, err = s.giveUp(ctx, x.tenant, x.id, declineProcessing)
		case x.link:
			err = s.endUnpaid(ctx, x.tenant, x.id, "abandoned", false, StatusProcessing)
		default:
			err = s.claim(ctx, x.tenant, x.id, StatusRequiresPaymentMethod, StatusProcessing)
		}
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("payment %s: %w", x.id, err))
			continue
		}
		n++
		s.log.Warn("an interrupted payment was ended", "payment_intent", x.id, "channel", x.channel)
	}
	return n, failed
}

// ---------------------------------------------------------------- receipts

// receiptInput is what a sale's receipt says beyond the payment itself. It is kept with the
// payment until the receipt is signed: a signer that is down delays receipts, it loses none.
type receiptInput struct {
	Method         map[string]any `json:"method"`
	Authorization  map[string]any `json:"authorization,omitempty"`
	JournalEventID string         `json:"journal_event_id,omitempty"`
	At             time.Time      `json:"at"`
}

// receiptJSON is in as stored with the payment, or nil when nothing signs receipts here.
func (s *Service) receiptJSON(in receiptInput) []byte {
	if s.receipts == nil && !s.cfg.SignsElsewhere {
		return nil
	}
	b, _ := json.Marshal(in)
	return b
}

// issueReceipt signs a sale's receipt, which then goes to the relays. A payment has one receipt: the
// first one recorded. One that cannot be signed now is signed by IssueMissingReceipts.
func (s *Service) issueReceipt(ctx context.Context, tenantID string, pi *Intent, m *Merchant, in receiptInput) map[string]any {
	out, err := s.signReceipt(ctx, tenantID, pi, m, in)
	if err != nil {
		s.log.Error("issue receipt", "payment_intent", pi.ID, "err", err)
	}
	return out
}

func (s *Service) signReceipt(ctx context.Context, tenantID string, pi *Intent, m *Merchant, in receiptInput) (map[string]any, error) {
	if s.receipts == nil {
		return nil, nil
	}
	address, err := s.shownAddress(ctx, m.ID)
	if err != nil {
		return nil, err
	}
	r := receipts.Receipt{PaymentIntentID: pi.ID, MerchantID: m.ID, MerchantName: m.TradeName, MerchantCNPJ: m.publicDocument(), MerchantNIP05: address, MerchantRootPub: m.rootPubHex, Amount: cmp.Or(pi.AmountCaptured, pi.Amount),
		Currency: pi.Currency, Method: in.Method, Authorization: in.Authorization, Installments: pi.installments, InstallmentType: pi.installmentType,
		SettlementDate: pricing.Date(in.At).Format("2006-01-02"), JournalEventID: in.JournalEventID, RelayURL: s.cfg.RelayURL, CreatedAt: in.At}
	if now := s.cfg.Now(); now.Sub(in.At) > signedBack {
		r.CreatedAt, r.PaidAt = now, in.At
	}
	issuer := receipts.Issuer{Author: signer.For(ctx, s.receipts.Author), ClaimBase: s.receipts.ClaimBase}
	issued, err := issuer.Issue(r)
	if err != nil {
		return nil, err
	}
	first := false
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE payment_intents SET receipt_event_id = $3, receipt_claim_url = $4, receipt_input = NULL WHERE tenant_id = $1 AND id = $2 AND receipt_event_id IS NULL`,
			tenantID, pi.ID, issued.Receipt.ID, issued.ClaimURL)
		if err != nil || tag.RowsAffected() == 0 {
			return err // signed meanwhile
		}
		first = true
		return s.keepEvent(ctx, tx, issued.Receipt, tenantID, m.ID, pi.ID, saleCopies(issued.ClaimKey, r.CreatedAt.Add(receipts.ClaimKept), pi.recipient, m.privateKey()))
	})
	if err != nil || !first {
		return nil, err
	}
	s.wakeNostr()
	return map[string]any{"nostr_event_id": issued.Receipt.ID, "claim_qr": issued.ClaimURL}, nil
}

// IssueMissingReceipts signs the receipts of sales captured while the signer was down, or by a
// process that stopped before signing.
func (s *Service) IssueMissingReceipts(ctx context.Context) (int, error) {
	if s.receipts == nil {
		return 0, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT tenant_id::text, id, receipt_input FROM payment_intents WHERE receipt_input IS NOT NULL AND captured_at < $1 ORDER BY captured_at LIMIT 500`,
		s.cfg.Now().Add(-time.Minute))
	if err != nil {
		return 0, err
	}
	type missing struct {
		tenant, id string
		input      []byte
	}
	todo, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (missing, error) {
		var x missing
		return x, r.Scan(&x.tenant, &x.id, &x.input)
	})
	if err != nil {
		return 0, err
	}
	n := 0
	var failed error
	for _, x := range todo {
		err := func() error {
			var in receiptInput
			if err := json.Unmarshal(x.input, &in); err != nil {
				return err
			}
			pi, err := s.GetIntent(ctx, x.tenant, x.id)
			if err != nil {
				return err
			}
			m, err := s.GetMerchant(ctx, x.tenant, pi.MerchantID)
			if err != nil {
				return err
			}
			_, err = s.signReceipt(ctx, x.tenant, pi, m, in)
			return err
		}()
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("payment %s: %w", x.id, err))
			continue
		}
		n++
	}
	return n, failed
}
