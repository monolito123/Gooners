package payments

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"golang.org/x/text/unicode/norm"

	"github.com/monolito123/Gooners/payments/platform/internal/db"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// A payment link (docs/02 §4.8) is an address a shop sends to a customer, or prints. Who opens it
// sees what it is for and pays with Pix. Any number of customers pay the link of something that has a
// price. One that is paid once stands for what one customer owes: its address cannot be guessed.
//
// Nobody signs in to pay. So the page behind the address shows what the shop itself made public, a
// customer's payment is known only to who has its ID, and how many charges can be open is limited.

const (
	eventLinkPaid = "payment_link.paid"

	kindPaymentRequest = 7710
	kindPaymentLink    = 37710

	maxLinkTitle = 80 // characters
	maxLinkSlug  = 36 // before a number is added
	// maxLinkCharges is how many customers can be paying one link at a time.
	maxLinkCharges = 300
	// linkOnce is how long a link that is paid once can be, unless it says otherwise; linkLongest the
	// longest any link may set.
	linkOnce    = 7 * 24 * time.Hour
	linkLongest = 366 * 24 * time.Hour
	// signedLately is how far a phone's clock may be off when it signs for the public.
	signedLately = 10 * time.Minute
)

// ErrBusy is a link more customers are paying than it takes at a time.
var ErrBusy = errors.New("too many payments are open")

// PaymentLinkInput is a link as somebody asks for it.
type PaymentLinkInput struct {
	MerchantID string `json:"merchant_id"`
	Title      string `json:"title"`
	Amount     int64  `json:"amount"`
	SingleUse  bool   `json:"single_use"`
	ExpiresAt  string `json:"expires_at"` // RFC 3339
}

// PaymentLink is a payment link.
type PaymentLink struct {
	ID         string `json:"id"`
	Object     string `json:"object"`
	MerchantID string `json:"merchant_id"`
	// Status is open, paid (a link that is paid once), expired or closed.
	Status    string       `json:"status"`
	URL       string       `json:"url"`
	Title     string       `json:"title"`
	Amount    int64        `json:"amount"`
	Currency  string       `json:"currency"`
	SingleUse bool         `json:"single_use"`
	ExpiresAt string       `json:"expires_at,omitempty"`
	Payments  LinkPayments `json:"payments"`
	// Event is the link signed by a phone of the shop: kind 37710, or 7710 when it is paid once.
	Event     json.RawMessage `json:"event,omitempty"`
	CreatedBy string          `json:"created_by"`
	CreatedAt string          `json:"created_at"`
	ClosedAt  string          `json:"closed_at,omitempty"`

	tenantID string
	expires  *time.Time
}

// LinkPayments is what was paid through a link.
type LinkPayments struct {
	Count  int   `json:"count"`
	Amount int64 `json:"amount"`
	// Last is the last sale.
	Last string `json:"last_payment_intent_id,omitempty"`
}

// linkCols reads a link; $1 is the time.
const (
	linkCols = `l.id, l.tenant_id::text, l.merchant_id, CASE WHEN l.single_use AND p.n > 0 THEN 'paid' WHEN l.closed_at IS NOT NULL THEN 'closed' WHEN l.expires_at <= $1 THEN 'expired' ELSE 'open' END AS status,
	n.name, l.slug, l.title, l.amount, l.single_use, l.expires_at, p.n, p.amount, p.last, l.event, l.created_by, l.created_at, l.closed_at`
	linkFrom = ` FROM payment_links l JOIN merchant_names n ON n.merchant_id = l.merchant_id AND n.replaced_at IS NULL
	CROSS JOIN LATERAL (SELECT count(*) AS n, COALESCE(sum(amount_captured), 0)::bigint AS amount, COALESCE((array_agg(id ORDER BY captured_at DESC, id DESC))[1], '') AS last
		FROM payment_intents WHERE payment_link_id = l.id AND status IN ('captured', 'partially_refunded', 'refunded')) p`
)

func (s *Service) link(row pgx.Row) (*PaymentLink, error) {
	l := &PaymentLink{Object: "payment_link", Currency: s.cfg.Currency}
	var name, end string
	var created time.Time
	var closed *time.Time
	err := row.Scan(&l.ID, &l.tenantID, &l.MerchantID, &l.Status, &name, &end, &l.Title, &l.Amount, &l.SingleUse, &l.expires, &l.Payments.Count, &l.Payments.Amount, &l.Payments.Last,
		&l.Event, &l.CreatedBy, &created, &closed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	l.URL = s.cfg.LinkBase + "/" + name + "/" + end
	l.CreatedAt = created.UTC().Format(time.RFC3339)
	if l.expires != nil {
		l.ExpiresAt = l.expires.UTC().Format(time.RFC3339)
	}
	if closed != nil {
		l.ClosedAt = closed.UTC().Format(time.RFC3339)
	}
	return l, nil
}

// PaymentLink loads a link.
func (s *Service) PaymentLink(ctx context.Context, tenantID, id string) (*PaymentLink, error) {
	return s.link(s.pool.QueryRow(ctx, `SELECT `+linkCols+linkFrom+` WHERE l.tenant_id = $2 AND l.id = $3`, s.cfg.Now(), tenantID, id))
}

var linkStatuses = []string{"open", "paid", "expired", "closed"}

// PaymentLinks lists links, newest first.
func (s *Service) PaymentLinks(ctx context.Context, tenantID, merchantID, status, startingAfter string, limit int) ([]*PaymentLink, bool, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	if status != "" && !slices.Contains(linkStatuses, status) {
		return nil, false, invalid("status is %s", strings.Join(linkStatuses, ", "))
	}
	rows, err := s.pool.Query(ctx, `SELECT * FROM (SELECT `+linkCols+linkFrom+` WHERE l.tenant_id = $2 AND ($3 = '' OR l.merchant_id = $3)
			AND ($4 = '' OR (l.created_at, l.id) < (SELECT created_at, id FROM payment_links WHERE tenant_id = $2 AND id = $4))) x
		WHERE $5 = '' OR status = $5 ORDER BY created_at DESC, id DESC LIMIT $6`, s.cfg.Now(), tenantID, merchantID, startingAfter, status, limit+1)
	if err != nil {
		return nil, false, err
	}
	ls, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*PaymentLink, error) { return s.link(r) })
	if err != nil {
		return nil, false, err
	}
	if len(ls) > limit {
		return ls[:limit], true, nil
	}
	return ls, false, nil
}

// linksReady says whether links can be made and paid here.
func (s *Service) linksReady() error {
	switch {
	case s.pix == nil:
		return fmt.Errorf("%w: Pix PSP", ErrDisabled)
	case s.cfg.LinkBase == "":
		return fmt.Errorf("%w: the address of the payment pages (PAYMENT_LINK_BASE)", ErrDisabled)
	}
	return nil
}

// CreatePaymentLink makes a link. The shop's first one gives it its public name.
func (s *Service) CreatePaymentLink(ctx context.Context, tenantID string, in PaymentLinkInput, actor string) (*PaymentLink, error) {
	if err := s.linksReady(); err != nil {
		return nil, err
	}
	now := s.cfg.Now().UTC().Truncate(time.Second)
	title := strings.Join(strings.Fields(in.Title), " ")
	switch {
	case title == "" || utf8.RuneCountInString(title) > maxLinkTitle || strings.ContainsFunc(title, unicode.IsControl):
		return nil, invalid("title says what is paid for, in 1 to %d characters", maxLinkTitle)
	case in.Amount <= 0:
		return nil, invalid("amount must be a positive integer in centavos")
	case in.Amount > s.cfg.MaxPaymentAmount:
		return nil, invalid("amount is above the limit of %d centavos per payment", s.cfg.MaxPaymentAmount)
	}
	var expires *time.Time
	if in.ExpiresAt != "" {
		t, err := time.Parse(time.RFC3339, in.ExpiresAt)
		if err != nil || !t.After(now) || t.After(now.Add(linkLongest)) {
			return nil, invalid("expires_at is a time in the next 366 days (RFC 3339)")
		}
		t = t.UTC().Truncate(time.Second)
		expires = &t
	} else if in.SingleUse {
		t := now.Add(linkOnce)
		expires = &t
	}
	m, err := s.GetMerchant(ctx, tenantID, in.MerchantID)
	if err != nil {
		return nil, err
	}
	if err := requireActive(m); err != nil {
		return nil, err
	}
	id := ids.New("plink")
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := s.publicName(ctx, tx, m); err != nil {
			return err
		}
		for i := range 100 {
			end := numbered(cmp.Or(slug(title, maxLinkSlug), "item"), i)
			if in.SingleUse {
				end = unguessable(10)
			}
			tag, err := tx.Exec(ctx, `INSERT INTO payment_links (id, tenant_id, merchant_id, slug, title, amount, single_use, expires_at, created_by, created_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) ON CONFLICT (merchant_id, slug) DO NOTHING`, id, tenantID, m.ID, end, title, in.Amount, in.SingleUse, expires, actor, now)
			if err != nil || tag.RowsAffected() == 1 {
				return err
			}
		}
		return fmt.Errorf("%w: the shop has too many links with this title", ErrConflict)
	})
	if err != nil {
		return nil, err
	}
	return s.PaymentLink(ctx, tenantID, id)
}

// ClosePaymentLink ends a link: nobody can begin to pay it from now on. Who is paying at this moment
// may finish, unless it is a link that is paid once: its charge is taken back, or found paid.
func (s *Service) ClosePaymentLink(ctx context.Context, tenantID, id string) (*PaymentLink, error) {
	l, err := s.PaymentLink(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if l.Status == "paid" {
		return nil, fmt.Errorf("%w: the link was already paid", ErrConflict)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE payment_links SET closed_at = $3 WHERE tenant_id = $1 AND id = $2 AND closed_at IS NULL`, tenantID, id, s.cfg.Now()); err != nil {
		return nil, err
	}
	if l.SingleUse {
		pi, err := s.livePayment(ctx, l)
		if err == nil && pi.Status != StatusProcessing { // being opened this moment: PayLink takes it back
			err = s.cancelUnpaid(ctx, pi, "abandoned")
		}
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	return s.PaymentLink(ctx, tenantID, id)
}

// livePayment is the payment of a link that is paid once, open or paid.
func (s *Service) livePayment(ctx context.Context, l *PaymentLink) (*Intent, error) {
	return scanIntent(s.pool.QueryRow(ctx, `SELECT `+intentCols+` FROM payment_intents WHERE payment_link_id = $1 AND link_paid_once AND status NOT IN ('canceled', 'failed')`, l.ID))
}

// ---------------------------------------------------------------- signed by a phone of the shop

// Unsigned is what a phone of the shop signs of a link: a payment link for everybody to find (kind 37710)
// or, when it is paid once, a payment request (7710), which goes only where its address goes. root is the
// shop's root key. It takes only what the API says of a link, so that a phone makes the same.
func (l *PaymentLink) Unsigned(root string) (*nostr.Event, error) {
	content := map[string]any{"v": 1, "amount": map[string]any{"value": l.Amount, "currency": l.Currency, "exponent": 2}, "methods": []string{"pix"}, "checkout_url": l.URL}
	ev := &nostr.Event{}
	if l.SingleUse {
		ev.Kind, ev.Tags = kindPaymentRequest, [][]string{{"merchant", root}}
		content["request_id"], content["description"], content["expires_at"] = l.ID, l.Title, l.ExpiresAt
	} else {
		ev.Kind = kindPaymentLink
		ev.Tags = [][]string{{"d", l.URL[strings.LastIndexByte(l.URL, '/')+1:]}, {"title", l.Title}, {"price", fmt.Sprintf("%d.%02d", l.Amount/100, l.Amount%100), l.Currency}, {"merchant", root}}
		content["title"] = l.Title
	}
	if l.ExpiresAt != "" {
		at, err := time.Parse(time.RFC3339, l.ExpiresAt)
		if err != nil {
			return nil, err
		}
		ev.Tags = append(ev.Tags, []string{"expiration", strconv.FormatInt(at.Unix(), 10)})
	}
	var err error
	ev.Content, err = nostr.CanonicalJSON(content)
	return ev, err
}

// signedAs checks an event signed for the public: by key, a moment ago, saying exactly what want does.
func (s *Service) signedAs(ev, want *nostr.Event, key string) error {
	if err := ev.Verify(); err != nil {
		return invalid("event: %v", err)
	}
	now := s.cfg.Now()
	at := time.Unix(ev.CreatedAt, 0)
	switch {
	case ev.PubKey != key:
		return invalid("event: signed by another key")
	case at.Before(now.Add(-signedLately)) || at.After(now.Add(signedLately)):
		return invalid("event: created_at is not the time")
	case ev.Kind != want.Kind:
		return invalid("event: kind %d, want %d", ev.Kind, want.Kind)
	case ev.Content != want.Content:
		return invalid("event: its content must be %s", want.Content)
	case !slices.EqualFunc(ev.Tags, want.Tags, slices.Equal[[]string]):
		tags, _ := json.Marshal(want.Tags)
		return invalid("event: its tags must be %s", tags)
	}
	return nil
}

// SignPaymentLink keeps a link as a phone of the shop signed it. One that anybody may pay goes to the
// relays; one that is paid once can be read by who has its address.
func (s *Service) SignPaymentLink(ctx context.Context, tenantID, id, devicePub string, ev *nostr.Event) (*PaymentLink, error) {
	l, err := s.PaymentLink(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if l.Status != "open" {
		return nil, fmt.Errorf("%w: the link is %s", ErrConflict, l.Status)
	}
	m, err := s.GetMerchant(ctx, tenantID, l.MerchantID)
	if err != nil {
		return nil, err
	}
	want, err := l.Unsigned(m.rootPubHex)
	if err != nil {
		return nil, err
	}
	if err := s.signedAs(ev, want, devicePub); err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(ev)
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var held string
		if err := tx.QueryRow(ctx, `SELECT COALESCE(event->>'id', '') FROM payment_links WHERE id = $1 FOR UPDATE`, l.ID).Scan(&held); err != nil || held == ev.ID {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE payment_links SET event = $2 WHERE id = $1`, l.ID, raw); err != nil || l.SingleUse {
			return err
		}
		return s.keepEvent(ctx, tx, ev, tenantID, l.MerchantID, "", []addressee{{role: forEverybody}})
	})
	if err != nil {
		return nil, err
	}
	s.wakeNostr()
	return s.PaymentLink(ctx, tenantID, id)
}

// ---------------------------------------------------------------- what the customer sees

// Checkout is a link as its page shows it. Nothing in it is about anybody but the shop.
type Checkout struct {
	*PaymentLink
	Shop, CNPJ, City string
	// Receiver is whom the customer's bank names as the receiver of the Pix: the platform, whose key
	// it is.
	Receiver string
	Active   bool // the shop takes payments
}

// Price is the amount as people write it.
func (c *Checkout) Price() string { return reais(c.Amount) }

// Until is when the link ends, as people write it, if it does.
func (c *Checkout) Until() string {
	if c.expires == nil {
		return ""
	}
	return deadline(*c.expires)
}

// Checkout finds a link by the two parts of its address: the shop's name, or one it had before, and
// the link's own.
func (s *Service) Checkout(ctx context.Context, name, end string) (*Checkout, error) {
	var id, tenantID string
	err := s.pool.QueryRow(ctx, `SELECT l.id, l.tenant_id::text FROM merchant_names n JOIN payment_links l ON l.merchant_id = n.merchant_id
		WHERE n.name = $1 AND l.slug = $2 AND n.withdrawn_at IS NULL`, name, end).Scan(&id, &tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	l, err := s.PaymentLink(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	m, err := s.GetMerchant(ctx, tenantID, l.MerchantID)
	if err != nil {
		return nil, err
	}
	return &Checkout{PaymentLink: l, Shop: m.TradeName, CNPJ: m.publicDocument(), City: m.City, Receiver: s.cfg.ReportingName, Active: m.Status == MerchantActive && s.linksReady() == nil}, nil
}

// LinkPayment is a customer's payment through a link, as the page follows it.
type LinkPayment struct {
	ID string `json:"id"`
	// Status is opening (the bank has not answered yet), open, paid or over.
	Status string `json:"status"`
	Amount int64  `json:"amount"`
	BRCode string `json:"br_code,omitempty"`
	// ExpiresIn is how many seconds the code can still be paid: the customer's clock may be wrong.
	// Once they are over, an open payment is one the platform asks the bank about.
	ExpiresIn int64 `json:"expires_in,omitempty"`
	// ReceiptURL opens the signed receipt.
	ReceiptURL string `json:"receipt_url,omitempty"`
}

func (s *Service) linkPayment(pi *Intent) *LinkPayment {
	p := &LinkPayment{ID: pi.ID, Status: "over", Amount: pi.Amount}
	switch pi.Status {
	case StatusRequiresPaymentMethod, StatusProcessing:
		p.Status = "opening"
	case StatusRequiresAction:
		p.Status = "open"
		p.BRCode, _ = pi.NextAction["br_code"].(string)
		p.ExpiresIn = max(0, int64(pi.pixExpiresAt.Sub(s.cfg.Now()).Seconds()))
	case StatusCaptured, StatusPartiallyRefunded, StatusRefunded:
		p.Status, p.Amount = "paid", pi.AmountCaptured
		p.ReceiptURL, _ = pi.Receipt["claim_url"].(string)
	}
	return p
}

// PayLink begins a customer's payment. A link that is paid once has one charge at a time: whoever
// opens it gets the same code, so it cannot be paid twice.
func (s *Service) PayLink(ctx context.Context, name, end string) (*LinkPayment, error) {
	for again := false; ; again = true {
		c, err := s.Checkout(ctx, name, end)
		if err != nil {
			return nil, err
		}
		if c.Status != "open" || !c.Active {
			return nil, fmt.Errorf("%w: the link takes no payments", ErrConflict)
		}
		if !c.SingleUse {
			var open int
			if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM payment_intents WHERE payment_link_id = $1 AND status IN ($2, $3, $4) AND created_at > $5`,
				c.ID, StatusRequiresPaymentMethod, StatusProcessing, StatusRequiresAction, s.cfg.Now().Add(-s.cfg.PixExpiry)).Scan(&open); err != nil {
				return nil, err
			}
			if open >= maxLinkCharges {
				return nil, fmt.Errorf("%w: %d customers are paying this link", ErrBusy, open)
			}
		}
		pi, err := s.CreateIntent(ctx, c.tenantID, IntentInput{MerchantID: c.MerchantID, Amount: c.Amount, Channel: "pix", Description: c.Title, link: c.PaymentLink})
		if db.IsUniqueViolation(err) {
			if pi, err = s.livePayment(ctx, c.PaymentLink); errors.Is(err, ErrNotFound) && !again {
				continue // it ended in between
			}
		}
		if err != nil {
			return nil, err
		}
		if pi.Status == StatusRequiresPaymentMethod {
			paying, err := s.ConfirmPix(ctx, c.tenantID, pi.ID)
			switch {
			case err == nil:
				pi = paying
			case !errors.Is(err, ErrConflict): // a conflict: another request is opening it
				// Nobody saw a code of it, and who tries again gets a payment of their own.
				if err := s.endUnpaid(ctx, c.tenantID, pi.ID, "abandoned", false, StatusRequiresPaymentMethod); err != nil {
					s.log.Error("a payment of a link stays open", "payment_intent", pi.ID, "err", err)
				}
				return nil, err
			}
		}
		if c.SingleUse && pi.Status == StatusRequiresAction {
			// The shop may have closed the link while the bank was making the charge.
			if l, err := s.PaymentLink(ctx, c.tenantID, c.ID); err == nil && l.Status == "closed" {
				if err := s.cancelUnpaid(ctx, pi, "abandoned"); err != nil {
					return nil, err
				}
				return nil, fmt.Errorf("%w: the link takes no payments", ErrConflict)
			}
		}
		return s.linkPayment(pi), nil
	}
}

// LinkPayment is how a payment through the link at this address stands.
func (s *Service) LinkPayment(ctx context.Context, name, end, id string) (*LinkPayment, error) {
	pi, err := scanIntent(s.pool.QueryRow(ctx, `SELECT `+intentCols+` FROM payment_intents WHERE id = $1 AND payment_link_id IN
		(SELECT l.id FROM merchant_names n JOIN payment_links l ON l.merchant_id = n.merchant_id WHERE n.name = $2 AND l.slug = $3 AND n.withdrawn_at IS NULL)`, id, name, end))
	if err != nil {
		return nil, err
	}
	return s.linkPayment(pi), nil
}

// ---------------------------------------------------------------- addresses

// slug is s as part of an address: lower case without accents, its words joined by hyphens, cut
// after n characters.
func slug(s string, n int) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(strings.ToLower(s)) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
		case unicode.Is(unicode.Mn, r): // an accent, which now stands by itself
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String()[:min(n, b.Len())], "-")
}

// numbered is the i-th try at a name: cafe, cafe-2, cafe-3.
func numbered(s string, i int) string {
	if i == 0 {
		return s
	}
	return s + "-" + strconv.Itoa(i+1)
}

// unguessable is n random characters that are easy to read out: five bits each.
func unguessable(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return strings.ToLower(base32.NewEncoding("ABCDEFGHJKMNPQRSTVWXYZ0123456789").WithPadding(base32.NoPadding).EncodeToString(b)[:n])
}
