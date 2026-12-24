package payments

import (
	"regexp"
	"testing"
)

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{
		"Café Aurora & Cia.":             "cafe-aurora-cia",
		"  PÃO   de Açúcar  ":            "pao-de-acucar",
		"R$ 10,00 / mês":                 "r-10-00-mes",
		"--Ação!--":                      "acao",
		"日本":                             "",
		"":                               "",
		"Straße 5":                       "stra-e-5",
		"assinatura de dezembro de 2026": "assinatura-de-dezembro",
		"assinatura de dezembros":        "assinatura-de-dezembro",
	} {
		if got := slug(in, 22); got != want {
			t.Errorf("slug(%q) = %q, want %q", in, got, want)
		}
	}
	// Cut right after a word: no hyphen is left at the end.
	if got := slug("assinatura de dezembro", 14); got != "assinatura-de" {
		t.Errorf("cut: %q", got)
	}
}

func TestNumbered(t *testing.T) {
	for i, want := range []string{"cafe", "cafe-2", "cafe-3"} {
		if got := numbered("cafe", i); got != want {
			t.Errorf("try %d: %q", i, got)
		}
	}
}

func TestUnguessable(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		s := unguessable(10)
		if !regexp.MustCompile(`^[a-hj-kmnp-tv-z0-9]{10}$`).MatchString(s) || seen[s] {
			t.Fatalf("%q", s)
		}
		seen[s] = true
	}
}

func TestReservedName(t *testing.T) {
	for _, name := range []string{"goonerspay", "goonerspay-loja", "loja-goonerspay", "goo-ners-pay", "inbox", "inbox-20261224", "receipts", "transparency", "suporte", "banco-central"} {
		if !reservedName(name) {
			t.Errorf("%s is free", name)
		}
	}
	for _, name := range []string{"cafe-aurora", "gooners", "suporte-tecnico-do-ze", "pix-do-ze"} {
		if reservedName(name) {
			t.Errorf("%s is kept", name)
		}
	}
}
