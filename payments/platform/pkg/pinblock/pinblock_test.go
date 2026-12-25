package pinblock

import (
	"encoding/hex"
	"strings"
	"testing"
)

func TestFormat0(t *testing.T) {
	for _, c := range []struct{ pin, pan, want string }{
		{"1234", "4012345678909", "041274EDCBA9876F"},    // ANSI X9.24-1 Annex A's PIN and PAN
		{"1234", "4111111111111111", "041225EEEEEEEEEE"}, // the PAN's 12 rightmost digits before the check digit
		{"92389", "5555555555554444", "05926DCAAAAAABBB"},
		{"123456789012", "400000000004", "0C123056789012FF"}, // a short PAN, zero-filled
	} {
		b, err := Format0(c.pin, c.pan)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.ToUpper(hex.EncodeToString(b)); got != c.want {
			t.Errorf("Format0(%s, %s) = %s, want %s", c.pin, c.pan, got, c.want)
		}
		pin, err := PINFromFormat0(b, c.pan)
		if err != nil || pin != c.pin {
			t.Errorf("PINFromFormat0 = %q, %v", pin, err)
		}
	}
}

func TestRefusals(t *testing.T) {
	for _, pin := range []string{"123", "1234567890123", "12a4", ""} {
		if _, err := Format0(pin, "4111111111111111"); err == nil {
			t.Errorf("PIN %q accepted", pin)
		}
	}
	for _, pan := range []string{"41111111111", "41111111111111111111", "4111-1111"} {
		if _, err := Format0("1234", pan); err == nil {
			t.Errorf("PAN %q accepted", pan)
		}
	}
	b, _ := Format0("1234", "4111111111111111")
	// Another card's block: the PAN fields differ, so the filler is no longer all F.
	if _, err := PINFromFormat0(b, "5555555555554444"); err == nil {
		t.Error("a block read with another card's PAN")
	}
	if _, err := PINFromFormat0(b[:7], "4111111111111111"); err == nil {
		t.Error("a short block accepted")
	}
	format1, _ := hex.DecodeString("141234FFFFFFFFFF")
	if _, err := PINFromFormat0(xor(format1, mustField(t, "4111111111111111")), "4111111111111111"); err == nil {
		t.Error("a format 1 control field accepted")
	}
	long, _ := hex.DecodeString("0D12345678901234")
	if _, err := PINFromFormat0(xor(long, mustField(t, "4111111111111111")), "4111111111111111"); err == nil {
		t.Error("a 13-digit length accepted")
	}
}

func mustField(t *testing.T, pan string) []byte {
	t.Helper()
	f, err := panField(pan)
	if err != nil {
		t.Fatal(err)
	}
	return f
}
