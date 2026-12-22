package payments

import (
	"strings"
	"testing"
)

// Messages to merchants write amounts and lists as a person in Brazil does.
func TestNoticeWords(t *testing.T) {
	for _, c := range [][2]string{
		{reais(0), "R$ 0,00"}, {reais(5), "R$ 0,05"}, {reais(123_456_789), "R$ 1.234.567,89"}, {reais(100_000), "R$ 1.000,00"}, {reais(-1_050), "-R$ 10,50"},
		{quantity("BTC", 50_000), "0,0005 BTC"}, {quantity("BTC", 100_000_000), "1 BTC"}, {quantity("USDT", 27_966_350), "27,96635 USDT"},
		{quantity("USD", 100_000), "1.000,00 USD"}, {quantity("USD", 50), "0,50 USD"},
		{enumerate([]string{"vendas"}), "vendas"}, {enumerate([]string{"vendas", "saques"}), "vendas e saques"}, {enumerate([]string{"vendas", "saques", "extratos"}), "vendas, saques e extratos"},
	} {
		if got := strings.ReplaceAll(c[0], "\u00a0", " "); got != c[1] {
			t.Errorf("%q, want %q", got, c[1])
		}
	}
}
