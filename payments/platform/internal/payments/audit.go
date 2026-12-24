package payments

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/metrics"
	"github.com/monolito123/Gooners/payments/platform/internal/receipts"
	"github.com/monolito123/Gooners/payments/platform/internal/signer"
	"github.com/monolito123/Gooners/payments/platform/internal/transparency"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// The audit trail is a hash chain: a row's hash covers the row and the hash of the row before. Every
// hour the hash of its last row is signed and published (docs/03 §6.3a), and the new rows are copied
// to WORM storage (auditexport.go): whoever controls the database can still change the rows of the
// running hour, but no older one without it showing.

var mAuditBroken = metrics.Default.Counter("goonerspay_audit_chain_failures_total", "Times the audit trail was found altered: its hash chain is broken, or lacks a row whose hash was published (runbook §6).")

// auditHeadAccepted is the action of a row that accepts that the trail lacks a published head.
const auditHeadAccepted = "audit.head_accepted"

// noHash is what the first row of the trail names as the hash before it.
var noHash = strings.Repeat("0", 64)

// An AuditLine is a row of the trail as its hash covers it: every field is the very text.
type AuditLine struct {
	Seq      int64  `json:"seq"`
	Salt     string `json:"salt,omitempty"` // random: the hash confirms no guess about the row. Rows from before migration 0042 have none
	PrevHash string `json:"prev_hash"`
	Hash     string `json:"hash"`
	TenantID string `json:"tenant_id"`
	Actor    string `json:"actor"`
	Action   string `json:"action"`
	Target   string `json:"target"`
	Detail   string `json:"detail"` // as PostgreSQL writes the JSONB; "null" when there is none
	At       string `json:"at"`     // UTC, to the microsecond
}

const auditLines = `SELECT seq, COALESCE(salt, ''), prev_hash, hash, COALESCE(tenant_id::text, ''), actor, action, target, COALESCE(detail::text, 'null'),
	to_char(at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') FROM ops_audit`

func (l *AuditLine) scan(rows pgx.Rows) error {
	return rows.Scan(&l.Seq, &l.Salt, &l.PrevHash, &l.Hash, &l.TenantID, &l.Actor, &l.Action, &l.Target, &l.Detail, &l.At)
}

// digest is what the row's hash must be: the SHA-256 of its fields one after the other, each as its
// length in bytes, ":" and itself. Without a salt, it is the one of the fields joined with "|".
func (l *AuditLine) digest() string {
	fields := []string{l.PrevHash, strconv.FormatInt(l.Seq, 10), l.TenantID, l.Actor, l.Action, l.Target, l.Detail, l.At}
	text := strings.Join(fields, "|")
	if l.Salt != "" {
		var b strings.Builder
		for _, f := range append([]string{l.Salt}, fields...) {
			fmt.Fprintf(&b, "%d:%s", len(f), f)
		}
		text = b.String()
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// auditHead is the last row of the audit trail's hash chain (nil when it is empty).
func (s *Service) auditHead(ctx context.Context) (*transparency.AuditHead, error) {
	h := &transparency.AuditHead{}
	err := s.pool.QueryRow(ctx, `SELECT seq, hash FROM ops_audit ORDER BY seq DESC LIMIT 1`).Scan(&h.Seq, &h.Head)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return h, err
}

// auditSince gives each the rows written after row after and before until, and returns the last one's
// place and hash. The chain must still have row after with this hash, and go on from there.
func (s *Service) auditSince(ctx context.Context, after int64, hash string, until time.Time, each func(*AuditLine)) (int64, string, error) {
	broken := func(seq int64) error {
		mAuditBroken.Inc()
		return fmt.Errorf("the audit trail was altered at row %d: run platform audit-verify (runbook §6)", seq)
	}
	rows, err := s.pool.Query(ctx, auditLines+` WHERE seq >= $1 AND seq <= LEAST($1 + 100000,
		COALESCE((SELECT max(seq) FROM ops_audit WHERE seq > $1 AND at < $2), $1)) ORDER BY seq`, after, until)
	if err != nil {
		return 0, "", err
	}
	defer rows.Close()
	last, known := after, after == 0
	for rows.Next() {
		var l AuditLine
		if err := l.scan(rows); err != nil {
			return 0, "", err
		}
		if l.Seq == after {
			if known = l.Hash == hash; !known {
				break
			}
			continue
		}
		if !known || l.Seq != last+1 || l.PrevHash != hash || l.Hash != l.digest() {
			return 0, "", broken(last + 1)
		}
		last, hash = l.Seq, l.Hash
		each(&l)
	}
	if err := rows.Err(); err != nil {
		return 0, "", err
	}
	if !known {
		return 0, "", broken(after)
	}
	return last, hash, nil
}

// PublishAuditHead signs the hash of the last row written before the running hour and queues it for
// everybody, unless it is out already. On the hour, it says nothing about when somebody did
// something. A trail that does not go on from the head before is not signed.
func (s *Service) PublishAuditHead(ctx context.Context, now time.Time) (*nostr.Event, error) {
	if s.transparency == nil {
		return nil, nil
	}
	var after int64
	hash, prev := noHash, ""
	err := s.pool.QueryRow(ctx, `SELECT seq, head, event_id FROM audit_heads ORDER BY seq DESC LIMIT 1`).Scan(&after, &hash, &prev)
	if errors.Is(err, pgx.ErrNoRows) { // rows without a salt are for the daily root alone
		err = s.pool.QueryRow(ctx, `SELECT seq, hash FROM ops_audit WHERE salt IS NULL ORDER BY seq DESC LIMIT 1`).Scan(&after, &hash)
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	last, hash, err := s.auditSince(ctx, after, hash, now.Truncate(time.Hour), func(*AuditLine) {})
	if err != nil || last == after {
		return nil, err
	}
	at := s.cfg.Now()
	expires := at.Add(transparency.AuditHeadLife)
	ev, err := transparency.AuditHeadEvent(hash, prev, s.cfg.RelayURL, at, expires)
	if err != nil {
		return nil, err
	}
	if err := signer.For(ctx, s.transparency).SignEvent(ev, nil); err != nil {
		return nil, fmt.Errorf("sign the audit head: %w", err)
	}
	if err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := s.keepEvent(ctx, tx, ev, "", "", "", s.everybody(&expires)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO audit_heads (seq, head, event_id) VALUES ($1, $2, $3)`, last, hash, ev.ID)
		return err
	}); err != nil {
		return nil, err
	}
	s.wakeNostr()
	return ev, nil
}

// everybody are the readers of the platform's relays, and of the mirrors that somebody else runs.
func (s *Service) everybody(expires *time.Time) []addressee {
	to := []addressee{{role: forEverybody, expires: expires}}
	for _, m := range s.cfg.RootMirrors {
		to = append(to, addressee{role: forEverybody, relays: []string{m}, expires: expires})
	}
	return to
}

// AuditCheck is what verifying the audit trail found.
type AuditCheck struct {
	Rows     int64          `json:"rows"`
	Head     string         `json:"head,omitempty"`
	Anchors  int            `json:"anchors"`           // published heads compared
	Relays   []RelayHeads   `json:"relays"`            // where they were read, besides the database
	Missing  []*nostr.Event `json:"missing,omitempty"` // heads the platform signed of rows the trail does not have
	Accepted int            `json:"accepted"`          // missing ones that an operator explained (AcceptAuditHeads)
	Problems []string       `json:"problems"`
}

// RelayHeads is how many of the published heads a relay gave.
type RelayHeads struct {
	URL   string `json:"url"`
	Heads int    `json:"heads"`
	Error string `json:"error,omitempty"`
}

// OK reports whether the chain holds and has every published head.
func (c *AuditCheck) OK() bool { return len(c.Problems) == 0 }

func (c *AuditCheck) problem(format string, a ...any) {
	if len(c.Problems) < 50 { // a rewritten trail has one in every row
		c.Problems = append(c.Problems, fmt.Sprintf(format, a...))
	}
}

// VerifyAuditChain walks the audit trail, recomputing each row's hash here and not in the database,
// and compares it with every head the platform published: an edit breaks the chain, and a chain
// rewritten to hide it lacks what was published. The heads come from the database, where somebody
// may have deleted some, and from the relays.
func (s *Service) VerifyAuditChain(ctx context.Context) (*AuditCheck, error) {
	c := &AuditCheck{Relays: []RelayHeads{}, Problems: []string{}}
	heads, err := s.publishedHeads(ctx, c)
	if err != nil {
		return nil, err
	}
	c.Anchors = len(heads)
	found, accepted := map[string]bool{}, map[string]bool{}
	for _, ev := range heads {
		found[transparency.AuditHeadIn(ev)] = false
	}

	rows, err := s.pool.Query(ctx, auditLines+` ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	prev, salted := noHash, false
	for rows.Next() {
		var l AuditLine
		if err := l.scan(rows); err != nil {
			return nil, err
		}
		c.Rows++
		switch {
		case l.Seq != c.Rows:
			c.problem("row %d is missing (the chain jumps to %d)", c.Rows, l.Seq)
			c.Rows = l.Seq
		case l.PrevHash != prev:
			c.problem("row %d does not follow row %d", l.Seq, l.Seq-1)
		}
		if l.Hash != l.digest() || salted && l.Salt == "" {
			c.problem("row %d was changed after it was written", l.Seq)
		}
		salted = salted || l.Salt != ""
		prev, c.Head = l.Hash, l.Hash
		if _, published := found[l.Hash]; published {
			found[l.Hash] = true
		}
		if l.Action == auditHeadAccepted {
			accepted[l.Target] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, ev := range heads {
		switch {
		case found[transparency.AuditHeadIn(ev)]:
		case accepted[ev.ID]:
			c.Accepted++
		default:
			c.Missing = append(c.Missing, ev)
		}
	}
	if len(c.Missing) > 0 {
		first := time.Unix(c.Missing[0].CreatedAt, 0).UTC().Format(time.RFC3339)
		c.problem("the trail lacks the rows of %d published heads, the first signed at %s: rows up to there were changed or removed", len(c.Missing), first)
	}
	if !c.OK() {
		mAuditBroken.Inc()
		s.log.Error("the audit trail was altered", "problems", c.Problems)
	}
	return c, nil
}

// publishedHeads are the events in which the platform published a head of the trail, oldest first:
// the copies in the database, which must be the platform's own, and what the relays hold.
func (s *Service) publishedHeads(ctx context.Context, c *AuditCheck) ([]*nostr.Event, error) {
	rows, err := s.pool.Query(ctx, `SELECT 'the root of ' || log_date, event FROM transparency_roots
		UNION ALL SELECT 'the head of row ' || h.seq, e.event FROM audit_heads h JOIN nostr_events e ON e.id = h.event_id`)
	if err != nil {
		return nil, err
	}
	all := map[string]*nostr.Event{}
	keep := func(evs ...*nostr.Event) {
		for _, ev := range evs {
			if transparency.AuditHeadIn(ev) != "" { // else a root from before the trail was in it
				all[ev.ID] = ev
			}
		}
	}
	var what string
	var ev *nostr.Event
	if _, err := pgx.ForEachRow(rows, []any{&what, &ev}, func() error {
		if ev.Verify() != nil || len(s.cfg.TransparencyKeys) > 0 && !slices.Contains(s.cfg.TransparencyKeys, ev.PubKey) {
			c.problem("%s in the database is not one the platform signed", what)
		} else {
			keep(ev)
		}
		ev = nil
		return nil
	}); err != nil {
		return nil, err
	}

	if len(s.cfg.TransparencyKeys) > 0 {
		c.Relays = append(c.Relays, s.auditRelays()...)
	}
	read := make([][]*nostr.Event, len(c.Relays))
	var wg sync.WaitGroup
	for i := range c.Relays {
		wg.Go(func() {
			r := &c.Relays[i]
			client := s.outside
			if s.publisher != nil && slices.Contains(s.publisher.Relays, r.URL) {
				client = s.publisher.Client
			}
			ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			evs, err := receipts.Read(ctx, client, r.URL, s.cfg.TransparencyKeys, transparency.KindRoot, transparency.KindAuditHead)
			if err != nil {
				r.Error = err.Error()
			}
			r.Heads, read[i] = len(evs), evs
		})
	}
	wg.Wait()
	for _, evs := range read {
		keep(evs...)
	}
	out := make([]*nostr.Event, 0, len(all))
	for _, ev := range all {
		out = append(out, ev)
	}
	slices.SortFunc(out, func(a, b *nostr.Event) int {
		return cmp.Or(cmp.Compare(a.CreatedAt, b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}

// auditRelays are the relays that get the heads.
func (s *Service) auditRelays() (out []RelayHeads) {
	if s.publisher != nil {
		for _, r := range s.publisher.Relays {
			out = append(out, RelayHeads{URL: r})
		}
	}
	for _, r := range s.cfg.RootMirrors {
		out = append(out, RelayHeads{URL: r})
	}
	return out
}

// AcceptAuditHeads records why the trail lacks rows whose heads were published: a restored backup is
// older than they are. The check goes on naming how many were accepted, but no longer fails for
// them. Each must be one that it finds missing now.
func (s *Service) AcceptAuditHeads(ctx context.Context, eventIDs []string, reason, actor string) error {
	if reason == "" {
		return invalid("a reason is required")
	}
	c, err := s.VerifyAuditChain(ctx)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		for _, id := range eventIDs {
			i := slices.IndexFunc(c.Missing, func(ev *nostr.Event) bool { return ev.ID == id })
			if i < 0 {
				return fmt.Errorf("%w: %s is not a published head that the trail lacks", ErrNotFound, id)
			}
			if err := audit(ctx, tx, PlatformTenant, actor, auditHeadAccepted, id, map[string]any{"reason": reason, "event": c.Missing[i]}); err != nil {
				return err
			}
		}
		return nil
	})
}
