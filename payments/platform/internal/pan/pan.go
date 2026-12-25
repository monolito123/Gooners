// Package pan tells card numbers from other digits, so that logs and traces never carry one.
package pan

import "strings"

// Valid reports whether s is 12 to 19 digits of which the last one is right (Luhn), as in a card
// number.
func Valid(s string) bool {
	if len(s) < 12 || len(s) > 19 {
		return false
	}
	sum, alt := 0, false
	for i := len(s) - 1; i >= 0; i-- {
		c := s[i]
		if c < '0' || c > '9' {
			return false
		}
		d := int(c - '0')
		if alt {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		alt = !alt
	}
	return sum%10 == 0
}

const masked = "[card number]"

// Mask replaces every run of digits that holds what may be a card number: 13 to 19 of them in a row,
// also written in groups, that begin like one (2 to 6) and end in the right digit. It errs towards
// hiding: one in ten other numbers of that length passes for one.
func Mask(s string) string {
	var out strings.Builder
	digits := make([]byte, 0, 32)
	kept := 0 // up to where s is in out
	for i := 0; i < len(s); {
		if !digit(s[i]) {
			i++
			continue
		}
		start, end := i, i
		digits = digits[:0]
		for i < len(s) {
			if digit(s[i]) {
				digits = append(digits, s[i])
				i++
				end = i
			} else if (s[i] == ' ' || s[i] == '-') && i+1 < len(s) && digit(s[i+1]) {
				i++
			} else {
				break
			}
		}
		if holds(string(digits)) {
			out.WriteString(s[kept:start])
			out.WriteString(masked)
			kept = end
		}
	}
	if kept == 0 {
		return s
	}
	out.WriteString(s[kept:])
	return out.String()
}

func digit(c byte) bool { return c >= '0' && c <= '9' }

func holds(digits string) bool {
	for i := 0; i+13 <= len(digits); i++ {
		if digits[i] < '2' || digits[i] > '6' {
			continue
		}
		for n := 13; n <= 19 && i+n <= len(digits); n++ {
			if Valid(digits[i : i+n]) {
				return true
			}
		}
	}
	return false
}
