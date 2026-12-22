package risk

import "testing"

func TestProgrammeLevels(t *testing.T) {
	visa, mc := DefaultProgrammes[0], DefaultProgrammes[1]
	for _, c := range []struct {
		p               Programme
		disputes, sales int64
		want            string
	}{
		{visa, 0, 0, WatchOK},
		{visa, 2, 10, WatchOK},             // a small merchant's bad week, below the minimum
		{visa, 3, 10_000, WatchOK},         // 3 bps
		{visa, 9, 1_001, WatchOK},          // 89 bps: just under 60% of 150
		{visa, 9, 1_000, WatchClose},       // 90 bps
		{visa, 1_499, 50_000, WatchClose},  // 299 bps, but one short of Visa's count
		{visa, 1_500, 100_000, WatchOver},  // 150 bps and 1,500
		{visa, 1_500, 100_001, WatchClose}, // 149 bps
		{mc, 100, 6_666, WatchOver},        // 150 bps and 100
		{mc, 99, 6_000, WatchClose},
		{mc, 3, 0, WatchClose}, // chargebacks with no sales the month before
	} {
		if got := c.p.Level(c.disputes, c.sales); got != c.want {
			t.Errorf("%s, %d of %d: %s, want %s", c.p.Name, c.disputes, c.sales, got, c.want)
		}
	}
}

func TestSuddenChanges(t *testing.T) {
	for _, c := range []struct {
		week, before int64
		want         bool
	}{{2, 0, false}, {3, 0, true}, {3, 4, true}, {3, 5, false}, {9, 12, true}, {9, 13, false}} {
		if got := FraudSpike(c.week, c.before); got != c.want {
			t.Errorf("FraudSpike(%d, %d) = %t", c.week, c.before, got)
		}
	}
	for _, c := range []struct {
		n, median, baseN, base int64
		want                   bool
	}{{10, 20_000, 20, 5_000, true}, {9, 20_000, 20, 5_000, false}, {10, 20_000, 19, 5_000, false}, {10, 19_999, 20, 5_000, false},
		{10, 9_999, 20, 1_000, false} /* R$ 10 to R$ 99 is no risk worth a downgrade */, {10, 20_000, 0, 0, false}} {
		if got := TicketShift(c.n, c.median, c.baseN, c.base); got != c.want {
			t.Errorf("TicketShift(%+v) = %t", c, got)
		}
	}
}

func TestParseProgrammes(t *testing.T) {
	ps, err := ParseProgrammes("visa:150:1500, mastercard:150:100,elo:200:50")
	if err != nil || len(ps) != 3 || ps[0] != DefaultProgrammes[0] || ps[1] != DefaultProgrammes[1] || ps[2] != (Programme{Name: "elo", Brand: "elo", RatioBps: 200, Count: 50}) {
		t.Fatalf("%v %v", ps, err)
	}
	for _, bad := range []string{"", "visa", "visa:150", "amex:1:1", "visa:0:1", "visa:10001:1", "visa:150:0", "visa:1:1,visa:2:2", "visa:x:1", "visa:1:x"} {
		if ps, err := ParseProgrammes(bad); err == nil {
			t.Errorf("%q was accepted: %v", bad, ps)
		}
	}
}
