package risk

import (
	"fmt"
	"strconv"
	"strings"
)

// The daily watch on each merchant (docs/01 §7.3, docs/07 §1.4): how close it is to the card
// schemes' monitoring programmes, and whether its fraud or its typical sale changed suddenly.

// Programme is a scheme's monitoring programme for merchants. The scheme identifies a merchant
// that meets both thresholds in a month.
type Programme struct {
	Name     string // visa_vamp, mastercard_ecm, elo
	Brand    string
	RatioBps int64 // disputes over sales, by count
	Count    int64 // disputes in the month
	// PriorMonth divides by the sales of the month before, as Mastercard does; otherwise by
	// the same month's.
	PriorMonth bool
}

// DefaultProgrammes are the published merchant thresholds. Visa's are VAMP's for Latin America;
// Visa's fact sheet of 2025 says Brazil's own programme is still to be announced, so the
// thresholds are configuration (DISPUTE_THRESHOLDS). Mastercard's are its Excessive Chargeback
// Merchant tier.
var DefaultProgrammes = []Programme{
	{Name: "visa_vamp", Brand: "visa", RatioBps: 150, Count: 1500},
	{Name: "mastercard_ecm", Brand: "mastercard", RatioBps: 150, Count: 100, PriorMonth: true},
}

// ParseProgrammes reads "brand:ratio_bps:count" for each scheme, separated by commas:
// "visa:150:1500,mastercard:150:100".
func ParseProgrammes(s string) ([]Programme, error) {
	var out []Programme
	seen := map[string]bool{}
	for _, part := range strings.Split(s, ",") {
		f := strings.Split(strings.TrimSpace(part), ":")
		if len(f) != 3 {
			return nil, fmt.Errorf("%q is not brand:ratio_bps:count", part)
		}
		p := Programme{Name: f[0], Brand: f[0]}
		switch f[0] {
		case "visa":
			p.Name = "visa_vamp"
		case "mastercard":
			p.Name, p.PriorMonth = "mastercard_ecm", true
		case "elo":
		default:
			return nil, fmt.Errorf("%q is not visa, mastercard or elo", f[0])
		}
		if seen[f[0]] {
			return nil, fmt.Errorf("%s is set twice", f[0])
		}
		seen[f[0]] = true
		var err error
		if p.RatioBps, err = strconv.ParseInt(f[1], 10, 64); err != nil || p.RatioBps < 1 || p.RatioBps > 10_000 {
			return nil, fmt.Errorf("%s: the ratio is 1 to 10000 basis points", f[0])
		}
		if p.Count, err = strconv.ParseInt(f[2], 10, 64); err != nil || p.Count < 1 {
			return nil, fmt.Errorf("%s: the count is a positive number", f[0])
		}
		out = append(out, p)
	}
	return out, nil
}

// Monitoring levels.
const (
	WatchOK    = "ok"
	WatchClose = "watch" // from 60% of the programme's ratio: stricter controls start here
	WatchOver  = "over"  // the scheme itself would identify the merchant
)

// WatchPercent is the share of a programme's ratio from which a merchant is watched.
const WatchPercent = 60

// MinDisputes is the fewest disputes in a month that count as a pattern. Below it one bad sale
// of a small merchant would look like a programme breach.
const MinDisputes = 3

// RatioBps is disputes over sales in basis points. Disputes against no sales at all are 100%.
func RatioBps(disputes, sales int64) int64 {
	switch {
	case disputes <= 0:
		return 0
	case sales <= 0:
		return 10_000
	}
	return disputes * 10_000 / sales
}

// Level places a month's disputes and sales against the programme.
func (p Programme) Level(disputes, sales int64) string {
	ratio := RatioBps(disputes, sales)
	switch {
	case ratio >= p.RatioBps && disputes >= p.Count:
		return WatchOver
	case disputes >= MinDisputes && ratio*100 >= p.RatioBps*WatchPercent:
		return WatchClose
	}
	return WatchOK
}

// FraudSpike reports a sudden rise in confirmed fraud: at least three cases in the last week,
// and at least three times the weekly average of the four weeks before.
func FraudSpike(week, fourWeeksBefore int64) bool {
	return week >= 3 && week*4 >= 3*fourWeeksBefore
}

// TicketShift reports a merchant that suddenly sells something else: the last week's median
// sale is at least four times the month's before, over enough sales on both sides to mean it.
func TicketShift(weekSales, weekMedian, monthSales, monthMedian int64) bool {
	return weekSales >= 10 && monthSales >= 20 && monthMedian > 0 && weekMedian >= 10_000 && weekMedian >= 4*monthMedian
}
