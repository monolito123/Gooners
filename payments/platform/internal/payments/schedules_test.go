package payments

import (
	"testing"
	"time"
)

// A standing payout's dates are Brasília's, and a month without its day has a last one.
func TestStandingPayoutDates(t *testing.T) {
	at := func(s string) time.Time {
		x, err := time.ParseInLocation("2006-01-02 15:04:05", s, brt)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	daily := PayoutSchedule{Frequency: "daily", Time: "18:00"}
	friday := PayoutSchedule{Frequency: "weekly", Weekday: 5, Time: "09:30"}
	sunday := PayoutSchedule{Frequency: "weekly", Weekday: 7, Time: "00:00"}
	fifth := PayoutSchedule{Frequency: "monthly", Day: 5, Time: "12:00"}
	last := PayoutSchedule{Frequency: "monthly", Day: 31, Time: "23:59"}
	for _, c := range []struct {
		p           PayoutSchedule
		after, want string
	}{
		{daily, "2026-12-24 17:59:59", "2026-12-24 18:00:00"},
		{daily, "2026-12-24 18:00:00", "2026-12-25 18:00:00"},
		{daily, "2026-12-31 18:00:01", "2027-01-01 18:00:00"},
		{friday, "2026-12-24 12:00:00", "2026-12-25 09:30:00"},
		{friday, "2026-12-25 09:29:59", "2026-12-25 09:30:00"},
		{friday, "2026-12-25 09:30:00", "2027-01-01 09:30:00"},
		{sunday, "2026-12-26 23:59:59", "2026-12-27 00:00:00"},
		{sunday, "2026-12-27 00:00:00", "2027-01-03 00:00:00"},
		{fifth, "2026-12-05 11:59:59", "2026-12-05 12:00:00"},
		{fifth, "2026-12-05 12:00:00", "2027-01-05 12:00:00"},
		{last, "2027-01-31 23:59:00", "2027-02-28 23:59:00"},
		{last, "2028-02-01 00:00:00", "2028-02-29 23:59:00"},
		{last, "2028-02-29 23:59:00", "2028-03-31 23:59:00"},
		{last, "2027-04-01 00:00:00", "2027-04-30 23:59:00"},
	} {
		// The same moment told in UTC, where the day may be the next one, changes nothing.
		for _, from := range []time.Time{at(c.after), at(c.after).UTC()} {
			if got := c.p.after(from); !got.Equal(at(c.want)) {
				t.Errorf("%s after %s: %s, want %s", c.p.when(), from, got, c.want)
			}
		}
	}
	for want, p := range map[string]PayoutSchedule{
		"todo dia às 18:00":                                       daily,
		"toda sexta-feira às 09:30":                               friday,
		"todo domingo às 00:00":                                   sunday,
		"todo mês, no dia 5, às 12:00":                            fifth,
		"todo mês, no dia 31 (ou no último dia do mês), às 23:59": last,
	} {
		if got := p.when(); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
	sunday.Keep, sunday.Minimum, sunday.Destination = 20_000, 5_000, Destination{KeyType: "email", Key: "loja@example.com"}
	if got := sunday.Words(); got != "todo domingo às 00:00, o que passar de R$\u00a0200,00 vai para a chave Pix loja@example.com, se der pelo menos R$\u00a050,00" {
		t.Error(got)
	}
	for want, d := range map[string]Destination{
		"CNPJ 12.345.678/0001-95":              {KeyType: "cnpj", Key: "12345678000195"},
		"CPF 529.982.247-25":                   {KeyType: "cpf", Key: "52998224725"},
		"do telefone +5511987654321":           {KeyType: "phone", Key: "+5511987654321"},
		"loja@example.com":                     {KeyType: "email", Key: "loja@example.com"},
		"123e4567-e89b-42d3-a456-426614174000": {KeyType: "evp", Key: "123e4567-e89b-42d3-a456-426614174000"},
	} {
		if got := d.words(); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
