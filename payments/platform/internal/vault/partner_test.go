package vault

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/monolito123/Gooners/payments/platform/internal/db"
	"github.com/monolito123/Gooners/payments/platform/internal/testpg"
)

func TestMain(m *testing.M) { testpg.Main(m) }

const (
	ana  = "8b1f1c1e-0000-4000-8000-00000000000a"
	bia  = "8b1f1c1e-0000-4000-8000-00000000000b"
	card = "4111111111111111"
)

// server is one of the platform's servers: they share the database and the KMS.
func server(t *testing.T, pool *pgxpool.Pool, kms KMS, logs *strings.Builder) *Vault {
	t.Helper()
	if logs == nil {
		logs = &strings.Builder{}
	}
	v, err := New(pool, kms, []byte("0123456789abcdef0123456789abcdef"), slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func keyOf(t *testing.T, pool *pgxpool.Pool, tenant string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(t.Context(), `SELECT kek_id FROM partner_keys WHERE tenant_id = $1`, tenant).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// Each partner's data is under a key of its own, and goes with it, whichever KMS holds the keys.
func TestPartnersKeys(t *testing.T) {
	f := newFake(t)
	aws, gcp := f.clouds()
	b := make([]byte, 32)
	rand.Read(b)
	local, _ := NewLocalKEK("local.dev", b) // a key's name may have dots
	for name, kms := range map[string]KMS{"aws": aws, "gcp": gcp, "local": local} {
		t.Run(name, func(t *testing.T) {
			pool, ctx := testpg.Pool(t), t.Context()
			v, creates := server(t, pool, kms, nil), f.creates

			c, err := v.Store(ctx, ana, card)
			if err != nil {
				t.Fatal(err)
			}
			secret, err := v.SealSecret(ctx, ana, "whsec_a", "we_a")
			if err != nil {
				t.Fatal(err)
			}
			bias, err := v.SealSecret(ctx, bia, "whsec_b", "we_b")
			if err != nil {
				t.Fatal(err)
			}
			own, err := v.SealSecret(ctx, Platform, "nobody's yet", "tr_1")
			if err != nil {
				t.Fatal(err)
			}
			a, b := keyOf(t, pool, ana), keyOf(t, pool, bia)
			if a == b || a == kms.ID() || b == kms.ID() {
				t.Fatalf("not a key each: %s and %s, the platform's %s", a, b, kms.ID())
			}
			if !strings.HasPrefix(secret, sealedPrefix+a+".") || !strings.HasPrefix(bias, sealedPrefix+b+".") || !strings.HasPrefix(own, sealedPrefix+kms.ID()+".") {
				t.Fatalf("sealed under another key than its owner's:\n%s\n%s\n%s", secret, bias, own)
			}
			var under string
			if err := pool.QueryRow(ctx, `SELECT kek_id FROM card_vault WHERE token = $1`, c.Token).Scan(&under); err != nil || under != a {
				t.Fatalf("the card is under %s, %v", under, err)
			}
			if name != "local" {
				if f.creates != creates+2 {
					t.Fatalf("%d keys made for two partners", f.creates-creates)
				}
				if k := f.key(a); k.partner != ana || !k.rotates {
					t.Fatalf("the key says it is for %s; rotates: %v", k.partner, k.rotates)
				}
			}

			// Another server finds the same keys, and what it reads is what was sealed.
			other := server(t, pool, kms, nil)
			opens := func(sealed, aad, want string) {
				t.Helper()
				if got, err := other.OpenSecret(ctx, sealed, aad); err != nil || got != want {
					t.Fatalf("opened %q, %v; want %q", got, err, want)
				}
			}
			opens(secret, "we_a", "whsec_a")
			opens(bias, "we_b", "whsec_b")
			opens(own, "tr_1", "nobody's yet")
			if pan, err := other.RevealPAN(ctx, c.Token); err != nil || pan != card {
				t.Fatalf("the card: %q, %v", pan, err)
			}
			if _, err := other.OpenSecret(ctx, secret, "we_b"); err == nil {
				t.Fatal("a secret copied to another record opened")
			}

			// Ana leaves. Her key's end is the end of what it sealed, and of nothing else.
			until, err := kms.Destroy(ctx, a)
			if err != nil || until.Before(time.Now().Add(29*24*time.Hour)) || until.After(time.Now().Add(31*24*time.Hour)) {
				t.Fatalf("destroyed until %s, %v", until, err)
			}
			if again, err := kms.Destroy(ctx, a); err != nil || again.Sub(until).Abs() > time.Second {
				t.Fatalf("asked again: %s, %v; before %s", again, err, until)
			}
			if name != "local" {
				if _, err := other.OpenSecret(ctx, secret, "we_a"); err == nil || errors.Is(err, ErrDestroyed) {
					t.Fatalf("the KMS still opens it: %v", err)
				}
				if Works(ctx, kms, a) == nil {
					t.Fatal("a destroyed key works")
				}
			}
			if _, err := pool.Exec(ctx, `UPDATE partner_keys SET requested_by = 'x', requested_at = now(), reason = 'left', destroyed_by = 'y', destroyed_at = now(), recoverable_until = $2 WHERE tenant_id = $1`, ana, until); err != nil {
				t.Fatal(err)
			}
			if _, err := other.OpenSecret(ctx, secret, "we_a"); !errors.Is(err, ErrDestroyed) {
				t.Fatalf("Ana's secret: %v", err)
			}
			if _, err := other.RevealPAN(ctx, c.Token); !errors.Is(err, ErrDestroyed) {
				t.Fatalf("Ana's card: %v", err)
			}
			if _, err := other.SealSecret(ctx, ana, "more", "we_c"); !errors.Is(err, ErrDestroyed) {
				t.Fatalf("something new for Ana: %v", err)
			}
			if _, err := MakePartnerKey(ctx, pool, kms, ana, slog.Default()); !errors.Is(err, ErrDestroyed) {
				t.Fatalf("a new key for Ana: %v", err)
			}
			opens(bias, "we_b", "whsec_b")
			opens(own, "tr_1", "nobody's yet")

			if name != "local" {
				f.bringBack(a)
			}
			if err := Works(ctx, kms, a); err != nil {
				t.Fatalf("brought back: %v", err)
			}
		})
	}
}

// Many servers sealing the first thing of a partner at once make one key.
func TestOneKeyForManyAtOnce(t *testing.T) {
	f := newFake(t)
	aws, _ := f.clouds()
	pool := testpg.Pool(t)
	var wg sync.WaitGroup
	sealed := make([]string, 8)
	for i := range sealed {
		wg.Go(func() {
			var err error
			if sealed[i], err = server(t, pool, aws, nil).SealSecret(t.Context(), ana, "s", "x"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if f.creates != 1 {
		t.Fatalf("%d keys made for one partner", f.creates)
	}
	for _, s := range sealed {
		if got, err := server(t, pool, aws, nil).OpenSecret(t.Context(), s, "x"); err != nil || got != "s" {
			t.Fatalf("%q, %v", got, err)
		}
	}
}

// A KMS is many machines: a key it just made may be unknown to the next one asked.
func TestANewKeyTakesAMoment(t *testing.T) {
	f := newFake(t)
	f.unknownFor = 3
	aws, gcp := f.clouds()
	for name, kms := range map[string]KMS{"aws": aws, "gcp": gcp} {
		pool, ctx := testpg.Pool(t), t.Context()
		v := server(t, pool, kms, nil)
		s, err := v.SealSecret(ctx, ana, "s", "x")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		k := f.key(keyOf(t, pool, ana))
		if k.unknown = 1; !k.rotates {
			t.Fatalf("%s: the key does not rotate", name)
		}
		if got, err := v.OpenSecret(ctx, s, "x"); err != nil || got != "s" {
			t.Fatalf("%s: %q, %v", name, got, err)
		}
		// One that has been there for long and is not found is an error at once.
		if _, err := pool.Exec(ctx, `UPDATE partner_keys SET created_at = now() - interval '1 hour'`); err != nil {
			t.Fatal(err)
		}
		k.unknown, k.uses = 100, 0
		if _, err := v.OpenSecret(ctx, s, "x"); !errors.Is(err, errNotReady) || k.unknown != 99 {
			t.Fatalf("%s: asked %d times: %v", name, 100-k.unknown, err)
		}
	}
}

// Whoever asked for the first seal going away does not leave a key that no row names; a KMS that
// makes the key and does not let it rotate leaves one that works, and says what is missing.
func TestMakingAKeyIsFinished(t *testing.T) {
	f := newFake(t)
	f.noRotation = true
	aws, gcp := f.clouds()
	pool, logs := testpg.Pool(t), &strings.Builder{}
	v := server(t, pool, aws, logs)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if id, err := MakePartnerKey(gone, pool, aws, ana, v.log); err != nil || id != keyOf(t, pool, ana) {
		t.Fatalf("made %s, %v", id, err)
	}
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "aws kms enable-key-rotation --key-id "+fakeAccount+"00000001") || !strings.Contains(logs.String(), ana) {
		t.Fatalf("logged %s", logs)
	}
	if _, err := v.SealSecret(t.Context(), ana, "s", "x"); err != nil || f.creates != 1 {
		t.Fatalf("%d keys, %v", f.creates, err)
	}

	// Cloud KMS names the key after the partner, so one made without its row is found again.
	if _, err := gcp.Create(t.Context(), bia); err != nil {
		t.Fatal(err)
	}
	made := f.creates
	if _, err := server(t, pool, gcp, nil).SealSecret(t.Context(), bia, "s", "x"); err != nil || f.creates != made {
		t.Fatalf("%d more keys, %v", f.creates-made, err)
	}

	// A KMS that refuses leaves nothing behind, and the next one asked starts again.
	refusing, elsewhere := *aws, *aws.Client
	elsewhere.Region, refusing.Client = "us-east-1", &elsewhere
	const cid = "8b1f1c1e-0000-4000-8000-00000000000c"
	if _, err := MakePartnerKey(t.Context(), pool, &refusing, cid, v.log); err == nil {
		t.Fatal("made without the KMS")
	}
	if _, err := MakePartnerKey(t.Context(), pool, aws, cid, v.log); err != nil {
		t.Fatal(err)
	}
}

// A partner's request opens nothing under another partner's key, whatever it gets hold of.
func TestAPartnerOpensOnlyItsOwn(t *testing.T) {
	aws, _ := newFake(t).clouds()
	pool := testpg.Pool(t)
	v := server(t, pool, aws, nil)
	s, err := v.SealSecret(t.Context(), ana, "s", "x")
	if err != nil {
		t.Fatal(err)
	}
	asAna, asBia := db.WithTenant(t.Context(), ana), db.WithTenant(t.Context(), bia)
	if got, err := v.OpenSecret(asAna, s, "x"); err != nil || got != "s" {
		t.Fatalf("its own: %q, %v", got, err)
	}
	if got, err := v.OpenSecret(asBia, s, "x"); err == nil || !strings.Contains(err.Error(), "no partner's key here") {
		t.Fatalf("another's: %q, %v", got, err)
	}
	// It has its first key made all the same, by the platform.
	if s, err = v.SealSecret(asBia, bia, "t", "y"); err != nil {
		t.Fatal(err)
	}
	if got, err := v.OpenSecret(asBia, s, "y"); err != nil || got != "t" {
		t.Fatalf("its own: %q, %v", got, err)
	}
}

// A card's number stays for as long after its last sale as is asked for.
func TestCardsAreKeptWhileSalesUseThem(t *testing.T) {
	aws, _ := newFake(t).clouds()
	pool := testpg.Pool(t)
	v, ctx := server(t, pool, aws, nil), t.Context()
	const old = "5555555555554444"
	regular, err := v.Store(ctx, ana, card)
	if err != nil {
		t.Fatal(err)
	}
	once, err := v.Store(ctx, ana, old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE card_vault SET last_used_at = now() - interval '10 days'`); err != nil {
		t.Fatal(err)
	}
	if again, err := v.Store(db.WithTenant(ctx, ana), ana, card); err != nil || again.Token != regular.Token || again.Last4 != "1111" || again.BIN != "411111" {
		t.Fatalf("a returning card: %+v, %v", again, err)
	}
	if n, err := v.PurgeCards(ctx, time.Now().Add(-11*24*time.Hour)); err != nil || n != 0 {
		t.Fatalf("deleted %d too early, %v", n, err)
	}
	if n, err := v.PurgeCards(ctx, time.Now().Add(-9*24*time.Hour)); err != nil || n != 1 {
		t.Fatalf("deleted %d, %v", n, err)
	}
	if _, err := v.RevealPAN(ctx, once.Token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the card nobody used: %v", err)
	}
	if pan, err := v.RevealPAN(ctx, regular.Token); err != nil || pan != card {
		t.Fatalf("the regular's: %q, %v", pan, err)
	}
	if back, err := v.Store(ctx, ana, old); err != nil || back.Token == once.Token {
		t.Fatalf("the other one comes back: %+v, %v", back, err)
	}
	if _, err := v.Store(ctx, ana, "4111111111111112"); !errors.Is(err, ErrNumber) {
		t.Fatalf("a number no card has: %v", err)
	}
}
