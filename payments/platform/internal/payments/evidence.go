package payments

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/mobileauth"
)

// What the platform knows of a disputed sale (docs/01 §7.2), so that a merchant can answer a
// chargeback without looking for anything the platform saw itself: what the chip signed, the phone
// it was tapped on and what that phone signed, the receipt, the money already given back, and the
// card's earlier sales at the same shop. The merchant adds its own documents.

// AutoEvidence is what the platform knows of the sale. Each part is there when there is something to say.
type AutoEvidence struct {
	CardPresent   *CardEvidence     `json:"card_present,omitempty"`
	Device        *DeviceEvidence   `json:"device,omitempty"`
	Journal       []JournalEvidence `json:"journal,omitempty"`
	Receipt       *ReceiptEvidence  `json:"nostr_receipt,omitempty"`
	Refunds       *RefundEvidence   `json:"refunds,omitempty"`
	OtherDisputes []OtherDispute    `json:"other_disputes,omitempty"`
	EarlierSales  *EarlierSales     `json:"earlier_sales,omitempty"`
}

// CardEvidence is the authorization as the issuer approved it. The issuer checked the cryptogram
// before it did: only the real chip can make one.
type CardEvidence struct {
	AuthorizedAt  string            `json:"authorized_at"`
	EntryMode     string            `json:"entry_mode"`    // DE 22; 071 is a contactless chip
	CVM           string            `json:"cvm,omitempty"` // online_pin, no_cvm
	AID           string            `json:"aid,omitempty"`
	ATC           *int              `json:"atc,omitempty"` // the chip's transaction counter
	Cryptogram    string            `json:"cryptogram,omitempty"`
	ChipData      map[string]string `json:"chip_data,omitempty"` // EMV tag to hex value
	TerminalID    string            `json:"terminal_id"`
	RRN           string            `json:"rrn"`
	AuthCode      string            `json:"authorization_code"`
	NetworkTxnID  string            `json:"network_transaction_id,omitempty"`
	StatementName string            `json:"statement_name,omitempty"` // what the cardholder's statement shows
}

// DeviceEvidence is the phone the card was tapped on.
type DeviceEvidence struct {
	Platform  string         `json:"platform"`
	Model     string         `json:"model,omitempty"`
	Integrity map[string]any `json:"integrity,omitempty"`  // the verdict on the phone and its keys
	RiskLevel string         `json:"risk_level,omitempty"` // what the phone found of itself at that tap
}

// JournalEvidence is an entry about the sale the phone signed with its own key. The signed entries
// are at GET /v1/payment-intents/{id}/journal.
type JournalEvidence struct {
	Type    string `json:"type"`
	At      string `json:"at"`
	EventID string `json:"event_id"`
}

// ReceiptEvidence is what became of the signed receipt. Whoever opened it had the link the terminal
// showed; that this was the customer, the platform cannot know.
type ReceiptEvidence struct {
	EventID          string `json:"event_id"`
	SentAt           string `json:"sent_at,omitempty"`   // the relays have it
	OpenedAt         string `json:"opened_at,omitempty"` // its link was opened
	SentToCustomerAt string `json:"sent_to_customer_at,omitempty"`
}

// RefundEvidence is the money that went back to the customer before. AlreadyReturned is how much of
// the disputed amount that was: the chargeback gives it a second time.
type RefundEvidence struct {
	AmountRefunded  int64          `json:"amount_refunded"`
	AlreadyReturned int64          `json:"already_returned"`
	CanceledAt      string         `json:"canceled_at,omitempty"`
	Items           []RefundedItem `json:"items,omitempty"`
}

// RefundedItem is one refund, with what the issuer can find it by.
type RefundedItem struct {
	ID        string `json:"id"`
	Amount    int64  `json:"amount"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at"`
	RRN       string `json:"rrn,omitempty"`
	AuthCode  string `json:"authorization_code,omitempty"`
}

// OtherDispute is another chargeback of the same sale.
type OtherDispute struct {
	ID            string `json:"id"`
	NetworkCaseID string `json:"network_case_id"`
	Amount        int64  `json:"amount"`
	Status        string `json:"status"`
}

// EarlierSales are the same card's sales at the same shop before this one that nobody disputed.
type EarlierSales struct {
	Count   int64  `json:"count"`
	FirstAt string `json:"first_at"`
	LastAt  string `json:"last_at"`
}

// returnedSQL is how much of a dispute's amount the customer had got back already: what the refunds,
// the cancellation and the chargebacks before it gave, beyond what the sale took.
const returnedSQL = `(SELECT LEAST(disputes.amount, GREATEST(0, disputes.amount - p.amount_captured
		+ CASE p.status WHEN 'canceled' THEN p.amount_captured
			ELSE (SELECT COALESCE(sum(r.amount), 0) FROM refunds r WHERE r.payment_intent_id = p.id AND r.status = 'succeeded') END
		+ (SELECT COALESCE(sum(x.amount - x.recovered), 0) FROM disputes x WHERE x.payment_intent_id = p.id AND (x.created_at, x.id) < (disputes.created_at, disputes.id))))::bigint
	FROM payment_intents p WHERE p.id = disputes.payment_intent_id)`

func stamp(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// enrich adds what the platform knows, the shop's documents and a recommendation.
func (s *Service) enrich(ctx context.Context, d *Dispute) error {
	m, err := s.GetMerchant(ctx, d.tenantID, d.MerchantID)
	if err != nil {
		return err
	}
	d.Ledger = map[string]any{"held_from_account": m.AccountID, "amount": d.heldWallet + d.heldRecover, "from_balance": d.heldWallet, "owed_by_merchant": d.heldRecover}
	if d.AutoEvidence, err = s.evidence(ctx, d); err != nil {
		return err
	}
	d.Recommendation = recommend(d)
	d.Files, err = disputeFiles(ctx, s.pool, d.ID)
	return err
}

// recommend says what an answer would rest on.
func recommend(d *Dispute) string {
	card, back := d.AutoEvidence.CardPresent, d.AutoEvidence.Refunds
	switch {
	case d.returned > 0, back != nil && back.AmountRefunded >= d.Amount:
		return "represent" // the money went back already
	case d.Category == "authorization" && card != nil && card.AuthCode != "":
		return "represent" // the issuer approved the sale: here is its code
	case d.Category == "fraud" && card != nil && (strings.HasPrefix(card.EntryMode, "07") || strings.HasPrefix(card.EntryMode, "05")):
		return "represent" // EMV chip or contactless: counterfeit-fraud liability sits with the issuer
	case d.Category == "consumer_dispute" || d.Category == "processing_error":
		return "add_evidence" // only the shop knows what it delivered, and what was agreed
	}
	return "accept"
}

func (s *Service) evidence(ctx context.Context, d *Dispute) (*AutoEvidence, error) {
	ev := &AutoEvidence{}
	var auth, card, receipt string
	var captured time.Time
	var canceled *time.Time
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(auth_id, ''), COALESCE(pan_token, ''), COALESCE(receipt_event_id, ''), COALESCE(captured_at, created_at),
			(SELECT occurred_at FROM adjustments a WHERE a.payment_intent_id = p.id AND a.type = $3 LIMIT 1)
		FROM payment_intents p WHERE tenant_id = $1 AND id = $2`, d.tenantID, d.PaymentIntentID, adjReversal).Scan(&auth, &card, &receipt, &captured, &canceled)
	if err != nil {
		return nil, err
	}
	if ev.CardPresent, err = s.cardEvidence(ctx, d, auth); err != nil {
		return nil, err
	}
	if ev.CardPresent != nil {
		if ev.Device, err = s.deviceEvidence(ctx, d, ev.CardPresent); err != nil {
			return nil, err
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT type, COALESCE((event->>'created_at')::bigint, 0), event_id FROM terminal_journal
		WHERE payment_intent_id = $1 AND tenant_id = $2 ORDER BY device_id, seq`, d.PaymentIntentID, d.tenantID)
	if err != nil {
		return nil, err
	}
	if ev.Journal, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (e JournalEvidence, err error) {
		var at int64
		err = r.Scan(&e.Type, &at, &e.EventID)
		e.At = time.Unix(at, 0).UTC().Format(time.RFC3339)
		return e, err
	}); err != nil {
		return nil, err
	}
	if receipt != "" {
		var sent, opened, customer *time.Time
		if err := s.pool.QueryRow(ctx, `SELECT max(delivered_at) FILTER (WHERE role = $2), max(opened_at) FILTER (WHERE role = $2), max(delivered_at) FILTER (WHERE role = $3)
			FROM nostr_deliveries WHERE event_id = $1`, receipt, forClaim, forCustomer).Scan(&sent, &opened, &customer); err != nil {
			return nil, err
		}
		ev.Receipt = &ReceiptEvidence{EventID: receipt, SentAt: stamp(sent), OpenedAt: stamp(opened), SentToCustomerAt: stamp(customer)}
	}
	if ev.Refunds, err = s.refundEvidence(ctx, d, canceled); err != nil {
		return nil, err
	}
	rows, err = s.pool.Query(ctx, `SELECT id, network_case_id, amount, status FROM disputes WHERE payment_intent_id = $1 AND id <> $2 ORDER BY created_at, id`, d.PaymentIntentID, d.ID)
	if err != nil {
		return nil, err
	}
	if ev.OtherDisputes, err = pgx.CollectRows(rows, pgx.RowToStructByPos[OtherDispute]); err != nil {
		return nil, err
	}
	if card != "" {
		var first, last *time.Time
		var e EarlierSales
		if err := s.pool.QueryRow(ctx, `SELECT count(*), min(captured_at), max(captured_at) FROM payment_intents p
			WHERE merchant_id = $1 AND pan_token = $2 AND captured_at < $3 AND status IN ($4, $5) AND NOT EXISTS (SELECT 1 FROM disputes x WHERE x.payment_intent_id = p.id)`,
			d.MerchantID, card, captured, StatusCaptured, StatusPartiallyRefunded).Scan(&e.Count, &first, &last); err != nil {
			return nil, err
		}
		if e.Count > 0 {
			e.FirstAt, e.LastAt = stamp(first), stamp(last)
			ev.EarlierSales = &e
		}
	}
	return ev, nil
}

func (s *Service) cardEvidence(ctx context.Context, d *Dispute, auth string) (*CardEvidence, error) {
	c := &CardEvidence{}
	var at time.Time
	err := s.pool.QueryRow(ctx, `SELECT created_at, COALESCE(entry_mode, ''), COALESCE(cvm, ''), chip, trim(terminal_id), COALESCE(rrn, ''), COALESCE(auth_code, ''),
			COALESCE(network_txn_id, ''), COALESCE(merchant_name, '')
		FROM authorizations WHERE tenant_id = $1 AND auth_id = $2`, d.tenantID, auth).
		Scan(&at, &c.EntryMode, &c.CVM, &c.ChipData, &c.TerminalID, &c.RRN, &c.AuthCode, &c.NetworkTxnID, &c.StatementName)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.AuthorizedAt = at.UTC().Format(time.RFC3339)
	c.AID, c.Cryptogram = cmp.Or(c.ChipData["84"], c.ChipData["4F"]), c.ChipData["9F26"]
	if n, err := strconv.ParseUint(c.ChipData["9F36"], 16, 16); err == nil {
		atc := int(n)
		c.ATC = &atc
	}
	return c, nil
}

func (s *Service) deviceEvidence(ctx context.Context, d *Dispute, card *CardEvidence) (*DeviceEvidence, error) {
	e := &DeviceEvidence{}
	var integrity []byte
	err := s.pool.QueryRow(ctx, `SELECT v.platform, COALESCE(v.model, ''), v.integrity FROM terminals t JOIN devices v ON v.id = t.device_id WHERE t.tenant_id = $1 AND t.id = $2`,
		d.tenantID, card.TerminalID).Scan(&e.Platform, &e.Model, &integrity)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil // a terminal of its own
	}
	if err != nil {
		return nil, err
	}
	var stored struct {
		Verdict map[string]any `json:"verdict"`
	}
	_ = json.Unmarshal(integrity, &stored)
	e.Integrity = stored.Verdict
	// The assessment of that very tap; its row is a few seconds older than the authorization.
	err = s.pool.QueryRow(ctx, `SELECT device_level FROM risk_assessments WHERE terminal_id = $1 AND payment_intent_id = $2 AND device_score IS NOT NULL
			AND created_at BETWEEN $3::timestamptz - interval '10 minutes' AND $3::timestamptz + interval '1 minute' ORDER BY created_at DESC LIMIT 1`,
		card.TerminalID, d.PaymentIntentID, card.AuthorizedAt).Scan(&e.RiskLevel)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	return e, nil
}

func (s *Service) refundEvidence(ctx context.Context, d *Dispute, canceled *time.Time) (*RefundEvidence, error) {
	rows, err := s.pool.Query(ctx, `SELECT r.id, r.amount, r.status, r.created_at, COALESCE(a.rrn, ''), COALESCE(a.auth_code, '') FROM refunds r
		LEFT JOIN authorizations a ON a.auth_id = r.auth_id
		WHERE r.tenant_id = $1 AND r.payment_intent_id = $2 AND r.status <> $3 ORDER BY r.created_at, r.id`, d.tenantID, d.PaymentIntentID, refundFailed)
	if err != nil {
		return nil, err
	}
	e := &RefundEvidence{AlreadyReturned: d.returned, CanceledAt: stamp(canceled)}
	e.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (x RefundedItem, err error) {
		var at time.Time
		err = r.Scan(&x.ID, &x.Amount, &x.Status, &at, &x.RRN, &x.AuthCode)
		x.CreatedAt = at.UTC().Format(time.RFC3339)
		if x.Status == refundSucceeded {
			e.AmountRefunded += x.Amount
		}
		return x, err
	})
	if err != nil || len(e.Items) == 0 && canceled == nil && d.returned == 0 {
		return nil, err
	}
	return e, nil
}

// ---------------------------------------------------------------- the shop's documents

// MaxDisputeFile is the largest document, and maxDisputeFiles how many a dispute takes.
const (
	MaxDisputeFile  = 4 << 20
	maxDisputeFiles = 5
)

// DisputeFileRetention is how long a document is kept after its dispute has ended: they show
// customers' names and addresses.
const DisputeFileRetention = 180 * 24 * time.Hour

// DisputeFile is a document the shop sent about a disputed sale.
type DisputeFile struct {
	ID          string `json:"id"`
	Object      string `json:"object"` // dispute_file
	ContentType string `json:"content_type"`
	Size        int    `json:"size"`
	SHA256      string `json:"sha256"`
	CreatedAt   string `json:"created_at"`
	Deleted     bool   `json:"deleted,omitempty"` // the content is gone: see DisputeFileRetention
}

// Name is what to call the file when it is saved.
func (f DisputeFile) Name() string {
	return f.ID + map[string]string{"application/pdf": ".pdf", "image/jpeg": ".jpg", "image/png": ".png"}[f.ContentType]
}

const disputeFileCols = `id, content_type, size, sha256, created_at, sealed IS NULL`

func scanDisputeFile(row pgx.Row) (DisputeFile, error) {
	f := DisputeFile{Object: "dispute_file"}
	var at time.Time
	err := row.Scan(&f.ID, &f.ContentType, &f.Size, &f.SHA256, &at, &f.Deleted)
	f.CreatedAt = at.UTC().Format(time.RFC3339)
	return f, err
}

func disputeFiles(ctx context.Context, q querier, disputeID string) ([]DisputeFile, error) {
	rows, err := q.Query(ctx, `SELECT `+disputeFileCols+` FROM dispute_files WHERE dispute_id = $1 ORDER BY created_at, id`, disputeID)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (DisputeFile, error) { return scanDisputeFile(r) })
	if out == nil {
		out = []DisputeFile{}
	}
	return out, err
}

// lockUnanswered locks a dispute the shop can still answer.
func lockUnanswered(ctx context.Context, tx pgx.Tx, tenantID, id string) error {
	var status string
	err := tx.QueryRow(ctx, `SELECT status FROM disputes WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenantID, id).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err == nil && status != DisputeEvidenceRequired {
		err = fmt.Errorf("%w: the dispute is %s", ErrConflict, status)
	}
	return err
}

// AddDisputeFile keeps a document for a dispute's answer: a PDF, a JPEG or a PNG, whatever its
// sender calls it. An answer that is saved but not sent takes it in.
func (s *Service) AddDisputeFile(ctx context.Context, tenantID, disputeID string, content []byte) (*DisputeFile, error) {
	if len(content) == 0 || len(content) > MaxDisputeFile {
		return nil, invalid("a file has from 1 byte to %d MiB", MaxDisputeFile>>20)
	}
	typ := http.DetectContentType(content)
	switch typ {
	case "application/pdf", "image/jpeg", "image/png":
	default:
		return nil, invalid("a file is a PDF, a JPEG or a PNG: send its bytes as the body")
	}
	if s.vault == nil {
		return nil, fmt.Errorf("%w: the vault is required to keep documents", ErrDisabled)
	}
	id, sum := ids.New("file"), sha256.Sum256(content)
	sealed, err := s.vault.SealSecret(ctx, tenantID, string(content), id)
	if err != nil {
		return nil, err
	}
	var f DisputeFile
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockUnanswered(ctx, tx, tenantID, disputeID); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM dispute_files WHERE dispute_id = $1`, disputeID).Scan(&n); err != nil {
			return err
		}
		if n >= maxDisputeFiles {
			return fmt.Errorf("%w: a dispute takes %d files", ErrConflict, maxDisputeFiles)
		}
		f, err = scanDisputeFile(tx.QueryRow(ctx, `INSERT INTO dispute_files (id, tenant_id, dispute_id, content_type, size, sha256, sealed) VALUES ($1, $2, $3, $4, $5, $6, $7)
			RETURNING `+disputeFileCols, id, tenantID, disputeID, typ, len(content), hex.EncodeToString(sum[:]), sealed))
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE disputes SET evidence = jsonb_set(evidence, '{files}', evidence->'files' || to_jsonb($2::text)) WHERE id = $1 AND evidence IS NOT NULL`, disputeID, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// ReadDisputeFile returns a document and its content.
func (s *Service) ReadDisputeFile(ctx context.Context, tenantID, disputeID, fileID string) (*DisputeFile, []byte, error) {
	var sealed *string
	row := s.pool.QueryRow(ctx, `SELECT sealed FROM dispute_files WHERE tenant_id = $1 AND dispute_id = $2 AND id = $3`, tenantID, disputeID, fileID)
	if err := row.Scan(&sealed); errors.Is(err, pgx.ErrNoRows) || err == nil && sealed == nil {
		return nil, nil, ErrNotFound
	} else if err != nil {
		return nil, nil, err
	}
	if s.vault == nil {
		return nil, nil, fmt.Errorf("%w: the vault is required to read documents", ErrDisabled)
	}
	content, err := s.vault.OpenSecret(ctx, *sealed, fileID)
	if err != nil {
		return nil, nil, err
	}
	f, err := scanDisputeFile(s.pool.QueryRow(ctx, `SELECT `+disputeFileCols+` FROM dispute_files WHERE id = $1`, fileID))
	if err != nil {
		return nil, nil, err
	}
	return &f, []byte(content), nil
}

// DeleteDisputeFile takes a document back, as long as the dispute has no answer.
func (s *Service) DeleteDisputeFile(ctx context.Context, tenantID, disputeID, fileID string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockUnanswered(ctx, tx, tenantID, disputeID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM dispute_files WHERE dispute_id = $1 AND id = $2`, disputeID, fileID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		_, err = tx.Exec(ctx, `UPDATE disputes SET evidence = jsonb_set(evidence, '{files}', (evidence->'files') - $2::text) WHERE id = $1 AND evidence IS NOT NULL`, disputeID, fileID)
		return err
	})
}

// PurgeDisputeFiles deletes the content of the documents whose disputes ended long ago.
func (s *Service) PurgeDisputeFiles(ctx context.Context, now time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE dispute_files f SET sealed = NULL FROM disputes d
		WHERE d.id = f.dispute_id AND f.sealed IS NOT NULL AND d.status IN ($1, $2, $3) AND d.updated_at < $4`,
		DisputeAccepted, DisputeWon, DisputeLost, now.Add(-DisputeFileRetention))
	return tag.RowsAffected(), err
}

// ---------------------------------------------------------------- the receipt's link

// ReceiptOpened notes that a sale's receipt was opened through its link: the receipt page signs a
// NIP-98 event with the link's key, which is nowhere else, and names the receipt, which it can only
// read with that key. Only the first time counts.
func (s *Service) ReceiptOpened(ctx context.Context, header string, body []byte) error {
	if s.receipts == nil {
		return fmt.Errorf("%w: receipts", ErrDisabled)
	}
	ev, err := mobileauth.ParseNIP98(header, http.MethodPost, s.receipts.ClaimBase+"/opened", body) // the time that counts is the server's
	if err != nil {
		return err
	}
	var in struct {
		Receipt string `json:"receipt"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return invalid("body: %v", err)
	}
	proof, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `UPDATE nostr_deliveries SET opened_at = now(), opened_proof = $4 WHERE event_id = $1 AND recipient = $2 AND role = $3 AND opened_at IS NULL`,
		in.Receipt, ev.PubKey, forClaim, proof)
	return err
}
