package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/taxid"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// What a shop shows of itself to everybody (docs/03 §4.5): its public name, with which the addresses
// of its payment links begin, and, when the owner wants it, a profile signed with the root key
// (kind 17711). While that profile is out, the name is a Nostr address too (NIP-05): cafe-aurora@host.

const (
	kindMerchantProfile = 17711

	minPublicName, maxPublicName = 3, 30
	// maxPublicNames is how many names a shop can have had. None of them goes to anybody else, so
	// one shop must not take them all.
	maxPublicNames = 5
)

var publicNameRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// reservedNames would pass for the platform, or for somebody customers trust.
var reservedNames = []string{"receipts", "transparency", "admin", "ajuda", "suporte", "atendimento", "seguranca", "pix", "pagamento", "pagamentos", "banco-central", "receita-federal"}

func reservedName(name string) bool {
	return strings.Contains(strings.ReplaceAll(name, "-", ""), "goonerspay") || strings.HasPrefix(name, "inbox") || slices.Contains(reservedNames, name)
}

// PublicProfile is what a shop shows of itself.
type PublicProfile struct {
	Object     string `json:"object"`
	MerchantID string `json:"merchant_id"`
	// Name is its public name, and LinksURL where its payment links begin. A shop gets a name with its
	// first link, unless it chose one before.
	Name     string `json:"name,omitempty"`
	LinksURL string `json:"links_url,omitempty"`
	// Profile is what the root key signs to publish it (kind 17711): what the platform knows to be so.
	Profile *ProfileContent `json:"profile,omitempty"`
	// Published is the profile that is out.
	Published *PublishedProfile `json:"published,omitempty"`
}

// ProfileContent is the content of a kind 17711 event.
type ProfileContent struct {
	V           int             `json:"v"`
	DisplayName string          `json:"display_name"`
	NIP05       string          `json:"nip05"`
	CNPJ        string          `json:"cnpj,omitempty"` // of a company
	City        string          `json:"city"`
	Methods     []string        `json:"methods"`
	Receipts    ProfileReceipts `json:"receipts"`
}

// ProfileReceipts says who signs the shop's receipts, and where they are.
type ProfileReceipts struct {
	Relays []string `json:"relays"`
	Signer string   `json:"signer"`
}

// PublishedProfile is a profile the root key signed.
type PublishedProfile struct {
	EventID string `json:"event_id"`
	At      string `json:"at"`
	// Current is false once something in it is no longer so: the root key signs a new one.
	Current bool `json:"current"`
}

// publicDocument is the shop's CNPJ as people write it.
func (m *Merchant) publicDocument() string { return taxid.FormatCNPJ(m.document) }

// publicName is the shop's public name. One that has none is named after its trade name.
func (s *Service) publicName(ctx context.Context, tx pgx.Tx, m *Merchant) (string, error) {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM merchants WHERE id = $1 FOR UPDATE`, m.ID); err != nil { // two links at once give it one name
		return "", err
	}
	var name string
	err := tx.QueryRow(ctx, `SELECT name FROM merchant_names WHERE merchant_id = $1 AND replaced_at IS NULL`, m.ID).Scan(&name)
	if !errors.Is(err, pgx.ErrNoRows) {
		return name, err
	}
	base := slug(m.TradeName, maxPublicName-5)
	if len(base) < minPublicName || reservedName(base) {
		base = "loja"
	}
	for i := range 20 {
		if name = numbered(base, i); i > 3 || base == "loja" {
			name = base + "-" + unguessable(4)
		}
		if ok, err := s.takeName(ctx, tx, m, name); err != nil || ok {
			return name, err
		}
	}
	return "", fmt.Errorf("%w: no public name is free for %s", ErrConflict, m.ID)
}

// takeName gives a shop a name, unless somebody has it or had it. That may be another partner's shop,
// whose row this partner cannot see: only the conflict tells.
func (s *Service) takeName(ctx context.Context, tx pgx.Tx, m *Merchant, name string) (bool, error) {
	tag, err := tx.Exec(ctx, `INSERT INTO merchant_names (name, tenant_id, merchant_id, since) SELECT $1, tenant_id, id, $3 FROM merchants WHERE id = $2 ON CONFLICT (name) DO NOTHING`, name, m.ID, s.cfg.Now())
	return tag.RowsAffected() == 1, err
}

// SetPublicName gives a shop the name it asks for. The addresses made with the one before go on working.
func (s *Service) SetPublicName(ctx context.Context, tenantID, merchantID, name, actor string) (*PublicProfile, error) {
	if len(name) < minPublicName || len(name) > maxPublicName || !publicNameRE.MatchString(name) {
		return nil, invalid("name has %d to %d small letters, digits and single hyphens between them", minPublicName, maxPublicName)
	}
	if reservedName(name) {
		return nil, invalid("name: %s is kept free, because customers would take it for somebody else", name)
	}
	m, err := s.GetMerchant(ctx, tenantID, merchantID)
	if err != nil {
		return nil, err
	}
	if m.Status == MerchantClosed {
		return nil, fmt.Errorf("%w: merchant %s is closed", ErrMerchantInactive, m.ID)
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM merchants WHERE id = $1 FOR UPDATE`, m.ID); err != nil {
			return err
		}
		var before string
		var had int
		var its, gone bool
		if err := tx.QueryRow(ctx, `SELECT COALESCE(max(name) FILTER (WHERE replaced_at IS NULL), ''), count(*) FILTER (WHERE withdrawn_at IS NULL), COALESCE(bool_or(name = $2), false), COALESCE(bool_or(name = $2 AND withdrawn_at IS NOT NULL), false)
			FROM merchant_names WHERE merchant_id = $1`, m.ID, name).Scan(&before, &had, &its, &gone); err != nil {
			return err
		}
		switch {
		case before == name:
			return nil
		case gone:
			return fmt.Errorf("%w: the name %s was withdrawn", ErrConflict, name)
		case !its && had >= maxPublicNames:
			return fmt.Errorf("%w: a shop has at most %d names; it can go back to one it had", ErrConflict, maxPublicNames)
		}
		if _, err := tx.Exec(ctx, `UPDATE merchant_names SET replaced_at = $2 WHERE merchant_id = $1 AND replaced_at IS NULL`, m.ID, s.cfg.Now()); err != nil {
			return err
		}
		if its {
			if _, err := tx.Exec(ctx, `UPDATE merchant_names SET replaced_at = NULL WHERE name = $1`, name); err != nil {
				return err
			}
		} else if ok, err := s.takeName(ctx, tx, m, name); err != nil {
			return err
		} else if !ok {
			return fmt.Errorf("%w: the name %s is taken", ErrConflict, name)
		}
		return audit(ctx, tx, tenantID, actor, "merchant.public_name", m.ID, map[string]any{"name": name, "before": before})
	})
	if err != nil {
		return nil, err
	}
	return s.PublicProfile(ctx, tenantID, merchantID)
}

// WithdrawPublicName takes a name from a shop that passed for somebody else with it. Its addresses stop
// at once and nobody gets it again; the shop's links go on under a name that says nothing.
func (s *Service) WithdrawPublicName(ctx context.Context, name, reason, actor string) (merchantID string, err error) {
	if reason == "" {
		return "", invalid("a reason is required")
	}
	n, err := s.PublicNameOwner(ctx, name)
	if err != nil {
		return "", err
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM merchants WHERE id = $1 FOR UPDATE`, n.MerchantID); err != nil { // as SetPublicName does
			return err
		}
		var current bool
		err := tx.QueryRow(ctx, `UPDATE merchant_names n SET withdrawn_at = $2, replaced_at = COALESCE(n.replaced_at, $2) FROM merchant_names old
			WHERE n.name = $1 AND n.withdrawn_at IS NULL AND old.name = n.name RETURNING old.replaced_at IS NULL`, name, s.cfg.Now()).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: the name %s was withdrawn already", ErrConflict, name)
		}
		if err != nil {
			return err
		}
		next := ""
		if current {
			if next, err = s.publicName(ctx, tx, &Merchant{ID: n.MerchantID}); err != nil {
				return err
			}
		}
		// What a phone signed names an address that leads nowhere now. A phone signs the link again.
		if _, err := tx.Exec(ctx, `UPDATE payment_links SET event = NULL WHERE merchant_id = $1 AND starts_with((event->>'content')::jsonb->>'checkout_url', $2)`, n.MerchantID, s.cfg.LinkBase+"/"+name+"/"); err != nil {
			return err
		}
		return audit(ctx, tx, n.TenantID, actor, "merchant.public_name_withdraw", n.MerchantID, map[string]any{"name": name, "next": next, "reason": reason})
	})
	return n.MerchantID, err
}

// PublicName is a name a shop has or had.
type PublicName struct {
	Name       string `json:"name"`
	TenantID   string `json:"tenant_id"`
	MerchantID string `json:"merchant_id"`
	Since      string `json:"since"`
	// ReplacedAt is when the shop took another one: this one's addresses go on working. WithdrawnAt is
	// when operations took it away: they lead nowhere.
	ReplacedAt  string `json:"replaced_at,omitempty"`
	WithdrawnAt string `json:"withdrawn_at,omitempty"`
}

const publicNameCols = `name, tenant_id::text, merchant_id, since, replaced_at, withdrawn_at`

func scanPublicName(r pgx.Row) (*PublicName, error) {
	n := &PublicName{}
	var since time.Time
	var replaced, withdrawn *time.Time
	if err := r.Scan(&n.Name, &n.TenantID, &n.MerchantID, &since, &replaced, &withdrawn); err != nil {
		return nil, err
	}
	n.Since = since.UTC().Format(time.RFC3339)
	if replaced != nil {
		n.ReplacedAt = replaced.UTC().Format(time.RFC3339)
	}
	if withdrawn != nil {
		n.WithdrawnAt = withdrawn.UTC().Format(time.RFC3339)
	}
	return n, nil
}

// PublicNameOwner says which shop has a name, or had it: for operations, who get an address from
// somebody who complains about it.
func (s *Service) PublicNameOwner(ctx context.Context, name string) (*PublicName, error) {
	n, err := scanPublicName(s.pool.QueryRow(ctx, `SELECT `+publicNameCols+` FROM merchant_names WHERE name = $1`, name))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: no shop has the name %s", ErrNotFound, name)
	}
	return n, err
}

// PublicNames are the names a shop has had, the current one first.
func (s *Service) PublicNames(ctx context.Context, tenantID, merchantID string) ([]*PublicName, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+publicNameCols+` FROM merchant_names WHERE tenant_id = $1 AND merchant_id = $2 ORDER BY replaced_at DESC NULLS FIRST, name`, tenantID, merchantID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (*PublicName, error) { return scanPublicName(r) })
}

// PublicProfile is what a shop shows of itself, and what of it is out.
func (s *Service) PublicProfile(ctx context.Context, tenantID, merchantID string) (*PublicProfile, error) {
	m, err := s.GetMerchant(ctx, tenantID, merchantID)
	if err != nil {
		return nil, err
	}
	p := &PublicProfile{Object: "public_profile", MerchantID: m.ID}
	var out *nostr.Event
	var sells bool
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE((SELECT name FROM merchant_names WHERE merchant_id = m.id AND replaced_at IS NULL), ''), m.profile_event,
			EXISTS (SELECT 1 FROM terminals WHERE merchant_id = m.id AND status = 'active')
		FROM merchants m WHERE m.id = $1`, m.ID).Scan(&p.Name, &out, &sells); err != nil {
		return nil, err
	}
	if p.Name != "" && s.cfg.LinkBase != "" {
		p.LinksURL = s.cfg.LinkBase + "/" + p.Name
	}
	if address := s.nostrAddress(p.Name); address != "" && s.receipts != nil {
		p.Profile = &ProfileContent{V: 1, DisplayName: m.TradeName, NIP05: address, CNPJ: m.publicDocument(), City: m.City, Methods: []string{},
			Receipts: ProfileReceipts{Relays: append([]string{}, s.cfg.PublicRelays...), Signer: s.receipts.Author.Public()}}
		if sells {
			p.Profile.Methods = append(p.Profile.Methods, "card_present")
		}
		if s.pix != nil {
			p.Profile.Methods = append(p.Profile.Methods, "pix")
		}
		if s.linksReady() == nil {
			p.Profile.Methods = append(p.Profile.Methods, "payment_link")
		}
	}
	// What another root key signed is out no longer: the platform does not answer for it.
	if out != nil && out.PubKey == m.rootPubHex {
		p.Published = &PublishedProfile{EventID: out.ID, At: time.Unix(out.CreatedAt, 0).UTC().Format(time.RFC3339)}
		if p.Profile != nil {
			want, err := p.Profile.Unsigned()
			if err != nil {
				return nil, err
			}
			p.Published.Current = out.Content == want.Content
		}
	}
	return p, nil
}

// Unsigned is the profile as the root key signs it. A phone makes the same.
func (c *ProfileContent) Unsigned() (*nostr.Event, error) {
	ev := &nostr.Event{Kind: kindMerchantProfile, Tags: [][]string{{"v", "1"}}}
	for _, r := range c.Receipts.Relays {
		ev.Tags = append(ev.Tags, []string{"relay", r})
	}
	var err error
	ev.Content, err = nostr.CanonicalJSON(c)
	return ev, err
}

// PublishProfile puts out the profile the shop's root key signed, and answers for its name from then
// on (NostrName). It says nothing the platform does not know to be so.
func (s *Service) PublishProfile(ctx context.Context, tenantID, merchantID string, ev *nostr.Event, actor string) (*PublicProfile, error) {
	m, err := s.GetMerchant(ctx, tenantID, merchantID)
	if err != nil {
		return nil, err
	}
	if err := requireActive(m); err != nil {
		return nil, err
	}
	p, err := s.PublicProfile(ctx, tenantID, merchantID)
	if err != nil {
		return nil, err
	}
	switch {
	case m.rootPubHex == "":
		return nil, fmt.Errorf("%w: the merchant has no root key", ErrConflict)
	case p.Name == "":
		return nil, fmt.Errorf("%w: the shop has no public name yet", ErrConflict)
	case p.Profile == nil:
		return nil, fmt.Errorf("%w: public profiles (PUBLIC_API_URL and the receipts key)", ErrDisabled)
	}
	want, err := p.Profile.Unsigned()
	if err != nil {
		return nil, err
	}
	if err := s.signedAs(ev, want, m.rootPubHex); err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(ev)
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var held string
		if err := tx.QueryRow(ctx, `SELECT COALESCE(profile_event->>'id', '') FROM merchants WHERE id = $1 FOR UPDATE`, m.ID).Scan(&held); err != nil || held == ev.ID {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE merchants SET profile_event = $2 WHERE id = $1`, m.ID, raw); err != nil {
			return err
		}
		if err := s.keepEvent(ctx, tx, ev, tenantID, m.ID, "", []addressee{{role: forEverybody}}); err != nil {
			return err
		}
		return audit(ctx, tx, tenantID, actor, "merchant.profile_publish", m.ID, map[string]any{"event_id": ev.ID})
	})
	if err != nil {
		return nil, err
	}
	s.wakeNostr()
	return s.PublicProfile(ctx, tenantID, merchantID)
}

// WithdrawProfile stops answering for the shop's name. What relays hold of the profile stays there until
// they drop it, but nobody confirms it any more.
func (s *Service) WithdrawProfile(ctx context.Context, tenantID, merchantID, actor string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var held *string
		err := tx.QueryRow(ctx, `SELECT profile_event->>'id' FROM merchants WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenantID, merchantID).Scan(&held)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil || held == nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE merchants SET profile_event = NULL WHERE id = $1`, merchantID); err != nil {
			return err
		}
		return audit(ctx, tx, tenantID, actor, "merchant.profile_withdraw", merchantID, map[string]any{"event_id": *held})
	})
}

// nostrAddress is a public name as a Nostr address: its name file is on the platform's own host.
func (s *Service) nostrAddress(name string) string {
	_, host, ok := strings.Cut(s.cfg.InboxAddress, "@")
	if !ok || name == "" {
		return ""
	}
	return name + "@" + host
}

// shownAddress is a shop's Nostr address while its profile is out, "" otherwise.
func (s *Service) shownAddress(ctx context.Context, merchantID string) (string, error) {
	var name string
	err := s.pool.QueryRow(ctx, `SELECT n.name FROM merchant_names n JOIN merchants m ON m.id = n.merchant_id
		WHERE m.id = $1 AND n.replaced_at IS NULL AND m.profile_event->>'pubkey' = m.root_pubkey`, merchantID).Scan(&name)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	return s.nostrAddress(name), nil
}

// NostrName is the root key behind a shop's public name (NIP-05), while its profile is out.
func (s *Service) NostrName(ctx context.Context, name string) (pubkey string, err error) {
	err = s.pool.QueryRow(ctx, `SELECT m.root_pubkey FROM merchant_names n JOIN merchants m ON m.id = n.merchant_id
		WHERE n.name = $1 AND n.replaced_at IS NULL AND m.status <> 'closed' AND m.profile_event->>'pubkey' = m.root_pubkey`, name).Scan(&pubkey)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return pubkey, err
}
