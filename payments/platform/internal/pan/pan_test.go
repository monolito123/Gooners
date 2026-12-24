package pan

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestValid(t *testing.T) {
	for s, want := range map[string]bool{
		"4111111111111111": true, "5555555555554444": true, "378282246310005": true, "4111111111111112": false,
		"41111111111": false, "41111111111111111111": false, "4111 1111 1111 1111": false, "": false, "411111111111111a": false,
	} {
		if Valid(s) != want {
			t.Errorf("Valid(%q) = %v", s, !want)
		}
	}
}

func TestMask(t *testing.T) {
	for in, want := range map[string]string{
		"4111111111111111":                            "[card number]",
		"card 4111 1111 1111 1111 refused":            "card [card number] refused",
		"card 4111-1111-1111-1111, 5555555555554444.": "card [card number], [card number].",
		"amex 378282246310005":                        "amex [card number]",
		"track 4111111111111111=30122010000":          "track [card number]=30122010000",
		"5A084111111111111111":                        "5A[card number]", // in a chip's data
		"cartão 4111111111111111 é inválido":          "cartão [card number] é inválido",
		"4111111111111112":                            "4111111111111112", // no card ends like that
		"pi_01MAMRC0Q0620H43BJJG7M5V2H":               "pi_01MAMRC0Q0620H43BJJG7M5V2H",
		"rrn 635919004211 at 1545678901234":           "rrn 635919004211 at 1545678901234",
		"00000000-0000-4000-8000-0000000000aa":        "00000000-0000-4000-8000-0000000000aa",
		"2026-12-24 19:18:42":                         "2026-12-24 19:18:42",
		"":                                            "", "no digits": "no digits", "7": "7", "7 ": "7 ", "- 7": "- 7",
	} {
		if got := Mask(in); got != want {
			t.Errorf("Mask(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHide(t *testing.T) {
	var out bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{ReplaceAttr: Hide}))
	const n = "4111111111111111"
	log.With("before", n).Error("card "+n, "err", fmt.Errorf("vault: %w", errors.New("no "+n)), "map", map[string]any{"pan": n, "list": []string{n}},
		"number", json.Number(n), "fine", map[string]int{"a": 1}, "count", 3, slog.Group("g", "in", n))
	if s := out.String(); strings.Contains(s, "4111") || strings.Count(s, masked) != 7 || !strings.Contains(s, `"fine":{"a":1},"count":3`) || !strings.Contains(s, `"err":"vault: no [card number]"`) {
		t.Fatal(s)
	}
	// An attribute that is not there stays so (trace.Attr without a trace).
	out.Reset()
	if log.Info("line", slog.Attr{}); strings.Count(out.String(), ":") != 5 { // the time has two of its own
		t.Error(out.String())
	}
}
