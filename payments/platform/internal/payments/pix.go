package payments

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/pricing"
	"github.com/monolito123/Gooners/payments/platform/internal/webhooks"
	"github.com/monolito123/Gooners/payments/platform/pkg/apipix"
)

// A Pix charge can be paid from the moment its QR code exists until the PSP stops taking it, and
// only the PSP knows whether somebody did. So a charge ends there before it ends here: one that is
// canceled or that nobody paid in time is taken back from the PSP, which either removes it or
// answers that it was paid. When the PSP does not answer, the merchant's decision stands,
// CloseCharges goes on asking, and a Pix that arrives after all goes back to its payer.

const (
	// pspPatience is how long a merchant who cancels waits for the PSP.
	pspPatience = 5 * time.Second
	// A notification is due this soon after its Pix, and a PSP lists a Pix this late at most:
	// the job that looks for lost ones leaves out the first and reads the second again.
	pixNoticeTime = 15 * time.Second
	pixListDelay  = 5 * time.Minute
	// After the platform was down it catches up in steps, this far back.
	pixListStep = 10 * time.Minute
	pixLookBack = pixReconDays * 24 * time.Hour
	// pixReconDays are the days that are reconciled when they were not on their own morning.
	pixReconDays = 7
	// returnsLookBack is how old a Pix may be whose returns are looked for every day. Under the MED
	// a payer has 80 days to complain, and the banks up to 11 more (Banco Central, Guia MED 4.4).
	returnsLookBack = 100 // days
)

// ErrAlreadyPaid is a cancellation that came after the customer had paid.
var ErrAlreadyPaid = fmt.Errorf("%w: the customer had already paid; refund the payment", ErrConflict)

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
	valor := apipix.FormatValor(pi.Amount)
	cob, err := s.pix.CreateCob(ctx, txid, apipix.CobRequest{
		Calendario: apipix.Calendario{Expiracao: int(s.cfg.PixExpiry.Seconds())}, Valor: apipix.Valor{Original: valor},
		Chave: s.cfg.PixKey, SolicitacaoPagador: truncate(m.TradeName+" "+pi.Description, 140),
		InfoAdicionais: []apipix.InfoAdicional{{Nome: "pedido", Valor: pi.ID}},
	})
	if apipix.IsRefused(err) {
		// An earlier attempt whose answer was lost may have made it, and nobody saw its QR code yet.
		if made, gerr := s.pix.GetCob(ctx, txid); gerr == nil && made.Status == apipix.CobAtiva && made.Valor.Original == valor {
			cob, err = made, nil
		}
	}
	if err != nil {
		_ = s.claim(ctx, tenantID, id, StatusRequiresPaymentMethod, StatusProcessing)
		return nil, err
	}
	expires := cob.Expires()
	if expires.IsZero() {
		expires = s.cfg.Now().Add(s.cfg.PixExpiry)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE payment_intents SET status = $3, pix_txid = $4, pix_copia_e_cola = $5, pix_expires_at = $6, pix_open = true, updated_at = now() WHERE tenant_id = $1 AND id = $2`,
		tenantID, id, StatusRequiresAction, txid, cob.PixCopiaECola, expires); err != nil {
		return nil, err
	}
	s.notify(ctx, tenantID, "payment_intent.requires_action", map[string]any{"id": id, "next_action": "pix_qr"})
	return s.GetIntent(ctx, tenantID, id)
}

// ---------------------------------------------------------------- what arrives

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
		return s.placePix(ctx, p) // it paid a static code, or nothing the platform knows
	}
	if err != nil {
		return err // the PSP sends it again
	}
	pi, err := s.GetIntent(ctx, tenantID, id)
	if err != nil {
		return err
	}
	if pi.Status == StatusRequiresAction {
		if err := s.receivePix(ctx, pi, p); err != nil && !errors.Is(err, ErrConflict) { // a conflict: canceled, or paid, meanwhile
			return err
		}
		if pi, err = s.GetIntent(ctx, tenantID, id); err != nil {
			return err
		}
	}
	switch {
	case pi.Status == StatusRequiresAction:
		return fmt.Errorf("%w: pix %s was not booked", ErrConflict, p.EndToEndID)
	case pi.e2e != p.EndToEndID:
		return s.returnPix(ctx, pi, p)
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
		tag, err := tx.Exec(ctx, `UPDATE payment_intents SET status = $3, amount_captured = $4, pix_e2e = $5, pix_open = false, fee = $7, settlement_mode = 'instant', captured_at = $8,
				receipt_input = $9, updated_at = now()
			WHERE tenant_id = $1 AND id = $2 AND status = $6`,
			tenantID, pi.ID, StatusCaptured, amount, p.EndToEndID, StatusRequiresAction, fee, receipt.At, s.receiptJSON(receipt))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: the payment changed meanwhile", ErrConflict)
		}
		if pi.PaymentLinkID == "" {
			return s.tell(ctx, tx, tenantID, pi.MerchantID, eventCaptured, capturedEvent(pi, amount), "Pix de "+reais(amount)+" recebido.")
		}
		// Nobody at the shop is looking at a screen when a customer pays a link.
		if err := webhooks.Enqueue(ctx, tx, tenantID, eventCaptured, capturedEvent(pi, amount)); err != nil {
			return err
		}
		return s.tell(ctx, tx, tenantID, pi.MerchantID, eventLinkPaid, map[string]any{"id": pi.PaymentLinkID, "object": "payment_link", "merchant_id": pi.MerchantID,
			"payment_intent_id": pi.ID, "amount": amount, "currency": pi.Currency}, "Link pago: "+pi.Description+", "+reais(amount)+" por Pix.")
	})
	if err != nil || !posted {
		return err
	}
	mPixReceived.Inc()
	pi.e2e, pi.AmountCaptured = p.EndToEndID, amount
	s.issueReceipt(ctx, tenantID, pi, m, receipt)
	return nil
}

// applyDevolucoes settles Pix refunds whose final status arrived with the webhook, and
// applies returns the payer's PSP made under the MED.
func (s *Service) applyDevolucoes(ctx context.Context, pi *Intent, p *apipix.Pix) error {
	before, err := s.returnedBefore(ctx, pi, p)
	if err != nil {
		return err
	}
	for _, d := range p.Devolucoes {
		if before[d.ID] || d.Status != apipix.DevolucaoDevolvido && d.Status != apipix.DevolucaoNaoRealizado {
			continue
		}
		if isMED(d) {
			if d.Status == apipix.DevolucaoDevolvido {
				if err := s.applyMED(ctx, pi, p.EndToEndID, d); err != nil {
					return err
				}
			}
			continue
		}
		r, err := s.refundBy(ctx, `tenant_id = $1 AND payment_intent_id = $2 AND devolucao_id = $3`, pi.tenantID, pi.ID, d.ID)
		if errors.Is(err, ErrNotFound) {
			s.log.Warn("a devolução nobody asked for here", "payment_intent", pi.ID, "e2e", p.EndToEndID, "devolucao", d.ID, "status", d.Status)
			continue // FindLostReturns raises it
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

func isMED(d apipix.Devolucao) bool {
	return d.Natureza == apipix.NaturezaMEDFraude || d.Natureza == apipix.NaturezaMEDOperacional
}

func medKey(e2e, devolucaoID string) string { return "med:" + e2e + ":" + devolucaoID }

// applyMED debits the merchant for a Pix the payer's PSP returned under the Mecanismo
// Especial de Devolução. The money already left the platform's account, so whatever the
// merchant's balance cannot cover is booked as owed (and recovered by RecoverShortfalls).
func (s *Service) applyMED(ctx context.Context, pi *Intent, e2e string, d apipix.Devolucao) error {
	amount, err := apipix.ParseValor(d.Valor)
	if err != nil {
		return err
	}
	key := medKey(e2e, d.ID)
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
			return s.tell(ctx, tx, pi.tenantID, pi.MerchantID, "payment_intent.med_returned", map[string]any{"id": pi.ID, "object": "payment_intent", "amount": amount, "natureza": d.Natureza, "devolucao_id": d.ID},
				"o banco do cliente pediu de volta um Pix de "+reais(amount)+" (MED), e o valor saiu do seu saldo.")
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

// FindLostPix reads the Pix the PSP received since it was last read, and books those whose
// notification never came: somebody at a counter is waiting for each of them.
func (s *Service) FindLostPix(ctx context.Context, now time.Time) (int, error) {
	if s.pix == nil {
		return 0, nil
	}
	from, to := now.Add(-time.Hour), now.Add(-pixNoticeTime)
	if err := s.pool.QueryRow(ctx, `SELECT read_to FROM pix_cursor`).Scan(&from); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	if oldest := now.Add(-pixLookBack); from.Before(oldest) {
		from = oldest
	}
	n := 0
	for from = from.Add(-pixListDelay); from.Before(to) && ctx.Err() == nil; {
		end := from.Add(pixListStep)
		if end.After(to) {
			end = to
		}
		found, err := s.bookLostPix(ctx, from, end)
		n += found
		if err == nil {
			_, err = s.pool.Exec(ctx, `INSERT INTO pix_cursor (read_to) VALUES ($1) ON CONFLICT (one) DO UPDATE SET read_to = EXCLUDED.read_to`, end)
		}
		if err != nil {
			return n, err
		}
		from = end
	}
	return n, nil
}

// bookLostPix books what the PSP received from from to end and the platform does not know of.
func (s *Service) bookLostPix(ctx context.Context, from, end time.Time) (int, error) {
	list, err := s.pix.ListPix(ctx, from, end)
	if err != nil {
		return 0, err
	}
	// Of two Pix for one payment the first is the sale, and the second goes back.
	slices.SortStableFunc(list, func(a, b apipix.Pix) int { return strings.Compare(a.Horario, b.Horario) })
	e2es := make([]string, len(list))
	for i, p := range list {
		e2es[i] = p.EndToEndID
	}
	// Those that were neither credited nor sent back, and do not wait for operations.
	rows, err := s.pool.Query(ctx, `SELECT x.e2e FROM unnest($1::text[]) WITH ORDINALITY AS x (e2e, n)
		WHERE NOT EXISTS (SELECT 1 FROM payment_intents p WHERE p.pix_e2e = x.e2e) AND NOT EXISTS (SELECT 1 FROM pix_returns r WHERE r.end_to_end_id = x.e2e)
			AND NOT EXISTS (SELECT 1 FROM unidentified_pix u WHERE u.end_to_end_id = x.e2e) ORDER BY x.n`, e2es)
	if err != nil {
		return 0, err
	}
	lost, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e2e := range lost {
		if err := s.OnPix(ctx, apipix.Pix{EndToEndID: e2e}); err != nil {
			s.log.Error("book a Pix without its notification", "e2e", e2e, "err", err) // read again for some minutes, then by the daily reconciliation
			continue
		}
		n++
		mPixFound.Inc()
		s.log.Warn("a Pix without its notification was found in the PSP's list", "e2e", e2e)
	}
	return n, nil
}

// FindLostReturns looks for the returns of older Pix whose notification never came: a payer's
// bank takes a Pix back long after the reconciliation of its day. A return neither the platform
// nor a payer's bank asked for was made in the PSP's own screens: no merchant was charged for
// it, so its cash goes to suspense and operations are told. It reports how many it booked.
func (s *Service) FindLostReturns(ctx context.Context, now time.Time) (int, error) {
	if s.pix == nil {
		return 0, nil
	}
	var all []returnedPix
	for from := now.AddDate(0, 0, -returnsLookBack); from.Before(now); from = from.AddDate(0, 0, 1) { // a day at a time, as PSPs may limit the period
		end := from.AddDate(0, 0, 1)
		if end.After(now) {
			end = now
		}
		list, err := s.pix.ListReturned(ctx, from, end)
		if apipix.IsRefused(err) && end.Before(now) {
			s.log.Warn("the PSP does not list the Pix of this day", "from", from, "err", err) // it may not go back this far
			continue
		}
		if err != nil {
			return 0, err
		}
		for _, p := range list {
			for _, d := range p.Devolucoes {
				amount, err := apipix.ParseValor(d.Valor)
				if err != nil {
					return 0, err
				}
				if d.Status == apipix.DevolucaoDevolvido {
					all = append(all, returnedPix{txid: p.TxID, e2e: p.EndToEndID, devolucao: d.ID, amount: amount})
				}
			}
		}
	}
	open, err := s.unbookedReturns(ctx, all)
	if err != nil {
		return 0, err
	}
	seen := map[string]bool{}
	for _, r := range open {
		if seen[r.e2e] {
			continue
		}
		seen[r.e2e] = true
		if err := s.OnPix(ctx, apipix.Pix{EndToEndID: r.e2e}); err != nil {
			return 0, fmt.Errorf("pix %s: %w", r.e2e, err) // looked for again the next minute
		}
	}
	left, err := s.unbookedReturns(ctx, open)
	if err != nil {
		return 0, err
	}
	for _, r := range left {
		if r.paymentIntent == "" {
			continue // OnPix books what comes back of a Pix that waits for operations
		}
		if err := s.unmatchedReturn(ctx, r); err != nil {
			return 0, err
		}
	}
	return len(open), nil
}

// A returnedPix is a devolução the PSP paid, for a Pix of tenant's payment. A Pix that waits for
// operations has no payment.
type returnedPix struct {
	tenant, paymentIntent, txid, e2e, devolucao string
	amount                                      int64
}

func unmatchedReturnKey(e2e, devolucaoID string) string {
	return "pix-unmatched-return:" + e2e + ":" + devolucaoID
}

// unbookedReturns are those of the returns that belong to a payment, or to a Pix that waits for
// operations or for the return they asked for, and that no journal, refund or pix_returns row
// accounts for.
func (s *Service) unbookedReturns(ctx context.Context, rs []returnedPix) ([]returnedPix, error) {
	txids, e2es, ids, amounts := make([]string, len(rs)), make([]string, len(rs)), make([]string, len(rs)), make([]int64, len(rs))
	for i, r := range rs {
		txids[i], e2es[i], ids[i], amounts[i] = r.txid, r.e2e, r.devolucao, r.amount
	}
	rows, err := s.pool.Query(ctx, `WITH x AS (SELECT * FROM unnest($1::text[], $2::text[], $3::text[], $4::bigint[]) AS x (txid, e2e, id, amount)),
		ours AS (
			SELECT p.tenant_id, p.id AS payment, x.* FROM x JOIN payment_intents p ON p.pix_e2e = x.e2e OR p.pix_txid = x.txid
			UNION ALL SELECT $5::uuid, '', x.* FROM x JOIN unidentified_pix u ON u.end_to_end_id = x.e2e
				WHERE u.outcome IS NULL OR EXISTS (SELECT 1 FROM pix_returns r WHERE r.end_to_end_id = x.e2e AND r.devolucao_id = x.id))
		SELECT tenant_id::text, payment, txid, e2e, id, amount FROM ours x
		WHERE NOT EXISTS (SELECT 1 FROM journals j WHERE j.tenant_id IN (x.tenant_id, $5::uuid) AND j.idempotency_key IN ('med:' || x.e2e || ':' || x.id, 'pix-unmatched-return:' || x.e2e || ':' || x.id))
			AND NOT EXISTS (SELECT 1 FROM refunds r WHERE r.payment_intent_id = x.payment AND r.devolucao_id = x.id AND r.status <> 'pending')
			AND NOT EXISTS (SELECT 1 FROM pix_returns r WHERE r.end_to_end_id = x.e2e AND r.devolucao_id = x.id AND r.status <> 'pending')`, txids, e2es, ids, amounts, PlatformTenant)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (returnedPix, error) {
		var x returnedPix
		return x, r.Scan(&x.tenant, &x.paymentIntent, &x.txid, &x.e2e, &x.devolucao, &x.amount)
	})
}

// unmatchedReturn books a return the platform did not ask for and raises it, once.
func (s *Service) unmatchedReturn(ctx context.Context, r returnedPix) error {
	if err := s.suspenseAccount(ctx, r.tenant); err != nil {
		return err
	}
	ps := []ledger.Posting{{Account: ledger.AccReconSuspense, Direction: ledger.Debit, Amount: r.amount}, {Account: ledger.AccSettlementBank, Direction: ledger.Credit, Amount: r.amount}}
	_, err := s.postAlso(ctx, r.tenant, unmatchedReturnKey(r.e2e, r.devolucao), "pix_unmatched_return", r.paymentIntent, ps, func(ctx context.Context, tx pgx.Tx) error {
		return s.raisePix(ctx, tx, r.tenant, r.e2e, ReconItem{Kind: "unmatched_refund", Reference: r.paymentIntent, Actual: i64(r.amount),
			Detail: "the PSP returned Pix " + r.e2e + " to its payer as devolução " + r.devolucao + ", which nobody asked for here"})
	})
	return err
}

// raisePix raises an exception about one Pix, outside the daily reconciliation.
func (s *Service) raisePix(ctx context.Context, tx pgx.Tx, tenantID, e2e string, e ReconItem) error {
	day := businessDay(s.cfg.Now())
	return saveRun(ctx, tx, tenantID, &ReconRun{ID: ids.New("rec"), Kind: "pix_daily", Source: e2e, Date: day.Format("2006-01-02"),
		Summary: map[string]any{"end_to_end_id": e2e}, Exceptions: []ReconItem{e}}, day)
}

// ---------------------------------------------------------------- charges that end unpaid

// closeCharge makes sure at the PSP that nobody can pay a Pix charge any more. It reports true
// when somebody already had, and what they paid was booked.
func (s *Service) closeCharge(ctx context.Context, pi *Intent) (paid bool, err error) {
	cob, refusal := s.pix.RemoveCob(ctx, pi.txid)
	if err = refusal; apipix.IsRefused(refusal) { // paid, or removed before
		cob, err = s.pix.GetCob(ctx, pi.txid)
	}
	switch {
	case apipix.IsNotFound(err): // nobody can pay a charge the PSP does not know
	case err != nil:
		return false, err
	case cob.Status == apipix.CobConcluida:
		if len(cob.Pix) == 0 {
			return false, fmt.Errorf("charge %s is paid, and the PSP does not say by which Pix yet", pi.txid)
		}
		for _, p := range cob.Pix {
			if err := s.OnPix(ctx, p); err != nil {
				return false, err
			}
		}
		paid = true
	case cob.Status == apipix.CobAtiva && s.cfg.Now().Before(pi.pixExpiresAt.Add(time.Minute)): // the PSP's clock may be behind
		return false, fmt.Errorf("the PSP still takes payments for charge %s (%v)", pi.txid, refusal)
	}
	return paid, nil
}

// cancelUnpaid gives up a payment nobody paid.
func (s *Service) cancelUnpaid(ctx context.Context, pi *Intent, reason string) error {
	closed := false
	if pi.pixOpen && s.pix != nil {
		c, cancel := context.WithTimeout(ctx, pspPatience)
		paid, err := s.closeCharge(c, pi)
		cancel()
		if paid {
			return ErrAlreadyPaid
		}
		if closed = err == nil; !closed {
			s.log.Warn("the PSP did not end a canceled Pix charge yet", "payment_intent", pi.ID, "err", err) // CloseCharges goes on
		}
	}
	return s.endUnpaid(ctx, pi.tenantID, pi.ID, reason, closed, StatusRequiresPaymentMethod, StatusRequiresAction)
}

// endUnpaid cancels a payment that is in one of from, with the reason its merchant sees. closed
// says that the PSP takes no more payments for its Pix charge, if it has one.
func (s *Service) endUnpaid(ctx context.Context, tenantID, id, reason string, closed bool, from ...string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE payment_intents SET status = $3, cancellation_reason = NULLIF($4, ''), pix_open = pix_open AND NOT $6, updated_at = now()
			WHERE tenant_id = $1 AND id = $2 AND status = ANY($5)`, tenantID, id, StatusCanceled, reason, from, closed)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: the payment changed meanwhile", ErrConflict)
		}
		// Coins that still arrive for a canceled quote are late, like those for an expired one:
		// operations settles them with the customer (docs/09 §3.2).
		if _, err := tx.Exec(ctx, `UPDATE crypto_charges SET status = CASE WHEN status = 'pending' AND deposit_id IS NOT NULL THEN 'late' ELSE 'expired' END, updated_at = now()
			WHERE payment_intent_id = $1 AND status IN ('pending', 'confirming')`, id); err != nil {
			return err
		}
		return webhooks.Enqueue(ctx, tx, tenantID, "payment_intent.canceled", canceledEvent(id, reason))
	})
}

// canceledEvent is the payload of payment_intent.canceled.
func canceledEvent(id, reason string) map[string]any {
	ev := map[string]any{"id": id, "object": "payment_intent", "status": StatusCanceled}
	if reason != "" {
		ev["reason"] = reason
	}
	return ev
}

// CloseCharges ends the Pix charges nobody paid in time, and takes back from the PSP those
// that were canceled while it did not answer. It reports how many ended.
func (s *Service) CloseCharges(ctx context.Context, now time.Time) (int, error) {
	if s.pix == nil {
		return 0, nil
	}
	// In no order: charges the PSP keeps failing on must not hold up the others.
	rows, err := s.pool.Query(ctx, `SELECT tenant_id::text, id FROM payment_intents WHERE pix_open AND (status <> $1 OR pix_expires_at <= $2) ORDER BY random() LIMIT 500`, StatusRequiresAction, now)
	if err != nil {
		return 0, err
	}
	type charge struct{ tenant, id string }
	todo, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (charge, error) {
		var x charge
		return x, r.Scan(&x.tenant, &x.id)
	})
	if err != nil {
		return 0, err
	}
	n := 0
	var failed error
	for _, x := range todo {
		if ctx.Err() != nil {
			break // the PSP is slow or down: the next minute goes on
		}
		if err := s.closeDue(ctx, x.tenant, x.id); err != nil {
			failed = errors.Join(failed, fmt.Errorf("charge of %s: %w", x.id, err))
			continue
		}
		n++
	}
	return n, failed
}

func (s *Service) closeDue(ctx context.Context, tenantID, id string) error {
	pi, err := s.GetIntent(ctx, tenantID, id)
	if err != nil {
		return err
	}
	paid, err := s.closeCharge(ctx, pi)
	if err != nil {
		return err
	}
	if !paid && pi.Status == StatusRequiresAction {
		return s.endUnpaid(ctx, tenantID, id, "expired", true, StatusRequiresAction)
	}
	_, err = s.pool.Exec(ctx, `UPDATE payment_intents SET pix_open = false WHERE tenant_id = $1 AND id = $2`, tenantID, id)
	return err
}

// ---------------------------------------------------------------- Pix nobody was waiting for

// A pixReturn is a Pix on its way back to its payer. One that operations send back has no payment.
type pixReturn struct {
	id, tenant, paymentIntent, e2e, devolucaoID, status string
	amount                                              int64
}

// LatePayment is what a payment shows of a Pix that goes back to its payer.
type LatePayment struct {
	EndToEndID string `json:"end_to_end_id"`
	Amount     int64  `json:"amount"`
	Cause      string `json:"cause"`  // canceled, paid_twice
	Status     string `json:"status"` // pending, returned, failed
	ReceivedAt string `json:"received_at"`
}

func (s *Service) latePayments(ctx context.Context, pi *Intent) ([]LatePayment, error) {
	rows, err := s.pool.Query(ctx, `SELECT end_to_end_id, amount, cause, status, created_at FROM pix_returns WHERE payment_intent_id = $1 ORDER BY created_at, id`, pi.ID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (LatePayment, error) {
		var p LatePayment
		var at time.Time
		err := r.Scan(&p.EndToEndID, &p.Amount, &p.Cause, &p.Status, &at)
		p.ReceivedAt = at.UTC().Format(time.RFC3339)
		return p, err
	})
}

// returnPix gives back a Pix nobody was waiting for: its payment had been canceled, or was paid
// already. The merchant never holds the money. It is booked as on its way out, with the
// return's own record, and the PSP is asked to pay it back; ResumePixReturns goes on asking.
func (s *Service) returnPix(ctx context.Context, pi *Intent, p *apipix.Pix) error {
	amount, err := apipix.ParseValor(p.Valor)
	if err != nil {
		return err
	}
	id, cause := ids.FromSeed("pxr", []byte(p.EndToEndID)), "paid_twice"
	if pi.e2e == "" {
		cause = "canceled"
	}
	ps := []ledger.Posting{{Account: ledger.AccSafeguardingReserve, Direction: ledger.Debit, Amount: amount}, {Account: ledger.AccPixInTransit, Direction: ledger.Credit, Amount: amount}}
	posted, err := s.postAlso(ctx, pi.tenantID, "pix-return:"+p.EndToEndID, "pix_unexpected", id, ps, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO pix_returns (id, tenant_id, payment_intent_id, end_to_end_id, devolucao_id, amount, cause) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			id, pi.tenantID, pi.ID, p.EndToEndID, strings.ToLower(id[4:]), amount, cause); err != nil {
			return err
		}
		return webhooks.Enqueue(ctx, tx, pi.tenantID, "payment_intent.late_payment", map[string]any{"id": pi.ID, "object": "payment_intent", "amount": amount, "cause": cause, "end_to_end_id": p.EndToEndID})
	})
	if err != nil {
		return err
	}
	if posted {
		mPixReturned.Inc(cause)
		s.log.Warn("a Pix nobody was waiting for goes back to its payer", "payment_intent", pi.ID, "e2e", p.EndToEndID, "cause", cause, "amount", amount)
	}
	r, err := s.pixReturn(ctx, id)
	if err != nil || r.status != "pending" {
		return err
	}
	if err := s.runPixReturn(ctx, r); err != nil {
		s.log.Error("return a Pix", "e2e", p.EndToEndID, "err", err) // ResumePixReturns goes on with it
	}
	return nil
}

func (s *Service) pixReturn(ctx context.Context, id string) (*pixReturn, error) {
	r := &pixReturn{id: id}
	return r, s.pool.QueryRow(ctx, `SELECT tenant_id::text, COALESCE(payment_intent_id, ''), end_to_end_id, devolucao_id, status, amount FROM pix_returns WHERE id = $1`, id).
		Scan(&r.tenant, &r.paymentIntent, &r.e2e, &r.devolucaoID, &r.status, &r.amount)
}

// runPixReturn asks the PSP to pay a Pix back, or what became of it, and records the end.
func (s *Service) runPixReturn(ctx context.Context, r *pixReturn) error {
	d, err := s.devolver(ctx, r.e2e, r.devolucaoID, r.amount)
	switch {
	case err != nil:
		return err
	case d == nil:
		return s.failPixReturn(ctx, r, "psp_refused")
	case d.Status == apipix.DevolucaoNaoRealizado:
		return s.failPixReturn(ctx, r, "returned_by_payer_bank")
	case d.Status != apipix.DevolucaoDevolvido:
		return nil // the webhook or ResumePixReturns brings the end
	}
	return s.postThen(ctx, r.tenant, "pix-return-done:"+r.id, "pix_return_confirm", r.id, outflowConfirmed(r.amount), func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE pix_returns SET status = 'returned', updated_at = now() WHERE id = $1 AND status = 'pending'`, r.id)
		return err
	})
}

// failPixReturn keeps the money of a Pix that could not be paid back (its payer's account may be
// closed) in suspense, and raises it to operations: they give it to the merchant if the customer
// took the goods, or find another way back.
func (s *Service) failPixReturn(ctx context.Context, r *pixReturn, why string) error {
	if err := s.suspenseAccount(ctx, r.tenant); err != nil {
		return err
	}
	ps := append(outflowConfirmed(r.amount), ledger.Posting{Account: ledger.AccSettlementBank, Direction: ledger.Debit, Amount: r.amount},
		ledger.Posting{Account: ledger.AccReconSuspense, Direction: ledger.Credit, Amount: r.amount})
	return s.postThen(ctx, r.tenant, "pix-return-failed:"+r.id, "pix_return_failed", r.id, ps, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE pix_returns SET status = 'failed', failure_reason = $2, updated_at = now() WHERE id = $1 AND status = 'pending'`, r.id, why)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if r.paymentIntent == "" { // operations wanted it returned, and now decide again
			if _, err := tx.Exec(ctx, `UPDATE unidentified_pix SET outcome = NULL, decided_at = NULL WHERE end_to_end_id = $1`, r.e2e); err != nil {
				return err
			}
			return s.raisePix(ctx, tx, r.tenant, r.e2e, ReconItem{Kind: kindUnidentified, Reference: r.e2e, Actual: i64(r.amount), Detail: "it could not be returned to its payer (" + why + ")"})
		}
		return s.raisePix(ctx, tx, r.tenant, r.e2e, ReconItem{Kind: "pix_not_returned", Reference: r.paymentIntent, Actual: i64(r.amount),
			Detail: "Pix " + r.e2e + " arrived for a payment that was canceled or paid already, and could not be returned (" + why + ")"})
	})
}

// ResumePixReturns goes on with the returns the PSP has not ended. It reports how many ended.
func (s *Service) ResumePixReturns(ctx context.Context) (int, error) {
	if s.pix == nil {
		return 0, nil
	}
	rows, err := s.pool.Query(ctx, `UPDATE pix_returns SET updated_at = now() WHERE id IN (SELECT id FROM pix_returns WHERE status = 'pending' AND updated_at < now() - interval '1 minute' ORDER BY updated_at LIMIT 200)
		RETURNING id`)
	if err != nil {
		return 0, err
	}
	todo, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	n := 0
	var failed error
	for _, id := range todo {
		if ctx.Err() != nil {
			break
		}
		r, err := s.pixReturn(ctx, id)
		if err == nil && r.status == "pending" {
			err = s.runPixReturn(ctx, r)
		}
		if err == nil {
			r, err = s.pixReturn(ctx, id)
		}
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("pix return %s: %w", id, err))
			continue
		}
		if r.status != "pending" {
			n++
		}
	}
	return n, failed
}

// devolver asks the PSP for a devolução, or what became of one it was asked for before. It
// answers nil when the PSP refused it: nothing was returned and nothing will be.
func (s *Service) devolver(ctx context.Context, e2e, id string, amount int64) (*apipix.Devolucao, error) {
	if s.pix == nil {
		return nil, fmt.Errorf("%w: Pix PSP", ErrDisabled)
	}
	// The PSP may have the devolução from an attempt whose answer was lost: ask first.
	d, err := s.pix.GetDevolucao(ctx, e2e, id)
	if apipix.IsNotFound(err) {
		d, err = s.pix.Devolver(ctx, e2e, id, apipix.DevolucaoRequest{Valor: apipix.FormatValor(amount), Natureza: apipix.NaturezaOriginal})
		if apipix.IsRefused(err) {
			// A repeat of a request that did get through can be refused as a duplicate: it counts
			// as refused only when the PSP says it has no such devolução.
			refusal := err
			if d, err = s.pix.GetDevolucao(ctx, e2e, id); apipix.IsNotFound(err) {
				s.log.Warn("the PSP refused a devolução", "e2e", e2e, "devolucao", id, "err", refusal)
				return nil, nil
			}
		}
	}
	return d, err
}
