package mobileauth

import (
	"strings"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// A phone's device key vouches for the key its app reads messages with (docs/03 §4.6): for that key,
// for itself, until the time it wrote, and for a day at most.
func TestMessageKey(t *testing.T) {
	device, _ := nostr.KeysFromHex(strings.Repeat("11", 32))
	other, _ := nostr.KeysFromHex(strings.Repeat("22", 32))
	message, _ := nostr.KeysFromHex(strings.Repeat("33", 32))
	now := time.Date(2026, 10, 29, 17, 0, 0, 0, time.UTC)
	good, err := SignMessageKey(device, message.PubHex, now.Add(MessageKeyLife), nil)
	if err != nil {
		t.Fatal(err)
	}
	if good.ExpiresAt != "2026-10-30T17:00:00Z" {
		t.Fatalf("expires_at %s", good.ExpiresAt)
	}
	for _, at := range []time.Time{now, now.Add(-MaxSkew), now.Add(MessageKeyLife - time.Second)} {
		if err := good.Verify(device.PubHex, at); err != nil {
			t.Fatalf("at %s: %v", at, err)
		}
	}
	change := func(f func(*MessageKey)) MessageKey { k := good; f(&k); return k }
	signed := func(pub string, until time.Time) MessageKey {
		k, _ := SignMessageKey(device, pub, until, nil)
		return k
	}
	for name, c := range map[string]struct {
		k      MessageKey
		device string
		at     time.Time
	}{
		"over":                  {good, device.PubHex, now.Add(MessageKeyLife)},
		"more than a day away":  {signed(message.PubHex, now.Add(MessageKeyLife+2*MaxSkew)), device.PubHex, now},
		"another device":        {good, other.PubHex, now},
		"another message key":   {change(func(k *MessageKey) { k.PubKey = other.PubHex }), device.PubHex, now},
		"a longer life":         {change(func(k *MessageKey) { k.ExpiresAt = "2026-10-30T17:00:01Z" }), device.PubHex, now},
		"another spelling":      {change(func(k *MessageKey) { k.ExpiresAt = "2026-10-30T14:00:00-03:00" }), device.PubHex, now},
		"upper case":            {signed(strings.ToUpper(message.PubHex), now.Add(time.Hour)), device.PubHex, now},
		"a short signature":     {change(func(k *MessageKey) { k.Sig = k.Sig[2:] }), device.PubHex, now},
		"no point of the curve": {signed(strings.Repeat("ff", 32), now.Add(time.Hour)), device.PubHex, now},
		"nothing":               {MessageKey{}, device.PubHex, now},
		"no device":             {good, "", now},
	} {
		if err := c.k.Verify(c.device, c.at); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
