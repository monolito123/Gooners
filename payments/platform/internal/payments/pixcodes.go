package payments

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/text/unicode/norm"

	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/pricing"
	"github.com/monolito123/Gooners/payments/platform/pkg/apipix"
	"github.com/monolito123/Gooners/payments/platform/pkg/brcode"
)

// A static Pix code is made without the bank: by a shop's phone that has no connection, or once, to
// stand on its counter. It names the platform's key and carries a txid the platform can place: the
// shop's code (merchants.pix_code) alone, which any number of customers pay, or followed by
// characters of its own when the code was made for one sale.
//
// Nothing stops anybody from making another code with the same txid. So every Pix to a shop's code
// is a sale of that shop, whatever its amount, and the platform sends none back by itself: a
// customer could pay one centavo with a code of their own, show the receipt of a full payment, and
// have it returned as the second Pix for one sale. The phone compares what came with what it asked
// for, and only the shop gives money back.
//
// A Pix that is no shop's (a transfer to the key itself, a code somebody made up) is booked in the
// platform's own books, where it waits until operations say whose it is.

// pixCodeLen is the length of merchants.pix_code (migration 0044). The txid of a static code has 25
// characters at most, which leaves 13 to a code made for one sale.
const pixCodeLen = 12

// PixCode is what a shop's phone needs to make static codes without a connection, and the code for
// its counter.
type PixCode struct {
	Object     string `json:"object"`
	MerchantID string `json:"merchant_id"`
	// Key, Description, MerchantName and MerchantCity go into each code as they are here.
	Key          string `json:"key"`
	Description  string `json:"description"`
	MerchantName string `json:"merchant_name"`
	MerchantCity string `json:"merchant_city"`
	TxIDPrefix   string `json:"txid_prefix"`
	// MaxAmount is the most one payment may be: more waits for operations.
	MaxAmount int64 `json:"max_amount"`
	// BRCode is the code for the counter: the customer types the amount.
	BRCode string `json:"br_code"`
}

// PixCode returns what a shop's static codes are made of.
func (s *Service) PixCode(ctx context.Context, tenantID, merchantID string) (*PixCode, error) {
	if s.pix == nil {
		return nil, fmt.Errorf("%w: Pix PSP", ErrDisabled)
	}
	m, err := s.GetMerchant(ctx, tenantID, merchantID)
	if err != nil {
		return nil, err
	}
	if err := requireActive(m); err != nil {
		return nil, err
	}
	out := &PixCode{Object: "pix_code", MerchantID: m.ID, Key: s.cfg.PixKey, MerchantName: cmp.Or(plain(m.TradeName, 25), "LOJA"), MerchantCity: cmp.Or(plain(m.City, 15), "BRASIL"),
		MaxAmount: s.cfg.MaxPaymentAmount}
	// The payer's bank shows the name the key is registered to, the platform's. The description is
	// what tells the payer which shop it is; it shares 99 characters with the key.
	out.Description = plain(m.TradeName, 99-len("0014"+brcode.GUI)-len("0100"+s.cfg.PixKey)-len("0200"))
	if err := s.pool.QueryRow(ctx, `SELECT pix_code FROM merchants WHERE tenant_id = $1 AND id = $2`, tenantID, merchantID).Scan(&out.TxIDPrefix); err != nil {
		return nil, err
	}
	out.BRCode, err = brcode.Encode(brcode.Payload{Key: out.Key, Description: out.Description, MerchantName: out.MerchantName, MerchantCity: out.MerchantCity, TxID: out.TxIDPrefix})
	return out, err
}

// plain is s in the characters every bank's app reads in a code: no accents, n at most.
func plain(s string, n int) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(s) {
		if r >= ' ' && r <= '~' && b.Len() < n {
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

// ---------------------------------------------------------------- what arrives

// placePix books a Pix that paid no charge: as a sale of the shop whose static code it paid, or in
// the platform's own books. Safe to call repeatedly.
func (s *Service) placePix(ctx context.Context, p *apipix.Pix) error {
	amount, err := apipix.ParseValor(p.Valor)
	if err != nil {
		return err
	}
	pi, err := s.paidWith(ctx, p.EndToEndID)
	if errors.Is(err, ErrNotFound) {
		pi, err = s.newPix(ctx, p, amount)
	}
	if err != nil {
		return err
	}
	if pi != nil {
		return s.applyDevolucoes(ctx, pi, p)
	}
	return s.heldReturns(ctx, p)
}

// paidWith is the payment one Pix paid.
func (s *Service) paidWith(ctx context.Context, e2e string) (*Intent, error) {
	return scanIntent(s.pool.QueryRow(ctx, `SELECT `+intentCols+` FROM payment_intents WHERE pix_e2e = $1`, e2e))
}

// newPix books a Pix seen for the first time. It answers no payment when the Pix is held, now or
// since before.
func (s *Service) newPix(ctx context.Context, p *apipix.Pix, amount int64) (*Intent, error) {
	var held bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM unidentified_pix WHERE end_to_end_id = $1)`, p.EndToEndID).Scan(&held); err != nil || held {
		return nil, err
	}
	tenantID, merchantID, why, err := s.shopOfCode(ctx, p.TxID, amount)
	if err != nil {
		return nil, err
	}
	paid := codePix{e2e: p.EndToEndID, txid: strings.ToUpper(p.TxID), amount: amount, at: s.cfg.Now()}
	if at, err := time.Parse(time.RFC3339, p.Horario); err == nil {
		paid.at = at
	}
	if why == "" {
		return s.creditPix(ctx, tenantID, merchantID, paid, nil, nil)
	}
	if p.InfoPagador != "" {
		why += fmt.Sprintf("; the payer wrote %q", truncate(p.InfoPagador, 140))
	}
	return nil, s.holdPix(ctx, paid, why)
}

// shopOfCode finds the shop a static code's txid names, or says why nobody can be credited.
func (s *Service) shopOfCode(ctx context.Context, txid string, amount int64) (tenantID, merchantID, why string, err error) {
	if txid == "" {
		return "", "", "it carries no txid: a transfer to the platform's account, not the payment of a code", nil
	}
	var status string
	err = s.pool.QueryRow(ctx, `SELECT tenant_id::text, id, status FROM merchants WHERE pix_code = left(upper($1), $2)`, txid, pixCodeLen).Scan(&tenantID, &merchantID, &status)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", "", fmt.Sprintf("its txid %q is no payment's and no shop's", truncate(txid, 35)), nil
	case err != nil:
		return "", "", "", err
	case status != MerchantActive && status != MerchantRestricted: // a restricted shop keeps its balance; it cannot pay it out
		return "", "", fmt.Sprintf("it paid the static code of %s, which is %s", merchantID, status), nil
	case amount > s.cfg.MaxPaymentAmount:
		return "", "", fmt.Sprintf("it paid the static code of %s more than the %s one payment may be", merchantID, reais(s.cfg.MaxPaymentAmount)), nil
	}
	return tenantID, merchantID, "", nil
}

// A codePix is a Pix that becomes a sale without a charge.
type codePix struct {
	e2e, txid string
	amount    int64
	at        time.Time
}

// creditPix books a Pix as a new sale of a merchant. When operations placed it, before takes its
// money out of the platform's own books and also writes down their decision.
func (s *Service) creditPix(ctx context.Context, tenantID, merchantID string, p codePix, before []ledger.Journal, also func(ctx context.Context, tx pgx.Tx, sale string) error) (*Intent, error) {
	m, err := s.GetMerchant(ctx, tenantID, merchantID)
	if err != nil {
		return nil, err
	}
	id, fee := ids.FromSeedAt("pi", p.at, []byte("pix:"+p.e2e)), pricing.PixFee(m.Plan, p.amount)
	receipt := receiptInput{Method: map[string]any{"type": "pix", "end_to_end_id": p.e2e}, At: s.cfg.Now()}
	posted, err := s.postAfter(ctx, before, tenantID, "pix:"+p.e2e, "pix_received", id, pixReceived(m.ID, p.amount, fee), func(ctx context.Context, tx pgx.Tx) error {
		// Only operations place a Pix that waits for them. holdPix looks for a sale in the same way,
		// and both transactions are serializable: no Pix is credited and held at once. The sale keeps
		// the txid when it is this shop's: its phone looks for the sale by it.
		tag, err := tx.Exec(ctx, `INSERT INTO payment_intents (id, tenant_id, merchant_id, status, amount, amount_captured, currency, channel, capture_method, pix_code_txid, pix_e2e, fee, settlement_mode, captured_at, receipt_input)
			SELECT $1, $2, m.id, $4, $5, $5, $6, 'pix', 'automatic', CASE WHEN m.pix_code = left($7, $13) THEN $7 END, $8::text, $9, 'instant', $10, $11
			FROM merchants m WHERE m.id = $3 AND ($12 OR NOT EXISTS (SELECT 1 FROM unidentified_pix WHERE end_to_end_id = $8::text))`,
			id, tenantID, m.ID, StatusCaptured, p.amount, s.cfg.Currency, p.txid, p.e2e, fee, receipt.At, s.receiptJSON(receipt), also != nil, pixCodeLen)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: pix %s waits for operations", ErrConflict, p.e2e)
		}
		if also != nil {
			if err := also(ctx, tx, id); err != nil {
				return err
			}
		}
		return s.tell(ctx, tx, tenantID, m.ID, eventCaptured, capturedEvent(&Intent{ID: id, MerchantID: m.ID, Currency: s.cfg.Currency}, p.amount), "Pix de "+reais(p.amount)+" recebido.")
	})
	if err != nil {
		return nil, err
	}
	pi, err := s.paidWith(ctx, p.e2e)
	if err == nil && posted {
		mPixReceived.Inc()
		s.issueReceipt(ctx, tenantID, pi, m, receipt)
	}
	return pi, err
}

// ---------------------------------------------------------------- Pix that wait for operations

// kindUnidentified is the exception a held Pix raises, for the platform tenant.
const kindUnidentified = "unidentified_pix"

// holdPix books a Pix nobody can be credited with in the platform's own books, and raises it.
func (s *Service) holdPix(ctx context.Context, p codePix, why string) error {
	if err := s.ledger.BootstrapTenant(ctx, PlatformTenant, s.cfg.Currency); err != nil {
		return err
	}
	ps := []ledger.Posting{{Account: ledger.AccSettlementBank, Direction: ledger.Debit, Amount: p.amount}, {Account: ledger.AccReconSuspense, Direction: ledger.Credit, Amount: p.amount}}
	posted, err := s.postAlso(ctx, PlatformTenant, "pix:"+p.e2e, "pix_unidentified", p.e2e, ps, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO unidentified_pix (end_to_end_id, txid, amount, paid_at) SELECT $1::text, $2, $3, $4
			WHERE NOT EXISTS (SELECT 1 FROM payment_intents WHERE pix_e2e = $1::text)`, p.e2e, p.txid, p.amount, p.at)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: pix %s is a sale", ErrConflict, p.e2e)
		}
		return s.raisePix(ctx, tx, PlatformTenant, p.e2e, ReconItem{Kind: kindUnidentified, Reference: p.e2e, Actual: i64(p.amount), Detail: why})
	})
	if posted {
		s.log.Warn("a Pix waits for operations", "e2e", p.e2e, "txid", p.txid, "amount", p.amount, "why", why)
	}
	return err
}

// leaveSuspense takes money of a held Pix out of the platform's own books.
func leaveSuspense(n int64) []ledger.Posting {
	return []ledger.Posting{{Account: ledger.AccReconSuspense, Direction: ledger.Debit, Amount: n}, {Account: ledger.AccSettlementBank, Direction: ledger.Credit, Amount: n}}
}

// heldReturns books what went back of a Pix that waited for operations: by the return they asked
// for, from the PSP's own screens, or by the payer's bank (MED).
func (s *Service) heldReturns(ctx context.Context, p *apipix.Pix) error {
	for _, d := range p.Devolucoes {
		var id string
		err := s.pool.QueryRow(ctx, `SELECT id FROM pix_returns WHERE end_to_end_id = $1 AND devolucao_id = $2`, p.EndToEndID, d.ID).Scan(&id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			r, err := s.pixReturn(ctx, id)
			if err == nil && r.status == "pending" {
				err = s.runPixReturn(ctx, r)
			}
			if err != nil {
				return err
			}
			continue
		}
		if d.Status != apipix.DevolucaoDevolvido {
			continue
		}
		n, err := apipix.ParseValor(d.Valor)
		if err != nil {
			return err
		}
		if _, err := s.postAlso(ctx, PlatformTenant, unmatchedReturnKey(p.EndToEndID, d.ID), "pix_unmatched_return", p.EndToEndID, leaveSuspense(n), func(ctx context.Context, tx pgx.Tx) error {
			var gone bool
			err := tx.QueryRow(ctx, `UPDATE unidentified_pix SET returned = returned + $2, outcome = CASE WHEN returned + $2 = amount THEN 'returned' END, decided_at = CASE WHEN returned + $2 = amount THEN now() END
				WHERE end_to_end_id = $1 AND outcome IS NULL RETURNING outcome IS NOT NULL`, p.EndToEndID, n).Scan(&gone)
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotHeld
			}
			if err != nil || !gone {
				return err
			}
			return endUnapplied(ctx, tx, kindUnidentified, p.EndToEndID, "pix."+DepositReturned, "it went back to its payer as devolução "+d.ID, "system",
				map[string]any{"amount": n, "devolucao_id": d.ID, "natureza": d.Natureza})
		}); err != nil && !errors.Is(err, errNotHeld) {
			return err
		}
	}
	return nil
}

// errNotHeld is a return that takes nothing out of suspense: of the platform's own money, or while
// the PSP has yet to answer about the return operations asked for. It will refuse that one, as less
// is left of the Pix; the Pix waits for operations again, and this return is booked.
var errNotHeld = errors.New("the Pix does not wait for operations")

// returnedBefore are the IDs of the devoluções that took back a part of a payment's Pix while it
// waited for operations, before it was the payment's.
func (s *Service) returnedBefore(ctx context.Context, pi *Intent, p *apipix.Pix) (map[string]bool, error) {
	if pi.txid != "" || len(p.Devolucoes) == 0 { // the Pix of a charge never waits
		return nil, nil
	}
	prefix := unmatchedReturnKey(p.EndToEndID, "")
	keys := make([]string, len(p.Devolucoes))
	for i, d := range p.Devolucoes {
		keys[i] = prefix + d.ID
	}
	rows, err := s.pool.Query(ctx, `SELECT idempotency_key FROM journals WHERE tenant_id = $1 AND idempotency_key = ANY($2)`, PlatformTenant, keys)
	if err != nil {
		return nil, err
	}
	booked, err := pgx.CollectRows(rows, pgx.RowTo[string])
	out := map[string]bool{}
	for _, key := range booked {
		out[strings.TrimPrefix(key, prefix)] = true
	}
	return out, err
}

// PixOwn is what operations say of a held Pix that is the platform's own money: a transfer between
// its accounts, for example to have reais for payouts.
const PixOwn = "own"

// DecidePix ends a held Pix. Returned: the PSP is asked to pay it back. Credited: it becomes a sale
// of a merchant. Own: nobody is owed anything.
func (s *Service) DecidePix(ctx context.Context, e2e, as, merchantID, note, actor string) error {
	if as != DepositReturned && as != DepositCredited && as != PixOwn {
		return invalid("a Pix is returned, credited or own")
	}
	if note == "" {
		return invalid("a note saying why is required")
	}
	var left int64
	var txid string
	var paidAt time.Time
	var outcome *string
	err := s.pool.QueryRow(ctx, `SELECT amount - returned, txid, paid_at, outcome FROM unidentified_pix WHERE end_to_end_id = $1`, e2e).Scan(&left, &txid, &paidAt, &outcome)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return err
	case outcome != nil:
		return fmt.Errorf("%w: it was decided before: %s", ErrConflict, *outcome)
	}
	// end closes the case. What is left was read outside of this transaction, so it is compared again.
	end := func(ctx context.Context, tx pgx.Tx, sale string) error {
		tag, err := tx.Exec(ctx, `UPDATE unidentified_pix SET outcome = $2, payment_intent_id = NULLIF($4, ''), decided_at = now() WHERE end_to_end_id = $1 AND outcome IS NULL AND amount - returned = $3`,
			e2e, as, left, sale)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: it was decided meanwhile", ErrConflict)
		}
		return endUnapplied(ctx, tx, kindUnidentified, e2e, "pix."+as, as+": "+note, actor, map[string]any{"amount": left, "merchant": merchantID, "payment_intent": sale, "note": note})
	}
	if as == DepositCredited {
		tenantID, err := s.recipient(ctx, merchantID)
		if err != nil {
			return err
		}
		out := ledger.NewJournal(PlatformTenant, ids.New("jr"), "pix-placed:"+e2e, "pix_placed", e2e, leaveSuspense(left))
		out.EffectiveDate = s.cfg.Now()
		_, err = s.creditPix(ctx, tenantID, merchantID, codePix{e2e: e2e, txid: txid, amount: left, at: paidAt}, []ledger.Journal{out}, end)
		return err
	}
	merchantID = ""
	if as == PixOwn {
		_, err := s.postAlso(ctx, PlatformTenant, "pix-placed:"+e2e, "pix_placed", e2e, leaveSuspense(left), func(ctx context.Context, tx pgx.Tx) error { return end(ctx, tx, "") })
		return err
	}
	return s.returnHeldPix(ctx, e2e, left, end)
}

// returnHeldPix asks the PSP to pay a held Pix back, as returnPix does for one that came too late.
func (s *Service) returnHeldPix(ctx context.Context, e2e string, left int64, end func(context.Context, pgx.Tx, string) error) error {
	// A return that failed keeps its ID at the PSP, so another attempt needs its own.
	var failed int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM pix_returns WHERE end_to_end_id = $1`, e2e).Scan(&failed); err != nil {
		return err
	}
	seed := e2e
	if failed > 0 {
		seed = fmt.Sprintf("%s:%d", e2e, failed)
	}
	id := ids.FromSeed("pxr", []byte(seed))
	ps := append(leaveSuspense(left), ledger.Posting{Account: ledger.AccSafeguardingReserve, Direction: ledger.Debit, Amount: left}, ledger.Posting{Account: ledger.AccPixInTransit, Direction: ledger.Credit, Amount: left})
	posted, err := s.postAlso(ctx, PlatformTenant, "pix-return:"+id, "pix_unexpected", id, ps, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO pix_returns (id, tenant_id, end_to_end_id, devolucao_id, amount, cause) VALUES ($1, $2, $3, $4, $5, 'unidentified')`,
			id, PlatformTenant, e2e, strings.ToLower(id[4:]), left); err != nil {
			return err
		}
		return end(ctx, tx, "")
	})
	if err != nil || !posted || s.pix == nil { // an operator's command does not hold the PSP's keys
		return err // ResumePixReturns, in the running platform, goes on with it
	}
	mPixReturned.Inc("unidentified")
	r, err := s.pixReturn(ctx, id)
	if err != nil {
		return err
	}
	if err := s.runPixReturn(ctx, r); err != nil {
		s.log.Error("return a Pix", "e2e", e2e, "err", err) // ResumePixReturns goes on with it
	}
	return nil
}
