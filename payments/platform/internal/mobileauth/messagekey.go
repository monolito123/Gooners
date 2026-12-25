package mobileauth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/btcsuite/btcd/btcec/v2/schnorr"

	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// MessageKey is what a running phone signs and reads the messages of its shop's other phones with
// (docs/03 §4.6). It makes one each time the app starts and keeps it in memory. Its device key, which
// a finger unlocks at login, says whose it is; so another phone can check that by itself, against the
// shop's device keys, without asking the platform.
type MessageKey struct {
	PubKey    string `json:"pubkey"`
	ExpiresAt string `json:"expires_at"` // RFC 3339 in UTC, whole seconds: the signature covers these very characters
	Sig       string `json:"sig"`
}

// MessageKeyLife is how long a device key vouches for a message key: a day's work.
const MessageKeyLife = 24 * time.Hour

// what the device key signs. It cannot be taken for an event's ID, which is the hash of a JSON array.
func (k MessageKey) digest(devicePub string) []byte {
	h := sha256.Sum256([]byte("goonerspay/v1/message-key:" + devicePub + ":" + k.PubKey + ":" + k.ExpiresAt))
	return h[:]
}

// Verify checks that the device key devicePub vouches for the message key now.
func (k MessageKey) Verify(devicePub string, now time.Time) error {
	until, err := time.Parse("2006-01-02T15:04:05Z", k.ExpiresAt)
	if err != nil {
		return fmt.Errorf("expires_at is not a time in UTC")
	}
	if !now.Before(until) || until.After(now.Add(MessageKeyLife+MaxSkew)) {
		return fmt.Errorf("expires_at is over, or more than a day away")
	}
	if !lowerHex(k.PubKey, 32) || !lowerHex(k.Sig, 64) {
		return fmt.Errorf("malformed")
	}
	pub, _ := hex.DecodeString(k.PubKey)
	if _, err := schnorr.ParsePubKey(pub); err != nil {
		return fmt.Errorf("pubkey: %v", err)
	}
	dev, err := hex.DecodeString(devicePub)
	if err != nil {
		return fmt.Errorf("device key: %v", err)
	}
	key, err := schnorr.ParsePubKey(dev)
	if err != nil {
		return fmt.Errorf("device key: %v", err)
	}
	raw, _ := hex.DecodeString(k.Sig)
	sig, err := schnorr.ParseSignature(raw)
	if err != nil || !sig.Verify(k.digest(devicePub), key) {
		return fmt.Errorf("the device key did not sign it")
	}
	return nil
}

func lowerHex(s string, bytes int) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == bytes && hex.EncodeToString(b) == s
}

// SignMessageKey vouches for a message key with a device key, as the apps do at login. aux is BIP-340
// auxiliary randomness; pass nil outside test vectors.
func SignMessageKey(device nostr.Keys, messagePub string, until time.Time, aux *[32]byte) (MessageKey, error) {
	k := MessageKey{PubKey: messagePub, ExpiresAt: until.UTC().Format("2006-01-02T15:04:05Z")}
	if aux == nil {
		aux = new([32]byte)
		if _, err := rand.Read(aux[:]); err != nil {
			return k, err
		}
	}
	sig, err := schnorr.Sign(device.Secret, k.digest(device.PubHex), schnorr.CustomNonce(*aux))
	if err != nil {
		return k, err
	}
	k.Sig = hex.EncodeToString(sig.Serialize())
	return k, nil
}
