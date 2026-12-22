// Package taxid checks and writes the numbers the Receita Federal knows people (CPF) and companies
// (CNPJ) by. Companies registered since 31 July 2026 may have letters among the first twelve
// characters of their CNPJ (IN RFB 2.229/2024); the numbers given before stay as they are.
package taxid

import "strings"

// Clean is a CPF or CNPJ as it is stored and sent: without the punctuation people write, letters
// in capitals. What else is in s stays, for CPF and CNPJ to refuse.
func Clean(s string) string {
	return strings.ToUpper(strings.Map(func(r rune) rune {
		switch r {
		case '.', '-', '/', ' ':
			return -1
		}
		return r
	}, s))
}

// CPF reports whether s, as Clean leaves it, is 11 digits with valid check digits (and not all equal).
func CPF(s string) bool {
	return len(s) == 11 && digits(s) && !allSame(s) && check(s[:9], 11) == s[9] && check(s[:10], 11) == s[10]
}

// CNPJ reports whether s, as Clean leaves it, is 12 digits or capital letters and two valid check
// digits (and not all equal).
func CNPJ(s string) bool {
	if len(s) != 14 || !digits(s[12:]) || allSame(s) {
		return false
	}
	for i := range 12 {
		if (s[i] < '0' || s[i] > '9') && (s[i] < 'A' || s[i] > 'Z') {
			return false
		}
	}
	return check(s[:12], 9) == s[12] && check(s[:13], 9) == s[13]
}

// FormatCNPJ writes a CNPJ as people read it (12.ABC.345/01DE-35); anything else gives "".
func FormatCNPJ(s string) string {
	if !CNPJ(s) {
		return ""
	}
	return s[:2] + "." + s[2:5] + "." + s[5:8] + "/" + s[8:12] + "-" + s[12:]
}

// check is the modulo 11 check digit of s: weights from 2 at the right end up to most, and again
// from 2. A character counts for its ASCII code less 48: a digit for itself, A for 17.
func check(s string, most int) byte {
	sum, weight := 0, 2
	for i := len(s) - 1; i >= 0; i-- {
		sum += int(s[i]-'0') * weight
		if weight++; weight > most {
			weight = 2
		}
	}
	if r := sum % 11; r >= 2 {
		return byte('0' + 11 - r)
	}
	return '0'
}

func digits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func allSame(s string) bool { return strings.Count(s, s[:1]) == len(s) }
