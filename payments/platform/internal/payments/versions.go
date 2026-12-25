package payments

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/metrics"
)

// The kill switch (docs/05 §2.4): operations stop a version of a merchant app, or of a card
// SDK inside it, wherever it is installed. Phones say what they run in GoonersPay-App
// ("android/142 acme-mpoc/2.3.1"). A modified app can lie there; Play Integrity and App Attest
// are what refuse one, and Play's own versionCode is checked too.

// What a stopped version loses.
const (
	BlockCard   = "no_card" // card sales; Pix, refunds and the rest go on
	BlockUpdate = "update"  // everything but finishing a sale under way, until the app is updated
)

var (
	// ErrUpdateRequired refuses a version of the app that has to be updated.
	ErrUpdateRequired = errors.New("this version of the app was stopped")
	// ErrCardVersionBlocked refuses card sales in a version that may not take them.
	ErrCardVersionBlocked = errors.New("card sales are off in this version of the app")
)

var mVersionRefused = metrics.Default.Counter("goonerspay_app_version_refusals_total", "Requests refused because their app or card SDK version was stopped.", "component", "effect")

// blocksTTL is how long a replica trusts the blocks it read: a new one is in force on every
// replica within it.
const blocksTTL = 15 * time.Second

var (
	componentName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
	versionNumber = regexp.MustCompile(`^\d{1,9}(\.\d{1,9}){0,3}$`)
)

// component is one product a phone runs: its app (android or ios, by build number) or a card SDK.
type component struct{ name, version string }

// clientComponents reads GoonersPay-App. An app that does not say what it runs, or not in a
// way that can be read, gives none.
func clientComponents(header string) []component {
	fields := strings.Fields(header)
	if len(fields) == 0 || len(fields) > 5 {
		return nil
	}
	out := make([]component, 0, len(fields))
	for _, f := range fields {
		name, version, _ := strings.Cut(f, "/")
		if !componentName.MatchString(name) || !versionNumber.MatchString(version) {
			return nil
		}
		out = append(out, component{name, version})
	}
	if out[0].name != "android" && out[0].name != "ios" {
		return nil
	}
	return out
}

// compareVersions orders dotted numbers: 9 < 10, 2.3 < 2.3.1, 2.3 = 2.3.0.
func compareVersions(a, b string) int {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := range max(len(x), len(y)) {
		var n, m int
		if i < len(x) {
			n, _ = strconv.Atoi(x[i])
		}
		if i < len(y) {
			m, _ = strconv.Atoi(y[i])
		}
		if c := cmp.Compare(n, m); c != 0 {
			return c
		}
	}
	return 0
}

// VersionBlock stops the versions from From to To of a component, both included. Without From
// it starts at the first version; without To it takes in every later one.
type VersionBlock struct {
	ID         string `json:"id"`
	Component  string `json:"component"` // android, ios, or a card SDK's name
	From       string `json:"from,omitempty"`
	To         string `json:"to,omitempty"`
	Effect     string `json:"effect"` // no_card or update
	Reason     string `json:"reason"`
	BlockedBy  string `json:"blocked_by"`
	BlockedAt  string `json:"blocked_at"`
	LiftedBy   string `json:"lifted_by,omitempty"`
	LiftedAt   string `json:"lifted_at,omitempty"`
	LiftedNote string `json:"lifted_note,omitempty"`
	Phones     int64  `json:"phones"` // active phones that ran it at their last login
}

func (b *VersionBlock) covers(version string) bool {
	return (b.From == "" || compareVersions(version, b.From) >= 0) && (b.To == "" || compareVersions(version, b.To) <= 0)
}

// stops reports the component of a phone that the block stops, "" for none. A phone that did
// not say what it runs counts as older than every version.
func (b *VersionBlock) stops(running []component) string {
	if len(running) == 0 && b.covers("0") {
		return "unknown/0"
	}
	for _, c := range running {
		if c.name == b.Component && b.covers(c.version) {
			return c.name + "/" + c.version
		}
	}
	return ""
}

type blockCache struct {
	mu   sync.Mutex
	at   time.Time
	list []VersionBlock
}

// blocksInForce are the blocks no operator lifted, at most blocksTTL old.
func (s *Service) blocksInForce(ctx context.Context) ([]VersionBlock, error) {
	s.blocks.mu.Lock()
	defer s.blocks.mu.Unlock()
	now := s.cfg.Now()
	if !s.blocks.at.IsZero() && now.Sub(s.blocks.at).Abs() < blocksTTL {
		return s.blocks.list, nil
	}
	l, err := s.queryBlocks(ctx, `WHERE lifted_at IS NULL`)
	if err != nil {
		return nil, err
	}
	s.blocks.list, s.blocks.at = l, now
	return l, nil
}

func (s *Service) forgetBlocks() {
	s.blocks.mu.Lock()
	s.blocks.at = time.Time{}
	s.blocks.mu.Unlock()
}

func (s *Service) queryBlocks(ctx context.Context, where string, args ...any) ([]VersionBlock, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, component, COALESCE(from_version, ''), COALESCE(to_version, ''), effect, reason, blocked_by, blocked_at,
		COALESCE(lifted_by, ''), lifted_at, COALESCE(lifted_note, '') FROM version_blocks `+where+` ORDER BY blocked_at DESC, id DESC LIMIT 200`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (VersionBlock, error) {
		var b VersionBlock
		var blocked time.Time
		var lifted *time.Time
		err := row.Scan(&b.ID, &b.Component, &b.From, &b.To, &b.Effect, &b.Reason, &b.BlockedBy, &blocked, &b.LiftedBy, &lifted, &b.LiftedNote)
		b.BlockedAt = blocked.UTC().Format(time.RFC3339)
		if lifted != nil {
			b.LiftedAt = lifted.UTC().Format(time.RFC3339)
		}
		return b, err
	})
}

// CheckClient refuses a phone whose app operations stopped and, for a card sale, one that may
// not take cards. header is its GoonersPay-App.
func (s *Service) CheckClient(ctx context.Context, header string, card bool) error {
	l, err := s.blocksInForce(ctx)
	if err != nil {
		return err
	}
	var refused error
	running := clientComponents(header)
	for i := range l {
		b := &l[i]
		if b.Effect == BlockCard && (!card || refused != nil) {
			continue
		}
		if what := b.stops(running); what != "" {
			if b.Effect == BlockUpdate {
				mVersionRefused.Inc(b.Component, b.Effect)
				return fmt.Errorf("%w: update the app to go on (%s)", ErrUpdateRequired, what)
			}
			refused = fmt.Errorf("%w (%s): update the app, or take the payment by Pix", ErrCardVersionBlocked, what)
			mVersionRefused.Inc(b.Component, b.Effect)
		}
	}
	return refused
}

// RestrictNoCard tells an app at login that it may not take cards.
const RestrictNoCard = "no_card"

// restrictions are what a phone may not do for its version, for its login's answer.
func (s *Service) restrictions(ctx context.Context, header string) ([]string, error) {
	switch err := s.CheckClient(ctx, header, true); {
	case errors.Is(err, ErrCardVersionBlocked):
		return []string{RestrictNoCard}, nil
	default:
		return nil, err
	}
}

// AppVersion is how many active phones run a version of an app or card SDK.
type AppVersion struct {
	Component string `json:"component"` // "" for phones that never said
	Version   string `json:"version"`
	Phones    int64  `json:"phones"`
	LastSeen  string `json:"last_seen,omitempty"`
}

// versionsWindow is how long after its last login a phone still counts as running a version.
const versionsWindow = 30 * 24 * time.Hour

// phoneVersions are the active phones by what they run, as their logins in the last 30 days said.
func (s *Service) phoneVersions(ctx context.Context) (map[string]int64, map[string]time.Time, error) {
	rows, err := s.pool.Query(ctx, `SELECT COALESCE(app_versions, ''), count(*), max(app_seen_at) FROM devices
		WHERE status = 'active' AND app_seen_at > $1 GROUP BY 1`, s.cfg.Now().Add(-versionsWindow))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	n, seen := map[string]int64{}, map[string]time.Time{}
	for rows.Next() {
		var header string
		var c int64
		var at time.Time
		if err := rows.Scan(&header, &c, &at); err != nil {
			return nil, nil, err
		}
		n[header], seen[header] = c, at
	}
	return n, seen, rows.Err()
}

// AppVersions lists the versions in use, newest first within each component.
func (s *Service) AppVersions(ctx context.Context) ([]AppVersion, error) {
	phones, seen, err := s.phoneVersions(ctx)
	if err != nil {
		return nil, err
	}
	n, last := map[component]int64{}, map[component]time.Time{}
	for header, c := range phones {
		running := clientComponents(header)
		if len(running) == 0 {
			running = []component{{}}
		}
		for _, r := range running {
			n[r] += c
			if seen[header].After(last[r]) {
				last[r] = seen[header]
			}
		}
	}
	out := make([]AppVersion, 0, len(n))
	for c, phones := range n {
		out = append(out, AppVersion{Component: c.name, Version: c.version, Phones: phones, LastSeen: last[c].UTC().Format(time.RFC3339)})
	}
	slices.SortFunc(out, func(a, b AppVersion) int {
		return cmp.Or(cmp.Compare(a.Component, b.Component), compareVersions(b.Version, a.Version))
	})
	return out, nil
}

// VersionBlocks lists the blocks in force and the last ones lifted, with the phones each stops.
func (s *Service) VersionBlocks(ctx context.Context) ([]VersionBlock, error) {
	l, err := s.queryBlocks(ctx, `WHERE lifted_at IS NULL OR lifted_at > $1`, s.cfg.Now().Add(-90*24*time.Hour))
	if err != nil {
		return nil, err
	}
	if l == nil {
		l = []VersionBlock{}
	}
	slices.SortStableFunc(l, func(a, b VersionBlock) int { return cmp.Compare(min(len(a.LiftedAt), 1), min(len(b.LiftedAt), 1)) })
	return l, s.countPhones(ctx, l)
}

func (s *Service) countPhones(ctx context.Context, l []VersionBlock) error {
	phones, _, err := s.phoneVersions(ctx)
	if err != nil {
		return err
	}
	for header, n := range phones {
		running := clientComponents(header)
		for i := range l {
			if l[i].stops(running) != "" {
				l[i].Phones += n
			}
		}
	}
	return nil
}

// BlockVersion stops versions of a component, on every replica within seconds. With dryRun it
// only counts the phones it would stop. One operator is enough: a compromised version does not
// wait for a second.
func (s *Service) BlockVersion(ctx context.Context, b VersionBlock, dryRun bool, actor string) (*VersionBlock, error) {
	b.Component, b.From, b.To, b.Reason = strings.TrimSpace(b.Component), strings.TrimSpace(b.From), strings.TrimSpace(b.To), strings.TrimSpace(b.Reason)
	switch {
	case !componentName.MatchString(b.Component):
		return nil, invalid("component is android, ios or a card SDK's name (lowercase letters, digits and hyphens)")
	case b.From != "" && !versionNumber.MatchString(b.From) || b.To != "" && !versionNumber.MatchString(b.To):
		return nil, invalid("a version is a build number (142) or dotted numbers (2.3.1)")
	case b.From != "" && b.To != "" && compareVersions(b.From, b.To) > 0:
		return nil, invalid("the versions run from %s to %s: swap them", b.From, b.To)
	case b.Effect != BlockCard && b.Effect != BlockUpdate:
		return nil, invalid("effect is no_card or update")
	case b.Effect == BlockUpdate && b.Component != "android" && b.Component != "ios":
		return nil, invalid("only an app can be told to update: stop a card SDK's versions with no_card")
	case b.Effect == BlockUpdate && b.To == "":
		return nil, invalid("say the last version to stop (to): the phones need a later one to update to")
	case b.Reason == "" && !dryRun:
		return nil, invalid("a reason is required")
	}
	now := s.cfg.Now()
	b.ID, b.BlockedBy, b.BlockedAt = "", actor, now.UTC().Format(time.RFC3339)
	one := []VersionBlock{b}
	if err := s.countPhones(ctx, one); err != nil {
		return nil, err
	}
	b = one[0]
	if dryRun {
		return &b, nil
	}
	b.ID = ids.New("vbl")
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO version_blocks (id, component, from_version, to_version, effect, reason, blocked_by, blocked_at)
			VALUES ($1, $2, NULLIF($3, ''), NULLIF($4, ''), $5, $6, $7, $8)`, b.ID, b.Component, b.From, b.To, b.Effect, b.Reason, actor, now); err != nil {
			return err
		}
		return audit(ctx, tx, PlatformTenant, actor, "app_version.block", b.ID, map[string]any{
			"component": b.Component, "from": b.From, "to": b.To, "effect": b.Effect, "reason": b.Reason, "phones": b.Phones})
	})
	if err != nil {
		return nil, err
	}
	s.forgetBlocks()
	s.log.Warn("app version stopped", "component", b.Component, "from", b.From, "to", b.To, "effect", b.Effect, "phones", b.Phones, "by", actor)
	return &b, nil
}

// LiftVersionBlock ends a block.
func (s *Service) LiftVersionBlock(ctx context.Context, id, note, actor string) (*VersionBlock, error) {
	if strings.TrimSpace(note) == "" {
		return nil, invalid("a note is required")
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE version_blocks SET lifted_by = $2, lifted_at = $3, lifted_note = $4 WHERE id = $1 AND lifted_at IS NULL`, id, actor, s.cfg.Now(), note)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: a block in force with ID %s", ErrNotFound, id)
		}
		return audit(ctx, tx, PlatformTenant, actor, "app_version.unblock", id, map[string]any{"note": note})
	})
	if err != nil {
		return nil, err
	}
	s.forgetBlocks()
	l, err := s.queryBlocks(ctx, `WHERE id = $1`, id)
	if err != nil || len(l) == 0 {
		return nil, err
	}
	return &l[0], s.countPhones(ctx, l[:1])
}
