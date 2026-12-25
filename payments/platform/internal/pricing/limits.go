package pricing

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Limits on what the platform advances (docs/07 §1.4). A merchant's risk tier sets how much may
// be advanced and not yet settled by the schemes, and the share of each advance held back in
// the rolling reserve.

// Limit is one tier's.
type Limit struct {
	// ExposureDays caps what is advanced and not yet settled at this many days of the
	// merchant's average volume.
	ExposureDays int
	// ReserveBps is the part of each advance held in the merchant's reserve, in basis points.
	ReserveBps int64
	// Starting is the least the exposure limit is (centavos): what a merchant with little or no
	// history may be advanced.
	Starting int64
}

// Limits by tier. A tier that is not listed is advanced nothing.
type Limits map[string]Limit

// ReserveDays is how long a reserve is held by default: a chargeback's usual window.
const ReserveDays = 90

// VolumeDays is the window average volume is measured over.
const VolumeDays = 30

// DefaultLimits are docs/07 §1.4's figures for tiers A and C. The specification leaves B open:
// 15 days lets a merchant with half its sales on single-payment credit settle all of them
// instantly, and with no reserve only a merchant whose risk rose has money held back.
var DefaultLimits = Limits{
	"A": {ExposureDays: 30, ReserveBps: 0, Starting: 5_000_000},
	"B": {ExposureDays: 15, ReserveBps: 0, Starting: 2_000_000},
	"C": {ExposureDays: 3, ReserveBps: 1000, Starting: 200_000},
}

// Exposure is the most that may be advanced and unsettled at once for a merchant of tier whose
// receivables of the last VolumeDays days add up to volume.
func (l Limits) Exposure(tier string, volume int64) int64 {
	t, ok := l[tier]
	if !ok {
		return 0
	}
	return max(t.Starting, volume*int64(t.ExposureDays)/VolumeDays)
}

// Reserve is the part of an advance held in the reserve, rounded half up: a share of the amount
// advanced, and never more than what the fee leaves of it.
func (l Limits) Reserve(tier string, amount, fee int64) int64 {
	t, ok := l[tier]
	if !ok || amount <= fee {
		return 0
	}
	return min(bps(amount, t.ReserveBps), amount-fee)
}

// Tiers from the best to the worst.
var tiers = []string{"A", "B", "C", "D"}

// Better reports whether tier a is above tier b on the scale.
func Better(a, b string) bool { return slices.Contains(tiers, a) && a < b }

// Lower is the tier steps levels below tier, D at the lowest. A tier outside the scale is
// taken as D: nothing is advanced on a tier nobody defined.
func Lower(tier string, steps int) string {
	for i, t := range tiers {
		if t == tier {
			return tiers[min(i+max(steps, 0), len(tiers)-1)]
		}
	}
	return tiers[len(tiers)-1]
}

// ParseLimits reads "tier:days:reserve_bps:starting" for each tier, separated by commas:
// "A:30:0:5000000,B:15:0:2000000,C:3:1000:200000".
func ParseLimits(s string) (Limits, error) {
	out := Limits{}
	for _, part := range strings.Split(s, ",") {
		f := strings.Split(strings.TrimSpace(part), ":")
		if len(f) != 4 {
			return nil, fmt.Errorf("%q is not tier:days:reserve_bps:starting", part)
		}
		if f[0] != "A" && f[0] != "B" && f[0] != "C" {
			return nil, fmt.Errorf("tier %q: limits are set for A, B and C (D is advanced nothing)", f[0])
		}
		if _, dup := out[f[0]]; dup {
			return nil, fmt.Errorf("tier %s is set twice", f[0])
		}
		days, err := strconv.Atoi(f[1])
		if err != nil || days < 0 || days > 365 {
			return nil, fmt.Errorf("tier %s: days are 0 to 365", f[0])
		}
		reserve, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil || reserve < 0 || reserve > 5000 {
			return nil, fmt.Errorf("tier %s: the reserve is 0 to 5000 basis points", f[0])
		}
		starting, err := strconv.ParseInt(f[3], 10, 64)
		if err != nil || starting < 0 {
			return nil, fmt.Errorf("tier %s: the starting limit is a number of centavos", f[0])
		}
		out[f[0]] = Limit{ExposureDays: days, ReserveBps: reserve, Starting: starting}
	}
	return out, nil
}
