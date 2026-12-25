package ids

import (
	"strings"
	"testing"
	"time"
)

func TestULID(t *testing.T) {
	a := ULIDAt(time.UnixMilli(1793295730000))
	if !Valid(a) || !strings.HasPrefix(a, "01") {
		t.Fatalf("invalid %s", a)
	}
	b := ULIDAt(time.UnixMilli(1793295730001))
	if a[:10] >= b[:10] {
		t.Fatalf("not time-sortable: %s %s", a, b)
	}
	seen := map[string]bool{}
	for i := 0; i < 10000; i++ {
		u := ULID()
		if seen[u] || !Valid(u) {
			t.Fatalf("duplicate or invalid %s", u)
		}
		seen[u] = true
	}
	if Valid("01JBK3Z9Y8X7W6V5U4T3S2R1Q0") {
		t.Fatal("U is not a Crockford character")
	}
}

func TestFromSeedAt(t *testing.T) {
	at := time.UnixMilli(1793295730000)
	a, b, later := FromSeedAt("pi", at, []byte("x")), FromSeedAt("pi", at, []byte("y")), FromSeedAt("pi", at.Add(time.Millisecond), []byte("x"))
	if a != FromSeedAt("pi", at, []byte("x")) || a == b || !Valid(a[3:]) || a[:13] != b[:13] || later <= a || later <= b || a[3:13] != ULIDAt(at)[:10] {
		t.Fatalf("%s %s %s", a, b, later)
	}
}

func TestFromSeed(t *testing.T) {
	a, b := FromSeed("tr", []byte("tenant\nkey-1")), FromSeed("tr", []byte("tenant\nkey-1"))
	if a != b || !strings.HasPrefix(a, "tr_") || !Valid(a[3:]) || a == FromSeed("tr", []byte("tenant\nkey-2")) {
		t.Fatalf("%s %s", a, b)
	}
}
