// Package webhooks delivers platform events to partner endpoints following the Standard
// Webhooks specification (webhook-id, webhook-timestamp, webhook-signature: v1,<HMAC-SHA256>),
// at least once, with retries (docs/02-api-reference.md §10).
package webhooks

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/monolito123/Gooners/payments/platform/internal/ids"
	"github.com/monolito123/Gooners/payments/platform/internal/trace"
)

// The specification's two ways to sign.
const (
	HMAC    = "v1"  // with a secret that both sides have
	Ed25519 = "v2a" // with a private key that stays here: the partner has the public one
)

// NewKey makes a key to sign an endpoint's webhooks with, and for v2a the public key to check them with.
func NewKey(scheme string) (key, public string, err error) {
	switch scheme {
	case HMAC:
		return NewSecret(), "", nil
	case Ed25519:
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return "", "", err
		}
		return "whsk_" + base64.StdEncoding.EncodeToString(priv.Seed()), "whpk_" + base64.StdEncoding.EncodeToString(pub), nil
	}
	return "", "", fmt.Errorf("signature_scheme is %s or %s", HMAC, Ed25519)
}

// signature signs a delivery with one of its endpoint's keys. A v2a signature is over the endpoint's
// ID as well: whoever receives an event cannot pass it on as if it had been sent to somebody else.
func signature(key, endpoint, id string, ts int64, body []byte) (string, error) {
	private, ok := strings.CutPrefix(key, "whsk_")
	if !ok {
		return Sign(key, id, ts, body)
	}
	seed, err := base64.StdEncoding.DecodeString(private)
	if err != nil || len(seed) != ed25519.SeedSize {
		return "", fmt.Errorf("webhooks: not a private key")
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s.%s.%d.", endpoint, id, ts)
	h.Write(body)
	return Ed25519 + "," + base64.StdEncoding.EncodeToString(ed25519.Sign(ed25519.NewKeyFromSeed(seed), h.Sum(nil))), nil
}

// NewSecret returns a "whsec_" secret with 24 random bytes.
func NewSecret() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return "whsec_" + base64.StdEncoding.EncodeToString(b)
}

// Sign returns the v1 signature over id.timestamp.body.
func Sign(secret, id string, ts int64, body []byte) (string, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil {
		return "", fmt.Errorf("webhooks: secret: %w", err)
	}
	m := hmac.New(sha256.New, key)
	fmt.Fprintf(m, "%s.%d.", id, ts)
	m.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(m.Sum(nil)), nil
}

// Verify checks a delivery the way a receiver must: timestamp within tolerance and any of
// the space-separated signatures matching in constant time.
func Verify(secret, id, tsHeader, sigHeader string, body []byte, tolerance time.Duration, now time.Time) error {
	ts, err := strconv.ParseInt(tsHeader, 10, 64)
	if err != nil {
		return fmt.Errorf("webhooks: bad timestamp")
	}
	if d := now.Sub(time.Unix(ts, 0)); d > tolerance || d < -tolerance {
		return fmt.Errorf("webhooks: timestamp outside tolerance")
	}
	want, err := Sign(secret, id, ts, body)
	if err != nil {
		return err
	}
	for _, s := range strings.Fields(sigHeader) {
		if hmac.Equal([]byte(s), []byte(want)) {
			return nil
		}
	}
	return fmt.Errorf("webhooks: no valid signature")
}

// Event is the delivered payload.
type Event struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Data      any    `json:"data"`
}

// Enqueue records one delivery per subscribed endpoint, inside the caller's transaction,
// so a webhook exists if and only if the business change committed.
func Enqueue(ctx context.Context, tx pgx.Tx, tenantID, eventType string, data any) error {
	body, err := json.Marshal(Event{Type: eventType, Timestamp: time.Now().UTC().Format(time.RFC3339), Data: data})
	if err != nil {
		return err
	}
	msgID := ids.New("msg")
	_, err = tx.Exec(ctx, `INSERT INTO webhook_deliveries (endpoint_id, message_id, type, body, traceparent)
		SELECT id, $3, $2, $4, NULLIF($5, '') FROM webhook_endpoints WHERE tenant_id = $1 AND disabled_at IS NULL AND ($2 = ANY(events) OR '*' = ANY(events))`,
		tenantID, eventType, msgID, string(body), trace.Traceparent(ctx))
	return err
}

// Kept is how long a delivery can be replayed.
const Kept = 30 * 24 * time.Hour

// Replay sends an endpoint, again or for the first time, what the tenant's endpoints were sent in
// [since, until), delivered or not: its own deliveries, and the events another endpoint got that this
// one takes too, so that one that replaces another misses nothing. Each keeps its webhook-id, so the
// receiver can deduplicate. It covers at most 10 000 events per call, the oldest ones.
func Replay(ctx context.Context, pool *pgxpool.Pool, tenantID, endpointID string, since, until time.Time) (int64, error) {
	tag, err := pool.Exec(ctx, `INSERT INTO webhook_deliveries (endpoint_id, message_id, type, body, created_at, replayed_at)
		SELECT me.id, x.message_id, x.type, x.body, x.created_at, now() FROM webhook_endpoints me CROSS JOIN LATERAL (
			SELECT DISTINCT ON (w.created_at, w.message_id) w.message_id, w.type, w.body, w.created_at FROM webhook_deliveries w JOIN webhook_endpoints e ON e.id = w.endpoint_id
			WHERE e.tenant_id = me.tenant_id AND w.created_at >= $3 AND w.created_at < $4 AND (w.type = ANY(me.events) OR '*' = ANY(me.events) OR e.id = me.id)
			ORDER BY w.created_at, w.message_id LIMIT 10000) x
		WHERE me.tenant_id = $1 AND me.id = $2
		ON CONFLICT (endpoint_id, message_id) DO UPDATE SET delivered_at = NULL, abandoned_at = NULL, attempts = 0, next_at = now(), replayed_at = now()`,
		tenantID, endpointID, since, until)
	return tag.RowsAffected(), err
}

// Purge deletes the deliveries that have ended and can be replayed no more.
func Purge(ctx context.Context, pool *pgxpool.Pool, now time.Time) (int64, error) {
	tag, err := pool.Exec(ctx, `DELETE FROM webhook_deliveries WHERE created_at < $1 AND (delivered_at IS NOT NULL OR abandoned_at IS NOT NULL)`, now.Add(-Kept))
	return tag.RowsAffected(), err
}
