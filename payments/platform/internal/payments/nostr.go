package payments

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/receipts"
	"github.com/monolito123/Gooners/payments/platform/internal/trace"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// Everything the platform signs for Nostr, and every message it writes to a merchant (notices.go),
// is archived (nostr_events) and queued for each key that gets it (nostr_deliveries), in the
// transaction that makes it part of the books. RunNostr sends what is queued until enough relays
// have taken it: one that was down is caught up with, and a process that stops loses nothing
// (docs/03 §8.3 and §9).

// Whose copy of an event it is.
const (
	forEverybody = "public"   // the event itself, not wrapped
	forClaim     = "claim"    // the customer, by the one-time key in the receipt's QR code
	forCustomer  = "customer" // the customer, by a key of their own
	forMerchant  = "merchant" // the merchant's root key
	forDevice    = "device"   // one of the merchant's phones
)

type addressee struct {
	role, key string
	relays    []string   // empty: the platform's
	expires   *time.Time // when relays may drop the copy
}

const (
	// signedBack is how far back the platform dates what it signs. An event about something
	// older carries today's date and says in its content when it happened: the signer refuses
	// dates over three days back.
	signedBack = 48 * time.Hour
	// maxEventSize is what relays take (docs/03 §8.2).
	maxEventSize = 64 << 10
	nostrBatch   = 100
	nostrMaxAge  = 72 * time.Hour
)

var nostrRetries = []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour, 3 * time.Hour}

// saleCopies are the copies of a sale's receipt, and of every later change to the sale.
func saleCopies(claimKey string, claimUntil time.Time, customer, merchant string) []addressee {
	return []addressee{{role: forClaim, key: claimKey, expires: &claimUntil}, {role: forCustomer, key: customer}, {role: forMerchant, key: merchant}}
}

// privateKey is the key a merchant's private copies are wrapped to: its root key, unless that was
// reported compromised (rootkeys.go).
func (m *Merchant) privateKey() string {
	if m.PayoutsFrozen != nil && m.PayoutsFrozen.Reason == FrozenRootCompromised {
		return ""
	}
	return m.rootPubHex
}

// keepEvent archives an event the platform signed and queues a copy for each addressee that has a
// key. Call wakeNostr once tx has committed.
func (s *Service) keepEvent(ctx context.Context, tx pgx.Tx, ev *nostr.Event, tenantID, merchantID, paymentIntentID string, to []addressee) error {
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO nostr_events (id, kind, tenant_id, merchant_id, payment_intent_id, event)
		VALUES ($1, $2, NULLIF($3, '')::uuid, NULLIF($4, ''), NULLIF($5, ''), $6)`, ev.ID, ev.Kind, tenantID, merchantID, paymentIntentID, raw); err != nil {
		return err
	}
	for _, a := range to {
		// Without relays the platform sends nothing; but the operators' commands, which know of
		// no relays, leave their messages to merchants for it to send.
		if a.key == "" && a.role != forEverybody || s.publisher == nil && a.role != forNotice {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO nostr_deliveries (event_id, tenant_id, role, recipient, relays, expires_at, traceparent)
			VALUES ($1, NULLIF($2, '')::uuid, $3, $4, $5, $6, NULLIF($7, '')) ON CONFLICT DO NOTHING`,
			ev.ID, tenantID, a.role, a.key, append([]string{}, a.relays...), a.expires, trace.Traceparent(ctx)); err != nil {
			return err
		}
	}
	return nil
}

// wakeNostr has this process send what was just queued now, not at the next tick: a customer is
// about to scan the receipt's code.
func (s *Service) wakeNostr() {
	select {
	case s.nostrDue <- struct{}{}:
	default:
	}
}

// RunNostr signs what waits for a signature and sends what is due, until ctx ends. Every replica
// runs it, each taking its own share. Relays that somebody named have a loop of their own: one
// that hangs does not hold up a receipt.
func (s *Service) RunNostr(ctx context.Context) {
	if s.inbox != nil && s.publisher != nil {
		if err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { _, err := s.keepProfile(ctx, tx); return err }); err != nil && ctx.Err() == nil {
			s.log.Error("nostr: the inbox profile", "err", err)
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		var rest time.Time // after a signature the signer did not give
		s.everySecond(ctx, s.nostrDue, func() (bool, error) {
			var failed error
			if time.Now().After(rest) {
				if _, failed = s.signAdjustments(ctx); failed != nil {
					rest = time.Now().Add(30 * time.Second)
				}
			}
			n, err := s.sendDue(ctx, true)
			return n == nostrBatch, errors.Join(failed, err)
		})
	})
	wg.Go(func() {
		s.everySecond(ctx, nil, func() (bool, error) {
			n, err := s.sendDue(ctx, false)
			return n == nostrBatch, err
		})
	})
	wg.Wait()
}

func (s *Service) everySecond(ctx context.Context, wake <-chan struct{}, pass func() (more bool, err error)) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		more, err := pass()
		if err != nil && ctx.Err() == nil {
			s.log.Error("nostr", "err", err)
		}
		if more && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-wake:
		}
	}
}

// SendNostr is one pass of RunNostr: it signs and sends what is due now.
func (s *Service) SendNostr(ctx context.Context) error {
	for {
		signed, err := s.signAdjustments(ctx)
		if err != nil {
			return err
		}
		own, err := s.sendDue(ctx, true)
		if err != nil {
			return err
		}
		named, err := s.sendDue(ctx, false)
		if err != nil || signed+own+named == 0 {
			return err
		}
	}
}

// signAdjustments signs what went back of sales, and what came back (kind 7712), for whoever got
// the sale's receipt. It returns how many it signed.
func (s *Service) signAdjustments(ctx context.Context) (int, error) {
	if s.receipts == nil {
		return 0, nil
	}
	n := 0
	now := s.cfg.Now()
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		type row struct {
			tenant, merchant, subject, claimURL, customer, root string
			claimUntil                                          time.Time
			receipts.Adjustment
		}
		rows, err := tx.Query(ctx, `SELECT a.id, a.tenant_id::text, a.merchant_id, a.subject, COALESCE(p.receipt_claim_url, ''), COALESCE(p.receipt_recipient, ''),
				CASE WHEN m.payouts_frozen_reason = $1 THEN '' ELSE COALESCE(m.root_pubkey, '') END,
				COALESCE((SELECT expires_at FROM nostr_deliveries WHERE event_id = p.receipt_event_id AND role = 'claim'), p.captured_at + interval '90 days'),
				a.type, a.payment_intent_id, p.receipt_event_id, COALESCE(m.root_pubkey, ''), a.amount, p.currency, COALESCE(a.reason, ''), a.occurred_at
			FROM adjustments a JOIN payment_intents p ON p.id = a.payment_intent_id JOIN merchants m ON m.id = a.merchant_id
			WHERE a.event_id IS NULL AND p.receipt_event_id IS NOT NULL
			ORDER BY a.occurred_at, a.id LIMIT 50 FOR UPDATE OF a SKIP LOCKED`, FrozenRootCompromised)
		if err != nil {
			return err
		}
		todo, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (x row, err error) {
			return x, r.Scan(&x.ID, &x.tenant, &x.merchant, &x.subject, &x.claimURL, &x.customer, &x.root, &x.claimUntil,
				&x.Type, &x.PaymentIntentID, &x.ReceiptEventID, &x.MerchantRootPub, &x.Amount, &x.Currency, &x.Reason, &x.ProcessedAt)
		})
		if err != nil {
			return err
		}
		for _, x := range todo {
			x.RefundID, _ = strings.CutPrefix(x.subject, adjRefund+":")
			if x.RefundID == x.subject {
				x.RefundID = ""
			}
			x.RelayURL, x.CreatedAt = s.cfg.RelayURL, now
			ev, err := receipts.BuildAdjustment(x.Adjustment)
			if err != nil {
				return fmt.Errorf("adjustment %s: %w", x.ID, err)
			}
			if err := s.receipts.Author.SignEvent(ev, nil); err != nil {
				return fmt.Errorf("sign adjustment %s: %w", x.ID, err)
			}
			claimKey := ""
			if x.claimURL != "" && now.Before(x.claimUntil) {
				if claimKey, err = receipts.ClaimKey(x.claimURL); err != nil {
					return fmt.Errorf("claim key of payment %s: %w", x.PaymentIntentID, err)
				}
			}
			if err := s.keepEvent(ctx, tx, ev, x.tenant, x.merchant, x.PaymentIntentID, saleCopies(claimKey, x.claimUntil, x.customer, x.root)); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE adjustments SET event_id = $2 WHERE id = $1`, x.ID, ev.ID); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	return n, err
}

// A delivery is one copy on its way.
type delivery struct {
	id        int64
	role      string
	recipient string
	relays    []string
	expires   *time.Time
	attempts  int
	ev, wrap  *nostr.Event
	made      bool // the wrap is new
	err       error
	queued    time.Time
	start     time.Time // of this attempt
	trace     string    // of the request that queued it
}

// errUndeliverable is a copy no relay will ever take.
var errUndeliverable = errors.New("cannot be sent")

// sendDue sends the copies that are due now, to the platform's relays or to those somebody named,
// and returns how many it tried.
func (s *Service) sendDue(ctx context.Context, platforms bool) (int, error) {
	if s.publisher == nil {
		return 0, nil
	}
	// Each is this process's for a minute; one it does not get to is another's then.
	rows, err := s.pool.Query(ctx, `WITH due AS MATERIALIZED (SELECT id FROM nostr_deliveries
			WHERE delivered_at IS NULL AND abandoned_at IS NULL AND next_at <= now() AND (relays = '{}') = $1 ORDER BY next_at, id LIMIT $2 FOR UPDATE SKIP LOCKED)
		UPDATE nostr_deliveries d SET attempts = d.attempts + 1, next_at = now() + interval '1 minute' FROM due, nostr_events e
		WHERE d.id = due.id AND e.id = d.event_id RETURNING d.id, d.role, d.recipient, d.relays, d.expires_at, d.attempts, e.event, d.wrap, d.queued_at, COALESCE(d.traceparent, '')`, platforms, nostrBatch)
	if err != nil {
		return 0, err
	}
	todo, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*delivery, error) {
		d := &delivery{start: time.Now()}
		return d, r.Scan(&d.id, &d.role, &d.recipient, &d.relays, &d.expires, &d.attempts, &d.ev, &d.wrap, &d.queued, &d.trace)
	})
	if err != nil || len(todo) == 0 {
		return 0, err
	}
	s.wrapAll(todo)
	if err := s.keepWraps(ctx, todo); err != nil {
		return len(todo), err
	}
	// Each set of relays gets its copies in one go, and what arrived there is recorded without
	// waiting for the others.
	var unwrapped []*delivery
	groups := map[string][]*delivery{}
	for _, d := range todo {
		if d.err != nil {
			unwrapped = append(unwrapped, d)
			continue
		}
		k := strings.Join(d.relays, " ")
		groups[k] = append(groups[k], d)
	}
	errs := make(chan error, len(groups)+1)
	errs <- s.settleDeliveries(ctx, unwrapped)
	for _, g := range groups {
		go func() {
			p := s.publisher
			if len(g[0].relays) > 0 {
				p = &receipts.Publisher{Relays: g[0].relays, MinAcks: 1, Timeout: p.Timeout, Client: s.outside, Login: s.inbox}
			}
			evs := make([]*nostr.Event, len(g))
			for i, d := range g {
				evs[i] = cmp.Or(d.wrap, d.ev)
			}
			for i, err := range p.Publish(ctx, evs...) {
				g[i].err = err
			}
			errs <- s.settleDeliveries(ctx, g)
		}()
	}
	for range len(groups) + 1 {
		err = errors.Join(err, <-errs)
	}
	return len(todo), err
}

// wrapAll gift-wraps the copies that are not wrapped yet.
func (s *Service) wrapAll(todo []*delivery) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8) // a remote signer answers several at a time
	for _, d := range todo {
		if d.role == forEverybody || d.wrap != nil {
			continue
		}
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			d.wrap, d.err = s.wrap(d)
			d.made = d.err == nil
		})
	}
	wg.Wait()
}

func (s *Service) wrap(d *delivery) (*nostr.Event, error) {
	o := nostr.WrapOptions{} // dated like the event
	if now := s.cfg.Now(); now.Sub(time.Unix(d.ev.CreatedAt, 0)) > signedBack {
		o.SealAt, o.WrapAt = now.Unix(), now.Unix()
	}
	if d.expires != nil {
		o.WrapTags = [][]string{{"expiration", strconv.FormatInt(d.expires.Unix(), 10)}}
	}
	var w *nostr.Event
	var err error
	switch {
	case d.ev.Kind == kindMessage && s.inbox == nil:
		return nil, errors.New("this process has no inbox signer")
	case d.ev.Kind == kindMessage:
		o.SealAt, o.WrapAt = s.sometime(), s.sometime()
		_, w, err = nostr.WrapMessage(d.ev, s.inbox, d.recipient, o)
	case s.receipts == nil:
		return nil, errors.New("this process has no receipts signer")
	case d.ev.PubKey != s.receipts.Author.Public():
		return nil, fmt.Errorf("%w: an earlier receipts key signed it", errUndeliverable)
	default:
		_, w, err = nostr.Wrap(d.ev, s.receipts.Author, d.recipient, o)
	}
	if err != nil && !errors.Is(err, nostr.ErrTooLong) {
		return nil, err
	}
	if err == nil {
		b, _ := json.Marshal(w)
		if len(b) <= maxEventSize {
			return w, nil
		}
	}
	mTooLarge.Inc()
	return nil, fmt.Errorf("%w: larger than relays take", errUndeliverable)
}

// keepWraps stores the new wraps before they are sent, so that a retry sends the same ones.
func (s *Service) keepWraps(ctx context.Context, todo []*delivery) error {
	b := &pgx.Batch{}
	for _, d := range todo {
		if d.made {
			b.Queue(`UPDATE nostr_deliveries SET wrap = $2, wrap_id = $3 WHERE id = $1`, d.id, d.wrap, d.wrap.ID)
		}
	}
	if b.Len() == 0 {
		return nil
	}
	return s.pool.SendBatch(ctx, b).Close()
}

// settleDeliveries records what arrived, and when to try the rest again.
func (s *Service) settleDeliveries(ctx context.Context, todo []*delivery) error {
	var arrived, waiting []int64
	var why []string
	var waits []float64
	var hopeless []bool
	var last error
	for _, d := range todo {
		failed := ""
		if d.err != nil {
			failed = "too few relays took it"
			if errors.Is(d.err, errUndeliverable) {
				failed = "no relay will ever take it"
			}
		}
		trace.Queued(d.trace, "relays "+strconv.Itoa(d.ev.Kind), trace.Client, d.queued, d.start, failed, "goonerspay.event", d.ev.ID, "goonerspay.copy", d.role, "goonerspay.attempt", d.attempts)
		if d.err == nil {
			if d.ev.Kind == receipts.KindReceipt && len(d.relays) == 0 {
				mReceipt.Observe(time.Since(d.queued).Seconds())
			}
			arrived = append(arrived, d.id)
			continue
		}
		waiting, why, last = append(waiting, d.id), append(why, d.err.Error()), d.err
		waits = append(waits, nostrRetries[min(d.attempts, len(nostrRetries))-1].Seconds())
		hopeless = append(hopeless, errors.Is(d.err, errUndeliverable))
	}
	if len(arrived) > 0 {
		if _, err := s.pool.Exec(ctx, `UPDATE nostr_deliveries SET delivered_at = now(), wrap = NULL, last_error = NULL WHERE id = ANY($1)`, arrived); err != nil {
			return err
		}
	}
	if len(waiting) == 0 {
		return nil
	}
	s.log.Warn("nostr: copies not delivered", "count", len(waiting), "last", last)
	_, err := s.pool.Exec(ctx, `UPDATE nostr_deliveries d SET last_error = x.why, next_at = now() + make_interval(secs => x.wait),
			abandoned_at = CASE WHEN x.hopeless OR d.queued_at < now() - make_interval(secs => $5) OR d.expires_at < now() THEN now() END
		FROM unnest($1::bigint[], $2::text[], $3::float8[], $4::bool[]) AS x (id, why, wait, hopeless) WHERE d.id = x.id`,
		waiting, why, waits, hopeless, nostrMaxAge.Seconds())
	return err
}

// Republish sends the events and messages of a period again, to everybody who gets one: relays lost them,
// or were down for longer than a copy is retried. kind 0 is every kind. It returns how many copies
// are on their way.
func (s *Service) Republish(ctx context.Context, since, until time.Time, kind int, reason, actor string) (int64, error) {
	if reason == "" {
		return 0, invalid("a reason is required")
	}
	if !since.Before(until) {
		return 0, invalid("the period ends before it begins")
	}
	var n int64
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE nostr_deliveries d SET delivered_at = NULL, abandoned_at = NULL, last_error = NULL, attempts = 0, queued_at = now(), next_at = now()
			FROM nostr_events e WHERE e.id = d.event_id AND e.created_at >= $1 AND e.created_at < $2 AND ($3 = 0 OR e.kind = $3) AND (d.expires_at IS NULL OR d.expires_at > now())`,
			since, until, kind)
		if err != nil {
			return err
		}
		n = tag.RowsAffected()
		return audit(ctx, tx, PlatformTenant, actor, "nostr.republished", "", map[string]any{"since": since, "until": until, "kind": kind, "copies": n, "reason": reason})
	})
	return n, err
}

// PurgeNostrDeliveries forgets who got what once relays have dropped it too (docs/03 §8.2). What the
// platform signed stays in the archive; its messages to merchants go as well.
func (s *Service) PurgeNostrDeliveries(ctx context.Context, now time.Time) (int64, error) {
	old := now.AddDate(0, -13, 0)
	tag, err := s.pool.Exec(ctx, `DELETE FROM nostr_deliveries WHERE queued_at < $1`, old)
	if err != nil {
		return 0, err
	}
	_, err = s.pool.Exec(ctx, `DELETE FROM nostr_events e WHERE kind = 14 AND created_at < $1 AND NOT EXISTS (SELECT 1 FROM nostr_deliveries WHERE event_id = e.id)`, old)
	return tag.RowsAffected(), err
}

// A SignedReceipt is a sale's receipt, and what changed the sale since, as the platform signed them.
type SignedReceipt struct {
	Object          string         `json:"object"`
	PaymentIntentID string         `json:"payment_intent_id"`
	Receipt         *nostr.Event   `json:"receipt"`
	Adjustments     []*nostr.Event `json:"adjustments"`
}

// GetReceipt returns a sale's signed receipt and adjustments, from the archive.
func (s *Service) GetReceipt(ctx context.Context, tenantID, paymentIntentID string) (*SignedReceipt, error) {
	rows, err := s.pool.Query(ctx, `SELECT e.event FROM nostr_events e LEFT JOIN adjustments a ON a.event_id = e.id
		WHERE e.tenant_id = $1 AND e.payment_intent_id = $2 AND e.kind = ANY($3) ORDER BY a.occurred_at, a.id`,
		tenantID, paymentIntentID, []int{receipts.KindReceipt, receipts.KindAdjustment})
	if err != nil {
		return nil, err
	}
	evs, err := pgx.CollectRows(rows, pgx.RowTo[*nostr.Event])
	if err != nil {
		return nil, err
	}
	out := &SignedReceipt{Object: "receipt", PaymentIntentID: paymentIntentID, Adjustments: []*nostr.Event{}}
	for _, ev := range evs {
		if ev.Kind == receipts.KindReceipt {
			out.Receipt = ev
		} else {
			out.Adjustments = append(out.Adjustments, ev)
		}
	}
	if out.Receipt == nil {
		return nil, ErrNotFound
	}
	return out, nil
}
