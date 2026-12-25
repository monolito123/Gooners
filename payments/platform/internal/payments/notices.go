package payments

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/assets"
	"github.com/monolito123/Gooners/payments/platform/internal/db"
	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/signer"
	"github.com/monolito123/Gooners/payments/platform/internal/webhooks"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// A merchant can be told in plain sentences what happens to its money, its registration and its
// phones, as private messages (NIP-17) to a Nostr address it chose. Each goes next to the partner's
// webhook, in the same transaction, and through the queue of nostr.go (docs/03 §5).

const (
	kindProfile = 0
	kindMessage = 14
	forNotice   = "notice" // a merchant's chosen address
)

// noticeTypes are the webhook events a merchant can be told about, and what the first message
// calls them.
var noticeTypes = []struct{ event, about string }{
	{eventCaptured, "vendas"},
	{eventLinkPaid, "links pagos"},
	{"payment_intent.med_returned", "Pix devolvidos"},
	{"refund.failed", "estornos que não deram certo"},
	{"payout.paid", "saques"},
	{"payout.failed", "saques"},
	{"payout_schedule.created", "saques"},
	{eventScheduleEnded, "saques"},
	{"dispute.opened", "contestações"},
	{"dispute.evidence_due_soon", "contestações"},
	{"dispute.represented", "contestações"},
	{"dispute.won", "contestações"},
	{"dispute.lost", "contestações"},
	{"settlement.published", "extratos"},
	{"crypto.withdrawal.sent", "envios"},
	{"crypto.withdrawal.failed", "envios"},
	{"international.payout.sent", "envios"},
	{"international.payout.failed", "envios"},
	{"international.credit.received", "dinheiro do exterior"},
	{"merchant.kyb.approved", "cadastro"},
	{"merchant.kyb.rejected", "cadastro"},
	{"merchant.kyb.action_required", "cadastro"},
	{"merchant.status_changed", "cadastro"},
	{"merchant.root_key_rebind", "segurança"},
	{"device.registered", "segurança"},
	{"device.revoked", "segurança"},
	{"terminal.frozen", "segurança"},
}

// eventCaptured is every sale: a merchant hears of it only when it asks for it by name.
const eventCaptured = "payment_intent.captured"

// NostrNotices say where a merchant's messages go, about what, and who writes them.
type NostrNotices struct {
	Object string   `json:"object"` // nostr_notices
	Npub   string   `json:"npub"`
	Relays []string `json:"relays"` // empty: the platform's
	Events []string `json:"events"`
	From   string   `json:"from,omitempty"` // the sender's npub

	key string
}

func (s *Service) nostrNotices(key *string, relays, events []string) *NostrNotices {
	if key == nil {
		return nil
	}
	n := &NostrNotices{Object: "nostr_notices", Relays: relays, Events: events, key: *key}
	n.Npub, _ = nostr.EncodeNpub(*key)
	if s.inbox != nil {
		n.From, _ = nostr.EncodeNpub(s.inbox.Public())
	}
	return n
}

// NoticesInput is where a merchant wants its messages. Without relays they go through the
// platform's; without events they are about everything but each sale.
type NoticesInput struct {
	Npub   string   `json:"npub"`
	Relays []string `json:"relays"`
	Events []string `json:"events"`
}

const maxNoticeRelays = 5

// SetNotices has a merchant told what happens to it at the address in. The address hears that it
// is so, and the one before hears that it no longer is: whoever moves a merchant's messages
// cannot do it behind the merchant's back.
func (s *Service) SetNotices(ctx context.Context, tenantID, merchantID string, in NoticesInput, actor string) (*NostrNotices, error) {
	if s.inbox == nil || s.publisher == nil {
		return nil, fmt.Errorf("%w: messages on Nostr need the inbox key (INBOX_SECRET_HEX, or an inbox key in the signer) and RELAYS", ErrDisabled)
	}
	key, err := nostr.DecodeNpub(strings.TrimSpace(in.Npub))
	if err != nil {
		return nil, invalid("npub: %v", err)
	}
	if key == s.inbox.Public() {
		return nil, invalid("npub: this is the platform's own address")
	}
	if len(in.Relays) > maxNoticeRelays {
		return nil, invalid("relays: at most %d", maxNoticeRelays)
	}
	relays := []string{}
	for _, r := range in.Relays {
		if r = strings.TrimSpace(r); slices.Contains(relays, r) {
			continue
		}
		if err := s.checkRelay(ctx, r); err != nil {
			return nil, err
		}
		relays = append(relays, r)
	}
	events := []string{}
	for _, t := range noticeTypes {
		if slices.Contains(in.Events, t.event) || len(in.Events) == 0 && t.event != eventCaptured {
			events = append(events, t.event)
		}
	}
	for _, e := range in.Events {
		if !slices.Contains(events, e) {
			return nil, invalid("events: a merchant is not told about %q", e)
		}
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		shop, old, err := s.lockNotices(ctx, tx, tenantID, merchantID)
		if err != nil || old != nil && old.key == key && slices.Equal(old.Relays, relays) && slices.Equal(old.Events, events) {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE merchants SET notice_pubkey = $2, notice_relays = $3, notice_events = $4 WHERE id = $1`, merchantID, key, relays, events); err != nil {
			return err
		}
		detail := map[string]any{"npub": in.Npub, "relays": relays, "events": events}
		if old != nil && old.key != key {
			detail["previous_npub"] = old.Npub
			if err := s.message(ctx, tx, tenantID, merchantID, old, shop+": os avisos da loja vão para outra conta a partir de agora. Se não foi você, avise o seu atendimento já."); err != nil {
				return err
			}
		}
		if err := audit(ctx, tx, tenantID, actor, "merchant.nostr_notices", merchantID, detail); err != nil {
			return err
		}
		if err := db.As(ctx, tx, func() error { // the profile is the platform's, and goes to the relays of every partner's merchants
			profile, err := s.keepProfile(ctx, tx)
			if err != nil || len(relays) == 0 {
				return err
			}
			// The merchant's app looks there for who is writing.
			_, err = tx.Exec(ctx, `INSERT INTO nostr_deliveries (event_id, role, recipient, relays) VALUES ($1, $2, '', $3) ON CONFLICT DO NOTHING`, profile, forEverybody, relays)
			return err
		}); err != nil {
			return err
		}
		about := []string{}
		for _, t := range noticeTypes {
			if slices.Contains(events, t.event) && !slices.Contains(about, t.about) {
				about = append(about, t.about)
			}
		}
		return s.message(ctx, tx, tenantID, merchantID, s.nostrNotices(&key, relays, events),
			shop+": os avisos da loja chegam nesta conta a partir de agora, sobre "+enumerate(about)+". Ninguém lê o que for respondido aqui.")
	})
	if err != nil {
		return nil, err
	}
	s.wakeNostr()
	return s.nostrNotices(&key, relays, events), nil
}

// StopNotices ends a merchant's messages, and tells the address they went to.
func (s *Service) StopNotices(ctx context.Context, tenantID, merchantID, actor string) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		shop, old, err := s.lockNotices(ctx, tx, tenantID, merchantID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE merchants SET notice_pubkey = NULL, notice_relays = '{}', notice_events = '{}' WHERE id = $1`, merchantID); err != nil || old == nil {
			return err
		}
		if err := audit(ctx, tx, tenantID, actor, "merchant.nostr_notices", merchantID, map[string]any{"npub": nil, "previous_npub": old.Npub}); err != nil {
			return err
		}
		return s.message(ctx, tx, tenantID, merchantID, old, shop+": os avisos da loja não chegam mais nesta conta. Se não foi você, avise o seu atendimento já.")
	})
	s.wakeNostr()
	return err
}

func (s *Service) lockNotices(ctx context.Context, tx pgx.Tx, tenantID, merchantID string) (shop string, n *NostrNotices, err error) {
	var key *string
	var relays, events []string
	err = tx.QueryRow(ctx, `SELECT trade_name, notice_pubkey, notice_relays, notice_events FROM merchants WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenantID, merchantID).
		Scan(&shop, &key, &relays, &events)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, ErrNotFound
	}
	return shop, s.nostrNotices(key, relays, events), err
}

// checkRelay refuses a relay the platform must not connect to for somebody else: outside the
// sandbox only wss, and only hosts on the public internet.
func (s *Service) checkRelay(ctx context.Context, relay string) error {
	policy := s.WebhookPolicy()
	host, ok := strings.CutPrefix(relay, "wss://")
	if !ok && !policy.RequireHTTPS {
		host, ok = strings.CutPrefix(relay, "ws://")
	}
	if !ok || len(relay) > 200 {
		return invalid("relays: %q is not a wss:// address", relay)
	}
	if err := policy.ValidateURL(ctx, "https://"+host); err != nil {
		return invalid("relays: %v", err)
	}
	return nil
}

// tell sends an event to the partner's webhooks and, in the words of text, to the merchant when it
// asked to be told about it.
func (s *Service) tell(ctx context.Context, tx pgx.Tx, tenantID, merchantID, event string, data map[string]any, text string) error {
	if err := webhooks.Enqueue(ctx, tx, tenantID, event, data); err != nil {
		return err
	}
	var shop, key string
	var relays []string
	err := tx.QueryRow(ctx, `SELECT trade_name, notice_pubkey, notice_relays FROM merchants WHERE id = $1 AND $2 = ANY(notice_events)`, merchantID, event).Scan(&shop, &key, &relays)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	tag := []string{"event", event}
	if id, _ := data["id"].(string); id != "" {
		tag = append(tag, id)
	}
	return s.message(ctx, tx, tenantID, merchantID, s.nostrNotices(&key, relays, nil), shop+": "+text, tag)
}

// message queues a private message to a merchant's address. Its author, and with that its Nostr ID,
// are known when it is sent (wrap): the operators' commands do not hold the inbox key.
func (s *Service) message(ctx context.Context, tx pgx.Tx, tenantID, merchantID string, to *NostrNotices, text string, tags ...[]string) error {
	msg := &nostr.Event{ID: ids.New("msg"), CreatedAt: s.cfg.Now().Unix(), Kind: kindMessage, Tags: append([][]string{{"p", to.key}}, tags...), Content: text}
	return s.keepEvent(ctx, tx, msg, tenantID, merchantID, "", []addressee{{role: forNotice, key: to.key, relays: to.Relays}})
}

// keepProfile publishes what Nostr apps show of the sender of the messages (kind 0), unless what
// is out there says the same. It returns the event's ID.
func (s *Service) keepProfile(ctx context.Context, tx pgx.Tx) (string, error) {
	profile := map[string]any{"name": "goonersPAY", "bot": true, "about": "Avisos da goonersPAY às lojas: saques, contestações, extratos, cadastro e segurança. Ninguém lê o que for respondido aqui."}
	if s.cfg.InboxAddress != "" {
		profile["nip05"] = s.cfg.InboxAddress
	}
	content, err := nostr.CanonicalJSON(profile)
	if err != nil {
		return "", err
	}
	// Replicas that start together sign one.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('nostr.profile', 0))`); err != nil {
		return "", err
	}
	var last nostr.Event
	err = tx.QueryRow(ctx, `SELECT event FROM nostr_events WHERE kind = 0 ORDER BY created_at DESC LIMIT 1`).Scan(&last)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if last.PubKey == s.inbox.Public() && last.Content == content {
		return last.ID, nil
	}
	ev := &nostr.Event{CreatedAt: s.cfg.Now().Unix(), Kind: kindProfile, Tags: [][]string{}, Content: content}
	if err := signer.For(ctx, s.inbox).SignEvent(ev, nil); err != nil {
		return "", fmt.Errorf("sign the inbox profile: %w", err)
	}
	if err := s.keepEvent(ctx, tx, ev, "", "", "", []addressee{{role: forEverybody}}); err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `INSERT INTO nostr_deliveries (event_id, role, recipient, relays)
		SELECT DISTINCT $1, $2, '', notice_relays FROM merchants WHERE notice_pubkey IS NOT NULL AND notice_relays <> '{}' ON CONFLICT DO NOTHING`, ev.ID, forEverybody)
	return ev.ID, err
}

// sometime is a random moment of the last two days: what dates a message on the outside says
// nothing about when it was written (NIP-59).
func (s *Service) sometime() int64 {
	n, _ := rand.Int(rand.Reader, big.NewInt(int64(signedBack/time.Second)))
	return s.cfg.Now().Unix() - n.Int64()
}

// reais writes centavos as a person in Brazil does: R$ 1.234,56.
func reais(centavos int64) string {
	sign := ""
	if centavos < 0 {
		sign, centavos = "-", -centavos
	}
	return fmt.Sprintf("%sR$\u00a0%s,%02d", sign, thousands(strconv.FormatInt(centavos/100, 10)), centavos%100)
}

// quantity writes units of an asset or a foreign currency: 0,0005 BTC, 1.000,00 USD.
func quantity(code string, units int64) string {
	a, err := assets.Get(code)
	if err != nil {
		return code
	}
	whole, rest, _ := strings.Cut(a.Format(units), ".")
	if len(rest) > 2 {
		rest = strings.TrimRight(rest, "0")
	}
	if rest != "" {
		rest = "," + rest
	}
	return thousands(whole) + rest + "\u00a0" + code
}

func thousands(whole string) string {
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "." + whole[i:]
	}
	return whole
}

// deadline writes a moment as a person in Brazil does.
func deadline(t time.Time) string { return t.In(BRT).Format("02/01/2006 às 15:04") }

func enumerate(words []string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " e " + words[len(words)-1]
}
