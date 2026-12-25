package payments

import (
	"cmp"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
)

// Dispute statuses (docs/01 §7.1). Pre-dispute alerts are in alerts.go; arbitration is handled
// by operations at the sponsor and is not modelled here.
const (
	DisputeEvidenceRequired = "evidence_required"
	DisputeRepresented      = "represented"
	DisputePreArbitration   = "pre_arbitration"
	DisputeAccepted         = "accepted"
	DisputeWon              = "won"
	DisputeLost             = "lost"
)

// openDispute are the statuses of a dispute that has not ended.
var openDispute = []string{DisputeEvidenceRequired, DisputeRepresented, DisputePreArbitration}

// Dispute notices, as the sponsor's chargeback file (or the scheme's case system) reports them.
const (
	NoticeOpened         = "opened"
	NoticePreArbitration = "pre_arbitration"
	NoticeWon            = "won"
	NoticeLost           = "lost"
)

// DisputeNotice is one lifecycle notice for a chargeback.
type DisputeNotice struct {
	Event         string
	Scheme        string // visa, mastercard, elo
	NetworkCaseID string
	ReasonCode    string
	Category      string // fraud, authorization, processing_error, consumer_dispute
	Amount        int64
	// The original sale: its RRN (DE 37) and authorization code (DE 38), or the payment intent.
	RRN, AuthCode   string
	PaymentIntentID string
	EvidenceDueAt   time.Time
	Source          string // file and line, for the audit trail
}

// Dispute is the API view (docs/02 §5).
type Dispute struct {
	ID              string         `json:"id"`
	Object          string         `json:"object"`
	PaymentIntentID string         `json:"payment_intent_id"`
	MerchantID      string         `json:"merchant_id"`
	Scheme          string         `json:"scheme"`
	NetworkCaseID   string         `json:"network_case_id"`
	ReasonCode      string         `json:"reason_code"`
	Category        string         `json:"category"`
	Amount          int64          `json:"amount"`
	Currency        string         `json:"currency"`
	Status          string         `json:"status"`
	EvidenceDueAt   string         `json:"evidence_due_at"`
	Ledger          map[string]any `json:"ledger"`
	AutoEvidence    *AutoEvidence  `json:"auto_evidence"`
	Recommendation  string         `json:"recommendation"` // represent, add_evidence, accept
	Files           []DisputeFile  `json:"files"`
	Evidence        map[string]any `json:"evidence,omitempty"`           // the answer: a draft until it is sent
	Represented     *int64         `json:"represented_amount,omitempty"` // how much the answer contests
	Recovered       int64          `json:"recovered_amount,omitempty"`   // how much came back when it was won
	SubmittedAt     string         `json:"submitted_at,omitempty"`
	FiledAt         string         `json:"filed_at,omitempty"` // when the answer went to the card scheme
	CreatedAt       string         `json:"created_at"`

	tenantID                string
	heldWallet, heldRecover int64
	returned                int64 // of Amount, what the customer had got back already
	reminders               int
	dueAt                   time.Time
}

const disputeCols = `id, tenant_id::text, payment_intent_id, merchant_id, scheme, network_case_id, reason_code, category, amount, currency, status,
	evidence_due_at, COALESCE(evidence, 'null'::jsonb), held_wallet, held_recoverable, represented, recovered, submitted_at, filed_at, reminders, created_at, ` + returnedSQL

func scanDispute(row pgx.Row) (*Dispute, error) {
	d := &Dispute{Object: "dispute"}
	var created time.Time
	var submitted, filed *time.Time
	var ev []byte
	err := row.Scan(&d.ID, &d.tenantID, &d.PaymentIntentID, &d.MerchantID, &d.Scheme, &d.NetworkCaseID, &d.ReasonCode, &d.Category, &d.Amount, &d.Currency, &d.Status,
		&d.dueAt, &ev, &d.heldWallet, &d.heldRecover, &d.Represented, &d.Recovered, &submitted, &filed, &d.reminders, &created, &d.returned)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(ev, &d.Evidence)
	d.EvidenceDueAt, d.CreatedAt, d.SubmittedAt, d.FiledAt = stamp(&d.dueAt), stamp(&created), stamp(submitted), stamp(filed)
	return d, nil
}

// GetDispute loads a dispute with its automatic evidence and recommendation.
func (s *Service) GetDispute(ctx context.Context, tenantID, id string) (*Dispute, error) {
	d, err := scanDispute(s.pool.QueryRow(ctx, `SELECT `+disputeCols+` FROM disputes WHERE tenant_id = $1 AND id = $2`, tenantID, id))
	if err != nil {
		return nil, err
	}
	return d, s.enrich(ctx, d)
}

// ListDisputes lists a tenant's disputes, newest first, optionally by status and merchant.
// startingAfter is the last ID of the previous page; hasMore says whether another page exists.
func (s *Service) ListDisputes(ctx context.Context, tenantID, status, merchantID, startingAfter string, limit int) (out []*Dispute, hasMore bool, err error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := s.pool.Query(ctx, `SELECT `+disputeCols+` FROM disputes WHERE tenant_id = $1 AND ($2 = '' OR status = $2) AND ($3 = '' OR merchant_id = $3)
		AND ($4 = '' OR (created_at, id) < (SELECT created_at, id FROM disputes WHERE tenant_id = $1 AND id = $4))
		ORDER BY created_at DESC, id DESC LIMIT $5`, tenantID, status, merchantID, startingAfter, limit+1)
	if err != nil {
		return nil, false, err
	}
	for rows.Next() {
		d, err := scanDispute(rows)
		if err != nil {
			rows.Close()
			return nil, false, err
		}
		out = append(out, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(out) > limit {
		out, hasMore = out[:limit], true
	}
	for _, d := range out {
		if err := s.enrich(ctx, d); err != nil {
			return nil, false, err
		}
	}
	return out, hasMore, nil
}

// ApplyDisputeNotice applies one notice. Each (dispute, event) applies once, so a file
// can be imported again safely.
func (s *Service) ApplyDisputeNotice(ctx context.Context, tenantID string, n DisputeNotice) (*Dispute, error) {
	if n.Scheme == "" || n.NetworkCaseID == "" {
		return nil, invalid("scheme and network_case_id are required")
	}
	if n.Event == NoticeOpened {
		return s.openDispute(ctx, tenantID, n)
	}
	d, err := scanDispute(s.pool.QueryRow(ctx, `SELECT `+disputeCols+` FROM disputes WHERE tenant_id = $1 AND scheme = $2 AND network_case_id = $3`, tenantID, n.Scheme, n.NetworkCaseID))
	if err != nil {
		return nil, fmt.Errorf("%w: case %s/%s", err, n.Scheme, n.NetworkCaseID)
	}
	var to string
	var from []string
	switch n.Event {
	case NoticePreArbitration:
		to, from = DisputePreArbitration, []string{DisputeRepresented}
	case NoticeWon: // the issuer can also give in before it has an answer
		to, from = DisputeWon, openDispute
	case NoticeLost:
		to, from = DisputeLost, openDispute
	default:
		return nil, invalid("unknown dispute event %q", n.Event)
	}
	if done, err := s.disputeEventDone(ctx, d.ID, n.Event); err != nil || done {
		if err != nil {
			return nil, err
		}
		return s.GetDispute(ctx, tenantID, d.ID)
	}
	if !slices.Contains(from, d.Status) {
		return nil, fmt.Errorf("%w: a %s dispute cannot become %s", ErrConflict, d.Status, to)
	}
	move := func(ctx context.Context, tx pgx.Tx) error {
		return s.moveDispute(ctx, tx, d, to, n.Event, n.Source, from...)
	}
	if n.Event != NoticeWon {
		if err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return move(ctx, tx) }); err != nil {
			return nil, err
		}
		return s.GetDispute(ctx, tenantID, d.ID)
	}
	// The issuer withdrew the chargeback: the scheme owes what was contested back, or what the notice
	// names (cleared by the chargeback_reversal line of a later settlement report), and the merchant
	// is credited. Any shortfall still booked as owed is recovered from this credit by
	// RecoverShortfalls.
	won := d.Amount
	if d.Represented != nil {
		won = *d.Represented
	}
	won = cmp.Or(n.Amount, won)
	if won < 0 || won > d.Amount {
		return nil, invalid("case %s: %d came back, but the chargeback took %d", n.NetworkCaseID, won, d.Amount)
	}
	d.Recovered = won
	ps := []ledger.Posting{{Account: ledger.SchemeReceivable(d.Scheme), Direction: ledger.Debit, Amount: won}, {Account: ledger.MerchantWallet(d.MerchantID), Direction: ledger.Credit, Amount: won}}
	if err := s.postThen(ctx, tenantID, "chargeback-won:"+d.ID, "chargeback_won", d.ID, append(ps, ledger.SafeguardTopup(won)...), func(ctx context.Context, tx pgx.Tx) error {
		if err := move(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE disputes SET recovered = $2 WHERE id = $1`, d.ID, won); err != nil {
			return err
		}
		return adjust(ctx, tx, adjustment{tenant: tenantID, merchant: d.MerchantID, paymentIntent: d.PaymentIntentID, kind: adjChargebackReversed,
			subject: "chargeback_reversed:" + d.ID, amount: won, reason: d.ReasonCode, at: s.cfg.Now()})
	}); err != nil {
		return nil, err
	}
	return s.GetDispute(ctx, tenantID, d.ID)
}

func (s *Service) disputeEventDone(ctx context.Context, id, event string) (bool, error) {
	var done bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM dispute_events WHERE dispute_id = $1 AND event = $2)`, id, event).Scan(&done)
	return done, err
}

// moveDispute changes the status, records the event and tells how it ended, in tx.
func (s *Service) moveDispute(ctx context.Context, tx pgx.Tx, d *Dispute, to, event, source string, from ...string) error {
	tag, err := tx.Exec(ctx, `UPDATE disputes SET status = $2, updated_at = now() WHERE id = $1 AND status = ANY($3)`, d.ID, to, from)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: dispute %s is %s", ErrConflict, d.ID, d.Status)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO dispute_events (dispute_id, event, source) VALUES ($1, $2, $3)`, d.ID, event, source); err != nil {
		return err
	}
	typ, text := "dispute.lost", "a contestação de "+reais(d.Amount)+" terminou a favor do cliente."
	switch to {
	case DisputeWon:
		typ, text = "dispute.won", "a contestação de "+reais(d.Amount)+" terminou a seu favor, e o valor voltou para o seu saldo."
		if d.Recovered < d.Amount {
			text = "a contestação de " + reais(d.Amount) + " terminou, e " + reais(d.Recovered) + " voltaram para o seu saldo."
		}
	case DisputeLost, DisputeAccepted:
	default:
		return nil
	}
	return s.tell(ctx, tx, d.tenantID, d.MerchantID, typ, map[string]any{"id": d.ID, "object": "dispute", "status": to}, text)
}

func (s *Service) openDispute(ctx context.Context, tenantID string, n DisputeNotice) (*Dispute, error) {
	switch n.Category {
	case "fraud", "authorization", "processing_error", "consumer_dispute":
	default:
		return nil, invalid("category must be fraud, authorization, processing_error or consumer_dispute")
	}
	if n.Amount <= 0 || n.ReasonCode == "" || n.EvidenceDueAt.IsZero() {
		return nil, invalid("amount, reason_code and evidence_due_at are required")
	}
	piID := n.PaymentIntentID
	if piID == "" {
		err := s.pool.QueryRow(ctx, `SELECT payment_intent_id FROM authorizations WHERE tenant_id = $1 AND rrn = $2 AND ($3 = '' OR auth_code = $3)
			AND kind = 'purchase' AND status = 'approved' AND payment_intent_id IS NOT NULL ORDER BY created_at DESC LIMIT 1`, tenantID, n.RRN, n.AuthCode).Scan(&piID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: no approved sale with RRN %s", ErrNotFound, n.RRN)
		}
		if err != nil {
			return nil, err
		}
	}
	pi, err := s.GetIntent(ctx, tenantID, piID)
	if err != nil {
		return nil, err
	}
	if pi.authID == "" || pi.AmountCaptured == 0 {
		return nil, invalid("payment intent %s took no money from a card (it is %s): answer the case with the sponsor (operations runbook, 4.6)", pi.ID, pi.Status)
	}
	if n.Amount > pi.AmountCaptured {
		return nil, invalid("chargeback %d exceeds the captured amount %d", n.Amount, pi.AmountCaptured)
	}
	id := ids.New("dp")
	if _, err := s.pool.Exec(ctx, `INSERT INTO disputes (id, tenant_id, merchant_id, payment_intent_id, scheme, network_case_id, reason_code, category, amount, currency, status, evidence_due_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) ON CONFLICT (tenant_id, scheme, network_case_id) DO NOTHING`,
		id, tenantID, pi.MerchantID, pi.ID, n.Scheme, n.NetworkCaseID, n.ReasonCode, n.Category, n.Amount, pi.Currency, DisputeEvidenceRequired, n.EvidenceDueAt); err != nil {
		return nil, err
	}
	d, err := scanDispute(s.pool.QueryRow(ctx, `SELECT `+disputeCols+` FROM disputes WHERE tenant_id = $1 AND scheme = $2 AND network_case_id = $3`, tenantID, n.Scheme, n.NetworkCaseID))
	if err != nil {
		return nil, err
	}
	if done, err := s.disputeEventDone(ctx, d.ID, NoticeOpened); err != nil || done {
		if err != nil {
			return nil, err
		}
		return s.GetDispute(ctx, tenantID, d.ID)
	}
	if err := s.enrich(ctx, d); err != nil {
		return nil, err
	}
	// The scheme debits the acquirer at once. The merchant's balance covers it; what the
	// balance cannot cover is booked as owed by the merchant (docs/04 §3.4, chargeback).
	// The split is stored before posting so a retry posts identical lines.
	for attempt := 0; ; attempt++ {
		if d.heldWallet+d.heldRecover != d.Amount {
			avail, err := s.ledger.Balance(ctx, tenantID, ledger.MerchantWallet(d.MerchantID))
			if err != nil {
				return nil, err
			}
			d.heldWallet = min(max(avail, 0), d.Amount)
			d.heldRecover = d.Amount - d.heldWallet
			if _, err := s.pool.Exec(ctx, `UPDATE disputes SET held_wallet = $2, held_recoverable = $3 WHERE id = $1`, d.ID, d.heldWallet, d.heldRecover); err != nil {
				return nil, err
			}
		}
		err := s.postThen(ctx, tenantID, "chargeback:"+d.ID, "chargeback", d.ID, chargebackPostings(d), func(ctx context.Context, tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `INSERT INTO dispute_events (dispute_id, event, source) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, d.ID, NoticeOpened, n.Source)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			if err := adjust(ctx, tx, adjustment{tenant: tenantID, merchant: d.MerchantID, paymentIntent: d.PaymentIntentID, kind: adjChargeback,
				subject: "chargeback:" + d.ID, amount: d.Amount, reason: d.ReasonCode, at: s.cfg.Now()}); err != nil {
				return err
			}
			if err := releaseHold(ctx, tx, tenantID, d.PaymentIntentID); err != nil {
				return err
			}
			status, text := DisputeEvidenceRequired, "um cliente contestou uma venda de "+reais(d.Amount)+" no cartão. O valor saiu do seu saldo até a decisão: mande a sua defesa até "+deadline(d.dueAt)+"."
			switch d.returned {
			case 0:
			case d.Amount:
				if err := s.representReturned(ctx, tx, d, n.Source); err != nil {
					return err
				}
				status, text = DisputeRepresented, "um cliente contestou uma venda de "+reais(d.Amount)+" no cartão que já tinha sido devolvida a ele. O valor saiu do seu saldo até a decisão, e nós respondemos com a prova da devolução: você não precisa fazer nada."
			default:
				text += " " + reais(d.returned) + " ele já tinha recebido de volta: essa parte nós contestamos mesmo sem a sua defesa."
			}
			// Thin payload (docs/02 §10.2): the partner fetches the dispute with GET /v1/disputes/{id}.
			return s.tell(ctx, tx, tenantID, d.MerchantID, "dispute.opened", map[string]any{"id": d.ID, "object": "dispute", "status": status}, text)
		})
		if err == nil {
			break
		}
		if !errors.Is(err, ErrFunds) || attempt == 2 {
			return nil, err
		}
		d.heldWallet, d.heldRecover = 0, 0 // the balance moved: split again
	}
	mDisputes.Inc(d.Scheme)
	return s.GetDispute(ctx, tenantID, d.ID)
}

func chargebackPostings(d *Dispute) []ledger.Posting {
	ps := []ledger.Posting{{Account: ledger.SchemePayable(d.Scheme), Direction: ledger.Credit, Amount: d.Amount}}
	if d.heldWallet > 0 {
		ps = append(ps, ledger.Posting{Account: ledger.MerchantWallet(d.MerchantID), Direction: ledger.Debit, Amount: d.heldWallet})
		ps = append(ps, ledger.SafeguardRelease(d.heldWallet)...)
	}
	if d.heldRecover > 0 {
		ps = append(ps, ledger.Posting{Account: ledger.MerchantRecoverable(d.MerchantID), Direction: ledger.Debit, Amount: d.heldRecover})
	}
	return ps
}

// EvidenceInput is the body of POST /v1/disputes/{id}/evidence.
type EvidenceInput struct {
	Files           []string `json:"files"` // of the dispute's files; left out, all of them
	Explanation     string   `json:"explanation"`
	UseAutoEvidence *bool    `json:"use_auto_evidence"`
	Submit          bool     `json:"submit"`
}

// SubmitEvidence keeps the merchant's answer. With submit, it goes to operations, who file it with
// the sponsor or the scheme; without, it is a draft until then, or until the deadline sends it.
func (s *Service) SubmitEvidence(ctx context.Context, tenantID, id string, in EvidenceInput) (*Dispute, error) {
	d, err := s.GetDispute(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if d.Status != DisputeEvidenceRequired {
		return nil, fmt.Errorf("%w: dispute is %s", ErrConflict, d.Status)
	}
	if utf8.RuneCountInString(in.Explanation) > 4000 {
		return nil, invalid("explanation is limited to 4000 characters")
	}
	auto := in.UseAutoEvidence == nil || *in.UseAutoEvidence
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockUnanswered(ctx, tx, tenantID, id); err != nil {
			return err
		}
		if d.Files, err = disputeFiles(ctx, tx, id); err != nil {
			return err
		}
		files := in.Files
		if files == nil {
			files = []string{}
			for _, f := range d.Files {
				files = append(files, f.ID)
			}
		}
		for i, f := range files {
			if slices.Contains(files[:i], f) || !slices.ContainsFunc(d.Files, func(x DisputeFile) bool { return x.ID == f }) {
				return invalid("files: %q is not a file of this dispute, or is named twice", f)
			}
		}
		d.Evidence = map[string]any{"files": files, "explanation": in.Explanation, "use_auto_evidence": auto}
		if auto {
			d.Evidence["auto_evidence"] = d.AutoEvidence
		} else if len(files) == 0 && strings.TrimSpace(in.Explanation) == "" {
			return invalid("the answer is empty: explain, attach files or use the platform's evidence")
		}
		if in.Submit {
			return s.represent(ctx, tx, d, d.Amount, "api")
		}
		_, err = tx.Exec(ctx, `UPDATE disputes SET evidence = $2, updated_at = now() WHERE id = $1`, d.ID, d.Evidence)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.GetDispute(ctx, tenantID, d.ID)
}

// represent hands a dispute's answer, d.Evidence, to operations in tx. It contests amount.
func (s *Service) represent(ctx context.Context, tx pgx.Tx, d *Dispute, amount int64, source string) error {
	if err := s.moveDispute(ctx, tx, d, DisputeRepresented, "represented", source, DisputeEvidenceRequired); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE disputes SET represented = $2, evidence = $3, submitted_at = now() WHERE id = $1`, d.ID, amount, d.Evidence)
	return err
}

// representReturned answers a dispute with the proof that the customer had got d.returned of it back
// already, so that the merchant does not pay it twice.
func (s *Service) representReturned(ctx context.Context, tx pgx.Tx, d *Dispute, source string) error {
	d.Evidence = map[string]any{"files": []string{}, "use_auto_evidence": true, "auto_evidence": d.AutoEvidence,
		"explanation": "O cliente já tinha recebido " + reais(d.returned) + " desta venda de volta antes da contestação."}
	return s.represent(ctx, tx, d, d.returned, source)
}

// AcceptDispute accepts liability: the held amount stays debited, but for what the customer had got
// back already.
func (s *Service) AcceptDispute(ctx context.Context, tenantID, id string) (*Dispute, error) {
	d, err := s.GetDispute(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if err := s.giveIn(ctx, d, "accepted", "api"); err != nil {
		return nil, err
	}
	return s.GetDispute(ctx, tenantID, d.ID)
}

// giveIn ends a dispute the merchant does not contest. What the customer had got back already is
// contested all the same.
func (s *Service) giveIn(ctx context.Context, d *Dispute, event, source string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if d.returned == 0 {
			return s.moveDispute(ctx, tx, d, DisputeAccepted, event, source, DisputeEvidenceRequired)
		}
		if err := s.representReturned(ctx, tx, d, source); err != nil {
			return err
		}
		text := "a venda de " + reais(d.Amount) + " que um cliente contestou já tinha sido devolvida a ele. Nós respondemos com a prova da devolução: você não precisa fazer nada."
		if rest := d.Amount - d.returned; rest > 0 {
			text = "da venda contestada de " + reais(d.Amount) + ", " + reais(rest) + " ficam com o cliente. Os outros " + reais(d.returned) + " ele já tinha recebido de volta, e essa parte nós contestamos com a prova."
		}
		return s.tellRepresented(ctx, tx, d, text)
	})
}

func (s *Service) tellRepresented(ctx context.Context, tx pgx.Tx, d *Dispute, text string) error {
	return s.tell(ctx, tx, d.tenantID, d.MerchantID, "dispute.represented", map[string]any{"id": d.ID, "object": "dispute", "status": DisputeRepresented}, text)
}

// FileDispute notes that operations sent a dispute's answer to the sponsor, and under which of the
// sponsor's references. Noting it again corrects the reference.
func (s *Service) FileDispute(ctx context.Context, tenantID, id, reference, actor string) (*Dispute, error) {
	if reference = strings.TrimSpace(reference); reference == "" || len(reference) > 200 {
		return nil, invalid("the sponsor's reference is required, in up to 200 characters")
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var status string
		err := tx.QueryRow(ctx, `SELECT status FROM disputes WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenantID, id).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if status != DisputeRepresented && status != DisputePreArbitration {
			return fmt.Errorf("%w: the dispute is %s: there is no answer to file", ErrConflict, status)
		}
		if _, err := tx.Exec(ctx, `UPDATE disputes SET filed_at = COALESCE(filed_at, now()), filed_by = $2, filed_reference = $3 WHERE id = $1`, id, actor, reference); err != nil {
			return err
		}
		return audit(ctx, tx, tenantID, actor, "dispute.filed", id, map[string]any{"reference": reference})
	})
	if err != nil {
		return nil, err
	}
	return s.GetDispute(ctx, tenantID, id)
}

// unansweredDisputes are the disputes whose merchant has not answered and has had its last reminder.
const unansweredDisputes = `status = 'evidence_required' AND reminders >= 2`

// SweepDisputes keeps the clock (docs/01 §7.1). It reminds the merchant when half and when four fifths
// of the time to answer have passed. Then it ends what the time has run out for: a draft is sent as it
// is, and without one the merchant has accepted. A dispute whose money turns out to have gone back
// meanwhile, because a refund was under way, is answered at once. It returns how many it ended.
func (s *Service) SweepDisputes(ctx context.Context, now time.Time) (ended int, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `UPDATE disputes SET reminders = CASE WHEN $2 >= created_at + (evidence_due_at - created_at) * 0.8 THEN 2 ELSE 1 END
			WHERE status = $1 AND reminders < 2 AND evidence_due_at > $2
				AND $2 >= created_at + (evidence_due_at - created_at) * (CASE reminders WHEN 0 THEN 0.5 ELSE 0.8 END) RETURNING `+disputeCols, DisputeEvidenceRequired, now)
		if err != nil {
			return err
		}
		soon, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Dispute, error) { return scanDispute(r) })
		if err != nil {
			return err
		}
		for _, d := range soon {
			if err := s.tell(ctx, tx, d.tenantID, d.MerchantID, "dispute.evidence_due_soon", map[string]any{"id": d.ID, "object": "dispute", "status": d.Status}, reminder(d)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	rows, err := s.pool.Query(ctx, `SELECT `+disputeCols+` FROM disputes WHERE status = $1 AND (evidence_due_at <= $2 OR `+returnedSQL+` = amount)`, DisputeEvidenceRequired, now)
	if err != nil {
		return 0, err
	}
	due, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Dispute, error) { return scanDispute(r) })
	if err != nil {
		return 0, err
	}
	var failed error
	for _, d := range due {
		err := s.enrich(ctx, d)
		switch {
		case err != nil:
		case d.Evidence != nil && d.returned < d.Amount:
			err = s.sendDraft(ctx, d)
		default:
			err = s.giveIn(ctx, d, "expired", "deadline")
		}
		switch {
		case err == nil:
			ended++
		case !errors.Is(err, ErrConflict): // answered just now
			failed = errors.Join(failed, fmt.Errorf("dispute %s: %w", d.ID, err))
		}
	}
	return ended, failed
}

// reminder is what a merchant reads when half, and when four fifths, of the time have passed.
func reminder(d *Dispute) string {
	rest := "o valor fica com o cliente"
	if d.returned > 0 {
		rest = reais(d.Amount-d.returned) + " ficam com o cliente"
	}
	switch {
	case d.Evidence != nil:
		return "a defesa da venda contestada de " + reais(d.Amount) + " está salva, mas ainda não foi enviada. Se você não mudar nada, ela vai como está em " + deadline(d.dueAt) + "."
	case d.reminders < 2:
		return "a venda contestada de " + reais(d.Amount) + " ainda está sem defesa, e o prazo termina em " + deadline(d.dueAt) + ". Sem defesa, " + rest + "."
	}
	return "último aviso: o prazo para defender a venda contestada de " + reais(d.Amount) + " termina em " + deadline(d.dueAt) + ". Sem defesa, " + rest + "."
}

// sendDraft sends the answer a merchant wrote and did not send.
func (s *Service) sendDraft(ctx context.Context, d *Dispute) error {
	if auto, _ := d.Evidence["use_auto_evidence"].(bool); auto {
		d.Evidence["auto_evidence"] = d.AutoEvidence // as of today
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := s.represent(ctx, tx, d, d.Amount, "deadline"); err != nil {
			return err
		}
		return s.tellRepresented(ctx, tx, d, "o prazo da contestação de "+reais(d.Amount)+" terminou, e a defesa que você tinha salvo foi enviada.")
	})
}

// RecoverShortfalls collects amounts merchants owe (chargebacks larger than their balance,
// MED returns) from their available balance as it comes in.
func (s *Service) RecoverShortfalls(ctx context.Context) (int, error) {
	rows, err := s.pool.Query(ctx, `WITH b AS (SELECT tenant_id, account_id, SUM(balance) AS balance FROM balances
			WHERE account_id LIKE 'asset.merchant\_recoverable.%' OR account_id LIKE 'liability.merchant\_wallet.%' GROUP BY tenant_id, account_id)
		SELECT r.tenant_id::text, substr(r.account_id, 28) FROM b r
		JOIN b w ON w.tenant_id = r.tenant_id AND w.account_id = 'liability.merchant_wallet.' || substr(r.account_id, 28)
		WHERE r.account_id LIKE 'asset.merchant\_recoverable.%' AND r.balance > 0 AND w.balance > 0`)
	if err != nil {
		return 0, err
	}
	debts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ Tenant, Merchant string }])
	if err != nil {
		return 0, err
	}
	n, failed := 0, []error(nil)
	for _, x := range debts {
		if _, _, err := s.spendable(ctx, x.Tenant, x.Merchant); err != nil {
			failed = append(failed, fmt.Errorf("merchant %s: %w", x.Merchant, err)) // the others' are still collected
			continue
		}
		n++
	}
	return n, errors.Join(failed...)
}

// spendable is what a merchant may take out of its wallet: what is left once the wallet has paid
// what the merchant owes. It is also what the merchant still owes, which is nothing unless the
// wallet is empty. Whatever a merchant orders its reais to leave for asks here first, for between
// two runs of RecoverShortfalls the money would go to whoever is quicker.
func (s *Service) spendable(ctx context.Context, tenantID, merchantID string) (has, owes int64, err error) {
	for attempt := 1; ; attempt++ {
		if owes, err = s.ledger.Balance(ctx, tenantID, ledger.MerchantRecoverable(merchantID)); err != nil {
			return 0, 0, err
		}
		if has, err = s.ledger.Balance(ctx, tenantID, ledger.MerchantWallet(merchantID)); err != nil {
			return 0, 0, err
		}
		n := min(owes, has)
		if n <= 0 {
			return has, owes, nil
		}
		ps := append([]ledger.Posting{{Account: ledger.MerchantWallet(merchantID), Direction: ledger.Debit, Amount: n}, {Account: ledger.MerchantRecoverable(merchantID), Direction: ledger.Credit, Amount: n}},
			ledger.SafeguardRelease(n)...)
		// A fresh key per attempt: the no-negative rule on both accounts makes a repeat harmless, and
		// when it refuses, somebody else has just collected or spent.
		if err := s.post(ctx, tenantID, ids.New("recover"), "shortfall_recovery", merchantID, ps); err != nil && (attempt == 5 || !errors.Is(err, ErrFunds)) {
			return 0, 0, err
		}
	}
}

// WriteOffShortfall books what a merchant still owes as a loss (closed merchant, recovery
// exhausted). It is an operator decision, recorded in the audit trail.
func (s *Service) WriteOffShortfall(ctx context.Context, tenantID, merchantID, reason, actor string) (int64, error) {
	if reason == "" {
		return 0, invalid("a reason is required")
	}
	owed, err := s.ledger.Balance(ctx, tenantID, ledger.MerchantRecoverable(merchantID))
	if err != nil {
		return 0, err
	}
	if owed <= 0 {
		return 0, nil
	}
	if err := s.post(ctx, tenantID, ids.New("writeoff"), "shortfall_write_off", merchantID,
		[]ledger.Posting{{Account: ledger.AccExpenseFraudLoss, Direction: ledger.Debit, Amount: owed}, {Account: ledger.MerchantRecoverable(merchantID), Direction: ledger.Credit, Amount: owed}}); err != nil {
		return 0, err
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return audit(ctx, tx, tenantID, actor, "merchant.write_off", merchantID, map[string]any{"amount": owed, "reason": reason})
	})
	return owed, err
}

// ParseDisputeCSV reads a chargeback notice file with the header
// event,scheme,network_case_id,reason_code,category,amount,rrn,auth_code,evidence_due_at
// (integration/operations-runbook.md §2). Lifecycle rows after "opened" need only the first
// three columns; "won" can also name the amount that came back, when it is not all that was contested.
func ParseDisputeCSV(r io.Reader, source string) ([]DisputeNotice, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = 9
	cr.TrimLeadingSpace = true
	head, err := cr.Read()
	if err != nil {
		return nil, fmt.Errorf("dispute file: %w", err)
	}
	if strings.Join(head, ",") != "event,scheme,network_case_id,reason_code,category,amount,rrn,auth_code,evidence_due_at" {
		return nil, fmt.Errorf("dispute file: unexpected header %q", strings.Join(head, ","))
	}
	var out []DisputeNotice
	for n := 2; ; n++ {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("dispute file line %d: %w", n, err)
		}
		dn := DisputeNotice{Event: rec[0], Scheme: strings.ToLower(rec[1]), NetworkCaseID: rec[2], ReasonCode: rec[3], Category: rec[4], RRN: rec[6], AuthCode: rec[7],
			Source: fmt.Sprintf("%s:%d", source, n)}
		if rec[5] != "" {
			if dn.Amount, err = strconv.ParseInt(rec[5], 10, 64); err != nil {
				return nil, fmt.Errorf("dispute file line %d: amount %q is not centavos", n, rec[5])
			}
		}
		if rec[8] != "" {
			if dn.EvidenceDueAt, err = time.Parse(time.RFC3339, rec[8]); err != nil {
				return nil, fmt.Errorf("dispute file line %d: evidence_due_at must be RFC 3339", n)
			}
		}
		out = append(out, dn)
	}
}
