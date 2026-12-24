package payments

import (
	"context"
	"crypto"
	"crypto/x509"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/monolito123/Gooners/payments/platform/internal/webhooks"
	"github.com/monolito123/Gooners/payments/platform/pkg/httpsig"
)

// SigningKey is the public half of a key a partner signs with whatever sends money out of its
// merchants (docs/02 §1.7). An API key that leaks moves nothing without the private half, which
// only the partner has.
type SigningKey struct {
	ID        string `json:"id"` // sig_… and the key's fingerprint, which the partner computes too
	Object    string `json:"object"`
	Name      string `json:"name"`
	Algorithm string `json:"algorithm"`
	CreatedAt string `json:"created_at"`
	Revoked   bool   `json:"revoked"`

	public []byte // SubjectPublicKeyInfo
}

// Order says who had money leave a merchant. The audit trail keeps it with what it moved.
type Order struct {
	Actor string // api:ak_…, device:dev_…, or schedule:psch_… (a standing payout's own dates)
	Proof any    // what the actor signed, and the signature
}

// detail adds the proof to what an audit row says.
func (o Order) detail(d map[string]any) map[string]any {
	if o.Proof != nil {
		d["proof"] = o.Proof
	}
	return d
}

// ReadSigningKey reads a public key (PEM) and registers nothing: its ID is what the operator asks
// the partner for.
func ReadSigningKey(pem string) (*SigningKey, error) {
	pub, err := httpsig.ParsePublicKey([]byte(pem))
	if err != nil {
		return nil, invalid("the public key: %v", err)
	}
	k := &SigningKey{Object: "signing_key"}
	if k.ID, err = httpsig.KeyID(pub); err != nil {
		return nil, invalid("the public key: %v", err)
	}
	if k.Algorithm, err = httpsig.Algorithm(pub); err != nil {
		return nil, invalid("the public key: %v", err)
	}
	k.public, err = x509.MarshalPKIXPublicKey(pub)
	return k, err
}

// RegisterSigningKey takes a public key as a partner's own. verification says how the partner
// confirmed the key's ID to the operator, for a key can be swapped on its way. The partner's
// webhook tells of it too.
func (s *Service) RegisterSigningKey(ctx context.Context, tenantID, name, pem, verification, actor string) (*SigningKey, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 80 {
		return nil, invalid("a signing key needs a name of up to 80 characters")
	}
	if strings.TrimSpace(verification) == "" {
		return nil, invalid("say how the partner confirmed the key's ID (a call to the number on file, for one)")
	}
	k, err := ReadSigningKey(pem)
	if err != nil {
		return nil, err
	}
	now := s.cfg.Now()
	k.Name, k.CreatedAt = name, now.UTC().Format(time.RFC3339)
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO signing_keys (tenant_id, id, name, public_key, created_at) VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`,
			tenantID, k.ID, name, k.public, now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: %s was registered before; one that was revoked stays so, and the partner makes a new pair", ErrConflict, k.ID)
		}
		if err := audit(ctx, tx, tenantID, actor, "signing_key.register", k.ID, map[string]string{"name": name, "algorithm": k.Algorithm, "verification": verification}); err != nil {
			return err
		}
		return webhooks.Enqueue(ctx, tx, tenantID, "signing_key.registered", map[string]any{"id": k.ID, "object": k.Object, "name": name, "algorithm": k.Algorithm})
	})
	if err != nil {
		return nil, err
	}
	return k, nil
}

// RevokeSigningKey ends a key: what it signs from now on is refused.
func (s *Service) RevokeSigningKey(ctx context.Context, tenantID, id, reason, actor string) error {
	if reason == "" {
		return invalid("a reason is required")
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var name string
		err := tx.QueryRow(ctx, `UPDATE signing_keys SET revoked_at = now(), revoked_reason = $3 WHERE tenant_id = $1 AND id = $2 AND revoked_at IS NULL RETURNING name`, tenantID, id, reason).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: no active signing key %s", ErrNotFound, id)
		}
		if err != nil {
			return err
		}
		if err := audit(ctx, tx, tenantID, actor, "signing_key.revoke", id, map[string]string{"name": name, "reason": reason}); err != nil {
			return err
		}
		return webhooks.Enqueue(ctx, tx, tenantID, "signing_key.revoked", map[string]any{"id": id, "object": "signing_key", "name": name})
	})
}

// ListSigningKeys lists a partner's signing keys, newest first.
func (s *Service) ListSigningKeys(ctx context.Context, tenantID string) ([]SigningKey, error) {
	out := []SigningKey{}
	err := s.eachSigningKey(ctx, tenantID, func(k SigningKey, _ crypto.PublicKey) { out = append(out, k) })
	return out, err
}

// SigningKeys are the keys whose signatures count for a partner now, by ID.
func (s *Service) SigningKeys(ctx context.Context, tenantID string) (map[string]crypto.PublicKey, error) {
	out := map[string]crypto.PublicKey{}
	err := s.eachSigningKey(ctx, tenantID, func(k SigningKey, pub crypto.PublicKey) {
		if !k.Revoked {
			out[k.ID] = pub
		}
	})
	return out, err
}

func (s *Service) eachSigningKey(ctx context.Context, tenantID string, do func(SigningKey, crypto.PublicKey)) error {
	rows, err := s.pool.Query(ctx, `SELECT id, name, public_key, created_at, revoked_at IS NOT NULL FROM signing_keys WHERE tenant_id = $1 ORDER BY created_at DESC, id`, tenantID)
	if err != nil {
		return err
	}
	k, der, at := SigningKey{Object: "signing_key"}, []byte(nil), time.Time{}
	_, err = pgx.ForEachRow(rows, []any{&k.ID, &k.Name, &der, &at, &k.Revoked}, func() error {
		pub, err := x509.ParsePKIXPublicKey(der)
		if err != nil {
			return fmt.Errorf("signing key %s: %w", k.ID, err)
		}
		k.Algorithm, _ = httpsig.Algorithm(pub)
		k.CreatedAt = at.UTC().Format(time.RFC3339)
		do(k, pub)
		return nil
	})
	return err
}
