package vault

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/monolito123/Gooners/payments/platform/internal/db"
)

// What the platform keeps sealed for a partner is under a key of that partner's own (docs/04 §4.2):
// its customers' card numbers, its webhook secrets, the personal data of its transfers, the documents
// of its disputes. The key exists in the KMS and nowhere else, so destroying it there, once the
// partner has left, makes every copy unreadable, backups too.

// Platform is the tenant that owns what belongs to no partner, or to none yet. It is sealed under the
// platform's own key.
const Platform = "00000000-0000-0000-0000-000000000000"

// KMS holds the platform's own key and one for each partner.
type KMS interface {
	KEK // the platform's own
	// Partner is the partner's key that Create called id.
	Partner(id string) (KEK, error)
	// Create makes a partner's key and names it. An ID that comes with an error is a key that works
	// and lacks what the error says.
	Create(ctx context.Context, tenantID string) (id string, err error)
	// Destroy ends a partner's key: from now on it opens nothing. Until the time it returns, the KMS
	// can still bring it back. Asked again, it gives the same answer.
	Destroy(ctx context.Context, id string) (time.Time, error)
}

// ErrDestroyed is what is left of a partner whose key was destroyed.
var ErrDestroyed = errors.New("vault: the partner has left and its key was destroyed")

// errNotReady is a KMS that does not know a key, or not yet.
var errNotReady = errors.New("the KMS does not know the key (yet)")

// destroyAfter is how long a destroyed key can still be brought back: the longest AWS KMS allows, and
// what Cloud KMS does unless told otherwise.
const destroyAfter = 30 * 24 * time.Hour

// settling is how long a new key may be unknown to parts of the KMS.
const settling = 10 * time.Minute

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type partnerKey struct {
	KEK
	made time.Time
}

func find(ctx context.Context, q querier, kms KMS, where, arg string) (partnerKey, error) {
	var id string
	var k partnerKey
	var destroyed bool
	err := q.QueryRow(ctx, `SELECT kek_id, created_at, destroyed_at IS NOT NULL FROM partner_keys WHERE `+where, arg).Scan(&id, &k.made, &destroyed)
	switch {
	case err != nil:
		return k, err
	case destroyed:
		return k, ErrDestroyed
	}
	k.KEK, err = kms.Partner(id)
	return k, err
}

// MakePartnerKey has the KMS make a partner's key, unless it has one, and says which it is.
func MakePartnerKey(ctx context.Context, pool *pgxpool.Pool, kms KMS, tenantID string, log *slog.Logger) (string, error) {
	k, err := makePartnerKey(ctx, pool, kms, tenantID, log)
	if err != nil {
		return "", err
	}
	return k.ID(), nil
}

func makePartnerKey(ctx context.Context, pool *pgxpool.Pool, kms KMS, tenantID string, log *slog.Logger) (k partnerKey, err error) {
	// Whoever asked may go away meanwhile: that must not leave a key in the KMS that no row names.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(db.Everywhere(ctx)), 30*time.Second)
	defer cancel()
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		// The partner's row comes first: whoever else wants to make its key waits here, and finds it.
		tag, err := tx.Exec(ctx, `INSERT INTO partner_keys (tenant_id, kek_id) VALUES ($1, 'being made for ' || $1::uuid) ON CONFLICT DO NOTHING`, tenantID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			k, err = find(ctx, tx, kms, `tenant_id = $1`, tenantID)
			return err
		}
		id, err := kms.Create(ctx, tenantID)
		if id == "" {
			return fmt.Errorf("vault: make the partner's key: %w", err)
		}
		if err != nil {
			log.Error("a partner's new key needs a hand", "tenant", tenantID, "key", id, "err", err)
		}
		if k.KEK, err = kms.Partner(id); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `UPDATE partner_keys SET kek_id = $2 WHERE tenant_id = $1 RETURNING created_at`, tenantID, id).Scan(&k.made)
	})
	return k, err
}

// wrap has the owner's key wrap a data key, and says which key that is. A partner's key is made the
// first time anything is sealed for it.
func (v *Vault) wrap(ctx context.Context, owner string, dek []byte) (wrapped []byte, kekID string, err error) {
	k := partnerKey{KEK: v.kms}
	if owner != Platform {
		k, err = find(ctx, v.pool, v.kms, `tenant_id = $1`, owner)
		if errors.Is(err, pgx.ErrNoRows) {
			k, err = makePartnerKey(ctx, v.pool, v.kms, owner, v.log)
		}
		if err != nil {
			return nil, "", err
		}
	}
	err = soon(ctx, k.made, func() error {
		wrapped, err = k.Wrap(ctx, dek)
		return err
	})
	if err != nil {
		return nil, "", fmt.Errorf("vault: wrap: %w", err)
	}
	return wrapped, k.ID(), nil
}

// unwrap has the key a record names unwrap its data key.
func (v *Vault) unwrap(ctx context.Context, kekID string, wrapped []byte) ([]byte, error) {
	k := partnerKey{KEK: v.kms}
	if kekID != v.kms.ID() {
		var err error
		k, err = find(ctx, v.pool, v.kms, `kek_id = $1`, kekID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("vault: sealed under %s, which is no partner's key here", kekID)
		}
		if err != nil {
			return nil, err
		}
	}
	var dek []byte
	err := soon(ctx, k.made, func() (err error) {
		dek, err = k.Unwrap(ctx, wrapped)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("vault: unwrap: %w", err)
	}
	return dek, nil
}

// soon runs what needs a key made at the time given. A KMS is many machines, and a new key takes them
// a few seconds to know, so it asks for about six again while the key is new.
func soon(ctx context.Context, made time.Time, run func() error) error {
	for wait := 200 * time.Millisecond; ; wait *= 2 {
		err := run()
		if !errors.Is(err, errNotReady) || time.Since(made) > settling || wait > 4*time.Second {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}
}

// Works has the KMS wrap and unwrap something under a partner's key, whatever the platform thinks of
// it: a destroyed one that was brought back does.
func Works(ctx context.Context, kms KMS, id string) error {
	k, err := kms.Partner(id)
	if err != nil {
		return err
	}
	w, err := k.Wrap(ctx, make([]byte, 32))
	if err != nil {
		return err
	}
	_, err = k.Unwrap(ctx, w)
	return err
}

// The sandbox has no KMS. A partner's key there is made from the sandbox's own and the partner's ID,
// so only the platform's refusal to use it ends it.

// Partner implements KMS.
func (k *LocalKEK) Partner(id string) (KEK, error) {
	m := hmac.New(sha256.New, k.key)
	m.Write([]byte("a partner's key: " + id))
	return NewLocalKEK(id, m.Sum(nil))
}

// Create implements KMS.
func (k *LocalKEK) Create(_ context.Context, tenantID string) (string, error) {
	return k.id + ":" + tenantID, nil
}

// Destroy implements KMS.
func (k *LocalKEK) Destroy(context.Context, string) (time.Time, error) {
	return time.Now().Add(destroyAfter), nil
}
