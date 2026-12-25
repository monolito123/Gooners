package vault

import (
	"bytes"
	"context"
	"crypto/rand"
	"strings"
	"testing"
)

func TestKMSKEKs(t *testing.T) {
	ctx := context.Background()
	aws, gcp := newFake(t).clouds()

	for _, k := range []KEK{aws, gcp} {
		dek := make([]byte, 32)
		rand.Read(dek)
		w, err := k.Wrap(ctx, dek)
		if err != nil {
			t.Fatalf("%s wrap: %v", k.ID(), err)
		}
		if bytes.Contains(w, dek) {
			t.Fatalf("%s: the wrapped key contains the key", k.ID())
		}
		got, err := k.Unwrap(ctx, w)
		if err != nil || !bytes.Equal(got, dek) {
			t.Fatalf("%s unwrap: %v", k.ID(), err)
		}
		w[len(w)-1] ^= 1
		if _, err := k.Unwrap(ctx, w); err == nil {
			t.Fatalf("%s: a tampered blob unwrapped", k.ID())
		}
	}

	// What was sealed for one purpose opens for no other, with the same key: the platform's servers
	// may use every key of the vault, and must not open the signer's.
	dek := make([]byte, 32)
	signer, signerG := *aws, *gcp
	signer.Context, signerG.AAD = NewAWSKMS("", "", ForSigner).Context, []byte(ForSigner)
	for _, k := range [][2]KEK{{&signer, aws}, {aws, &signer}, {&signerG, gcp}, {gcp, &signerG}} {
		w, err := k[0].Wrap(ctx, dek)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := k[1].Unwrap(ctx, w); err == nil {
			t.Fatalf("%s: unwrapped for another purpose", k[0].ID())
		}
	}
	// An unknown key is an error, not a fallback.
	other := *aws
	other.KeyID = "alias/unknown"
	if _, err := other.Wrap(ctx, dek); err == nil || !strings.Contains(err.Error(), "NotFoundException") {
		t.Fatalf("unknown key: %v", err)
	}
	if aws.ID() != "aws-kms:alias/goonerspay-vault" || !strings.HasPrefix(gcp.ID(), "gcp-kms:projects/") {
		t.Fatal(aws.ID(), gcp.ID())
	}
}
