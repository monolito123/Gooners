package pricing

import "testing"

func TestLimits(t *testing.T) {
	l := DefaultLimits
	for _, c := range []struct {
		tier   string
		volume int64
		want   int64
	}{
		{"A", 0, 5_000_000},                         // no history: the starting limit
		{"A", 30_000_000, 30_000_000},               // R$ 10.000 a day: thirty days of it
		{"B", 30_000_000, 15_000_000},               // fifteen
		{"C", 30_000_000, 3_000_000},                // three
		{"C", 3_000_000, 300_000},                   // above its starting limit
		{"C", 1_000_000, 200_000},                   // below it
		{"D", 30_000_000, 0},                        // advanced nothing
		{"", 30_000_000, 0},                         // nor is a tier nobody defined
		{"B", 9_000_000_000_000, 4_500_000_000_000}, // no overflow at the rails' largest amounts
	} {
		if got := l.Exposure(c.tier, c.volume); got != c.want {
			t.Errorf("exposure %s of %d = %d, want %d", c.tier, c.volume, got, c.want)
		}
	}
	for _, c := range []struct {
		tier              string
		amount, fee, want int64
	}{{"A", 10_000, 0, 0}, {"B", 10_000, 0, 0}, {"C", 10_000, 0, 1_000}, {"C", 10_000, 160, 1_000}, {"C", 12_345, 0, 1_235}, {"C", 4, 0, 0}, {"C", 5, 0, 1},
		{"C", 100, 95, 5} /* only what the fee leaves */, {"C", 100, 100, 0}, {"D", 10_000, 0, 0}, {"C", -5, 0, 0}} {
		if got := l.Reserve(c.tier, c.amount, c.fee); got != c.want {
			t.Errorf("reserve %s of %d less %d = %d, want %d", c.tier, c.amount, c.fee, got, c.want)
		}
	}
}

func TestLower(t *testing.T) {
	for _, c := range []struct {
		tier  string
		steps int
		want  string
	}{{"A", 0, "A"}, {"A", 1, "B"}, {"B", 1, "C"}, {"B", 2, "D"}, {"C", 5, "D"}, {"D", 0, "D"}, {"B", -1, "B"}, {"gold", 0, "D"}} {
		if got := Lower(c.tier, c.steps); got != c.want {
			t.Errorf("Lower(%s, %d) = %s, want %s", c.tier, c.steps, got, c.want)
		}
	}
}

func TestBetter(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"A", "B", true}, {"B", "B", false}, {"C", "B", false}, {"D", "B", false}, {"", "B", false}, {"AA", "B", false}} {
		if got := Better(c.a, c.b); got != c.want {
			t.Errorf("Better(%q, %q) = %t", c.a, c.b, got)
		}
	}
}

func TestParseLimits(t *testing.T) {
	l, err := ParseLimits("A:30:0:5000000, B:15:0:2000000,C:3:1000:200000")
	if err != nil || len(l) != 3 || l["A"] != DefaultLimits["A"] || l["B"] != DefaultLimits["B"] || l["C"] != DefaultLimits["C"] {
		t.Fatalf("the defaults written out: %v %v", l, err)
	}
	for _, bad := range []string{"", "A", "A:30:0", "D:1:0:0", "A:30:0:1,A:3:0:1", "A:366:0:1", "A:-1:0:1", "A:30:5001:1", "A:30:0:-1", "A:x:0:1", "A:30:y:1", "A:30:0:z"} {
		if l, err := ParseLimits(bad); err == nil {
			t.Errorf("%q was accepted: %v", bad, l)
		}
	}
}
