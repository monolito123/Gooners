// Package vault stores PANs encrypted (docs/04-serverless-backend.md §4.2): each PAN under its
// own AES-256-GCM data key, each data key wrapped by the key-encryption key (KEK) of the partner
// it belongs to (partner.go), plus an HMAC fingerprint for duplicate detection without the PAN.
// It runs in the CDE.
package vault

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/monolito123/Gooners/payments/platform/internal/ids"
)

// KEK wraps data keys. In production it is a key in a KMS (kms.go); LocalKEK exists for
// development and tests only.
type KEK interface {
	ID() string
	Wrap(ctx context.Context, dek []byte) ([]byte, error)
	Unwrap(ctx context.Context, wrapped []byte) ([]byte, error)
}

// LocalKEK is an AES-256-GCM KEK held in process memory. Not for production.
type LocalKEK struct {
	id   string
	key  []byte
	aead cipher.AEAD
}

// NewLocalKEK returns a local KEK from a 32-byte key.
func NewLocalKEK(id string, key []byte) (*LocalKEK, error) {
	a, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	return &LocalKEK{id: id, key: key, aead: a}, nil
}

func (k *LocalKEK) ID() string { return k.id }

func (k *LocalKEK) Wrap(_ context.Context, dek []byte) ([]byte, error) {
	return seal(k.aead, dek, []byte(k.id))
}

func (k *LocalKEK) Unwrap(_ context.Context, w []byte) ([]byte, error) {
	return open(k.aead, w, []byte(k.id))
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errors.New("vault: key must be 32 bytes")
	}
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

func seal(a cipher.AEAD, pt, aad []byte) ([]byte, error) {
	nonce := make([]byte, a.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return a.Seal(nonce, nonce, pt, aad), nil
}

func open(a cipher.AEAD, ct, aad []byte) ([]byte, error) {
	if len(ct) < a.NonceSize() {
		return nil, errors.New("vault: ciphertext too short")
	}
	return a.Open(nil, ct[:a.NonceSize()], ct[a.NonceSize():], aad)
}

// Vault tokenizes and reveals PANs.
type Vault struct {
	pool           *pgxpool.Pool
	kms            KMS
	fingerprintKey []byte
	log            *slog.Logger
}

// New returns a vault. fingerprintKey is a 32-byte HMAC key (kept in the HSM in production).
func New(pool *pgxpool.Pool, kms KMS, fingerprintKey []byte, log *slog.Logger) (*Vault, error) {
	if len(fingerprintKey) < 32 {
		return nil, errors.New("vault: fingerprint key must be at least 32 bytes")
	}
	if log == nil {
		log = slog.Default()
	}
	return &Vault{pool: pool, kms: kms, fingerprintKey: fingerprintKey, log: log}, nil
}

// Card is the non-sensitive view of a stored card.
type Card struct {
	Token       string
	Fingerprint string
	BIN         string
	Last4       string
}

var (
	// ErrNotFound is returned for unknown tokens, and for a card whose number is no longer kept.
	ErrNotFound = errors.New("vault: token not found")
	// ErrNumber is a number no card has.
	ErrNumber = errors.New("vault: PAN fails the Luhn check")
)

// Luhn validates a PAN check digit.
func Luhn(pan string) bool {
	if len(pan) < 12 || len(pan) > 19 {
		return false
	}
	sum, alt := 0, false
	for i := len(pan) - 1; i >= 0; i-- {
		c := pan[i]
		if c < '0' || c > '9' {
			return false
		}
		d := int(c - '0')
		if alt {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		alt = !alt
	}
	return sum%10 == 0
}

// Fingerprint is HMAC-SHA-256(PAN) under the fingerprint key.
func (v *Vault) Fingerprint(pan string) string {
	m := hmac.New(sha256.New, v.fingerprintKey)
	m.Write([]byte(pan))
	return "fp_" + hex.EncodeToString(m.Sum(nil))[:32]
}

// Store encrypts a PAN and returns its token.
func (v *Vault) Store(ctx context.Context, tenantID, pan string) (Card, error) {
	if !Luhn(pan) {
		return Card{}, ErrNumber
	}
	// One record per card and tenant: a returning card reuses its token, so the vault
	// never holds more encrypted copies of a PAN than it needs. This sale starts the time its number
	// is kept again (PurgeCards).
	fp := v.Fingerprint(pan)
	existing := Card{Fingerprint: fp}
	err := v.pool.QueryRow(ctx, `UPDATE card_vault SET last_used_at = now() WHERE token = (SELECT token FROM card_vault WHERE tenant_id = $1 AND fingerprint = $2 ORDER BY created_at LIMIT 1)
		RETURNING token, bin, last4`, tenantID, fp).Scan(&existing.Token, &existing.BIN, &existing.Last4)
	if !errors.Is(err, pgx.ErrNoRows) {
		return existing, err
	}
	dek := make([]byte, 32)
	if _, err := rand.Read(dek); err != nil {
		return Card{}, err
	}
	defer clear(dek)
	a, err := newGCM(dek)
	if err != nil {
		return Card{}, err
	}
	token := ids.New("pm_card")
	ct, err := seal(a, []byte(pan), []byte(token))
	if err != nil {
		return Card{}, err
	}
	wrapped, kekID, err := v.wrap(ctx, tenantID, dek)
	if err != nil {
		return Card{}, err
	}
	c := Card{Token: token, Fingerprint: fp, BIN: pan[:6], Last4: pan[len(pan)-4:]}
	_, err = v.pool.Exec(ctx, `INSERT INTO card_vault (token, tenant_id, fingerprint, bin, last4, pan_ct, dek_wrapped, kek_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, c.Token, tenantID, c.Fingerprint, c.BIN, c.Last4, ct, wrapped, kekID)
	return c, err
}

// PurgeCards deletes the numbers of cards no sale has used since before, and says how many.
func (v *Vault) PurgeCards(ctx context.Context, before time.Time) (int64, error) {
	tag, err := v.pool.Exec(ctx, `DELETE FROM card_vault WHERE last_used_at < $1`, before)
	return tag.RowsAffected(), err
}

// RevealPAN decrypts a PAN for the switch (reversals, refunds). Call it only inside the CDE.
func (v *Vault) RevealPAN(ctx context.Context, token string) (string, error) {
	var ct, wrapped []byte
	var kekID string
	err := v.pool.QueryRow(ctx, `SELECT pan_ct, dek_wrapped, kek_id FROM card_vault WHERE token = $1`, token).Scan(&ct, &wrapped, &kekID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	dek, err := v.unwrap(ctx, kekID, wrapped)
	if err != nil {
		return "", err
	}
	defer clear(dek)
	a, err := newGCM(dek)
	if err != nil {
		return "", err
	}
	pan, err := open(a, ct, []byte(token))
	if err != nil {
		return "", fmt.Errorf("vault: decrypt: %w", err)
	}
	return string(pan), nil
}

// SealSecret encrypts something small of a partner's or the Platform's (a webhook signing secret, a
// person's data) under a fresh data key wrapped by the owner's KEK, bound to aad (the record's ID).
// The result is printable.
func (v *Vault) SealSecret(ctx context.Context, owner, secret, aad string) (string, error) {
	dek := make([]byte, 32)
	if _, err := rand.Read(dek); err != nil {
		return "", err
	}
	defer clear(dek)
	a, err := newGCM(dek)
	if err != nil {
		return "", err
	}
	ct, err := seal(a, []byte(secret), []byte(aad))
	if err != nil {
		return "", err
	}
	wrapped, kekID, err := v.wrap(ctx, owner, dek)
	if err != nil {
		return "", err
	}
	return sealedPrefix + kekID + "." + base64.RawURLEncoding.EncodeToString(wrapped) + "." + base64.RawURLEncoding.EncodeToString(ct), nil
}

const sealedPrefix = "sealed.v1."

// IsSealed reports whether s was produced by SealSecret.
func IsSealed(s string) bool { return strings.HasPrefix(s, sealedPrefix) }

// OpenSecret reverses SealSecret.
func (v *Vault) OpenSecret(ctx context.Context, sealed, aad string) (string, error) {
	parts := strings.Split(sealed, ".")
	n := len(parts)
	if !IsSealed(sealed) || n < 5 {
		return "", errors.New("vault: not a sealed secret")
	}
	wrapped, err1 := base64.RawURLEncoding.DecodeString(parts[n-2])
	ct, err2 := base64.RawURLEncoding.DecodeString(parts[n-1])
	if err1 != nil || err2 != nil {
		return "", errors.New("vault: malformed sealed secret")
	}
	dek, err := v.unwrap(ctx, strings.Join(parts[2:n-2], "."), wrapped) // a key's name may have dots
	if err != nil {
		return "", err
	}
	defer clear(dek)
	a, err := newGCM(dek)
	if err != nil {
		return "", err
	}
	pt, err := open(a, ct, []byte(aad))
	if err != nil {
		return "", fmt.Errorf("vault: decrypt: %w", err)
	}
	return string(pt), nil
}
