package ots_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"

	"github.com/monolito123/Gooners/payments/platform/internal/ots"
	"github.com/monolito123/Gooners/payments/platform/internal/ots/otstest"
)

func TestAdvance(t *testing.T) {
	ctx := context.Background()
	alice, bob := otstest.New(), otstest.New()
	defer alice.Close()
	defer bob.Close()
	c := alice.Client(alice.URL, bob.URL)
	digest := sha256.Sum256([]byte("a day's root"))

	// One calendar is down: the other's promise is kept, and the first is asked again later.
	bob.Down.Store(true)
	proof, block, err := c.Advance(ctx, digest[:], nil)
	if proof == nil || block != nil || err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("with a calendar down: %d bytes, %+v, %v", len(proof), block, err)
	}
	if _, err := c.Verify(ctx, digest[:], proof); !errors.Is(err, ots.ErrPending) {
		t.Fatalf("a promise is not a date: %v", err)
	}
	bob.Down.Store(false)
	both, block, err := c.Advance(ctx, digest[:], proof)
	if err != nil || block != nil || len(both) <= len(proof) || !bytes.Contains(both, []byte(alice.URL)) || !bytes.Contains(both, []byte(bob.URL)) {
		t.Fatalf("both calendars: %d bytes, %+v, %v", len(both), block, err)
	}
	if again, _, err := c.Advance(ctx, digest[:], both); err != nil || !bytes.Equal(again, both) {
		t.Fatalf("a proof that waits changed: %v", err)
	}

	// In a block, but not deep enough to be final; then final.
	alice.Mine(5)
	if _, block, err := c.Advance(ctx, digest[:], both); err != nil || block != nil {
		t.Fatalf("five blocks deep: %+v %v", block, err)
	}
	alice.Mine(1)
	bob.Down.Store(true) // one calendar is enough
	done, block, err := c.Advance(ctx, digest[:], both)
	if err != nil || block == nil || block.Height != 900_000 || len(block.Hash) != 64 {
		t.Fatalf("confirmed: %+v %v", block, err)
	}
	if bytes.Contains(done, []byte("http")) {
		t.Fatal("a finished proof still names calendars")
	}
	if b, err := c.Verify(ctx, digest[:], done); err != nil || *b != *block {
		t.Fatalf("the finished proof: %+v %v", b, err)
	}

	// The proof is of this digest only, and every byte of it counts.
	other := sha256.Sum256([]byte("another day's root"))
	if _, err := c.Verify(ctx, other[:], done); err == nil {
		t.Fatal("a proof verified another digest")
	}
	for i := range done {
		bad := bytes.Clone(done)
		bad[i] ^= 1
		if _, err := c.Verify(ctx, digest[:], bad); err == nil {
			t.Fatalf("a proof with byte %d changed verified", i)
		}
	}
	if _, err := c.Verify(ctx, digest[:], append(bytes.Clone(done), 0)); err == nil {
		t.Fatal("a proof with a byte more verified")
	}
	// RIPEMD-160, which only proofs from before 2016 use.
	old := append(bytes.Clone(done[:bytes.Index(done, digest[:])+len(digest)]), 0x03)
	if _, err := c.Verify(ctx, digest[:], old); err == nil || !strings.Contains(err.Error(), "operation 0x3") {
		t.Fatalf("an operation calendars do not use: %v", err)
	}
	// An explorer cannot make a block up: this chain's work is not Bitcoin's.
	c.Easiest = nil
	if _, err := c.Verify(ctx, digest[:], done); err == nil || !strings.Contains(err.Error(), "proof of work") {
		t.Fatalf("an easy block: %v", err)
	}
}

// A calendar that names the wrong block is reported, and its word is not kept.
func TestForgedConfirmation(t *testing.T) {
	ctx := context.Background()
	s := otstest.New()
	defer s.Close()
	c := s.Client(s.URL)
	digest := sha256.Sum256([]byte("a day's root"))
	proof, _, err := c.Advance(ctx, digest[:], nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Mine(8)
	s.Forge.Store(true)
	next, block, err := c.Advance(ctx, digest[:], proof)
	if block != nil || err == nil || !strings.Contains(err.Error(), "does not lead to block") || !bytes.Equal(next, proof) {
		t.Fatalf("forged: %+v %v", block, err)
	}
	s.Forge.Store(false)
	if _, block, err = c.Advance(ctx, digest[:], proof); err != nil || block == nil {
		t.Fatalf("honest again: %+v %v", block, err)
	}
}

func FuzzVerify(f *testing.F) {
	s := otstest.New()
	defer s.Close()
	c := s.Client(s.URL)
	digest := sha256.Sum256([]byte("a day's root"))
	proof, _, err := c.Advance(context.Background(), digest[:], nil)
	if err != nil {
		f.Fatal(err)
	}
	head := bytes.Index(proof, digest[:]) + len(digest)
	f.Add(proof[head:])
	f.Add([]byte("\xff\x00\x05\x88\x96\x0d\x73\xd7\x19\x01\x01\x01\x08\x00\x05\x88\x96\x0d\x73\xd7\x19\x01\x01\x01"))
	f.Fuzz(func(t *testing.T, body []byte) {
		if _, err := c.Verify(context.Background(), digest[:], append(bytes.Clone(proof[:head]), body...)); err == nil {
			t.Fatal("an unconfirmed digest verified")
		}
	})
}
