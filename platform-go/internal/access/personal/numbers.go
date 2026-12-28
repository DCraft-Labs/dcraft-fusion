package personal

import (
	"strings"
	"unicode"
)

// Checks of numbers that have a check digit or a fixed form. Each returns how many bytes of the
// match are right, because a match can run on into the next word or number.

func whole(s string, ok bool) int {
	if ok {
		return len(s)
	}
	return 0
}

func digitsOf(s string) string {
	return strings.Map(func(r rune) rune {
		if r < '0' || r > '9' {
			return -1
		}
		return r
	}, s)
}

// upTo returns the length of the text that holds the first n letters and digits, or 0.
func upTo(s string, n int) int {
	for i, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if n--; n == 0 {
				return i + 1
			}
		}
	}
	return 0
}

func validCard(s string) int {
	digits := digitsOf(s)
	for _, n := range []int{len(digits), 16} { // the security code can follow the number
		if len(digits) >= n && isCard(digits[:n]) {
			return upTo(s, n)
		}
	}
	return 0
}

// isCard looks at the start of the number, its length and the check digit. One random number of
// 16 digits in about 30 passes.
func isCard(d string) bool {
	in := func(from, to string) bool { return d[:len(from)] >= from && d[:len(to)] <= to }
	known := false
	switch len(d) {
	case 14: // Diners
		known = in("300", "305") || in("36", "36") || in("38", "39")
	case 15: // American Express
		known = in("34", "34") || in("37", "37")
	case 16: // Visa, Mastercard, JCB, RuPay, Discover, UnionPay
		known = in("4", "4") || in("51", "55") || in("2221", "2720") || in("3528", "3589") || in("508", "508") ||
			in("60", "60") || in("62", "62") || in("644", "659") || in("81", "82")
	case 19:
		known = in("4", "4") || in("62", "62")
	}
	return known && luhn(d) && strings.Trim(d, d[:1]) != ""
}

func luhn(digits string) bool {
	sum := 0
	for i := range len(digits) {
		n := int(digits[len(digits)-1-i] - '0')
		if i%2 == 1 {
			if n *= 2; n > 9 {
				n -= 9
			}
		}
		sum += n
	}
	return sum%10 == 0
}

// Lengths from the IBAN registry.
var ibanLength = map[string]int{
	"AD": 24, "AE": 23, "AL": 28, "AT": 20, "AZ": 28, "BA": 20, "BE": 16, "BG": 22, "BH": 22, "BR": 29, "BY": 28,
	"CH": 21, "CR": 22, "CY": 28, "CZ": 24, "DE": 22, "DK": 18, "DO": 28, "EE": 20, "EG": 29, "ES": 24, "FI": 18,
	"FO": 18, "FR": 27, "GB": 22, "GE": 22, "GI": 23, "GL": 18, "GR": 27, "GT": 28, "HR": 21, "HU": 28, "IE": 22,
	"IL": 23, "IQ": 23, "IS": 26, "IT": 27, "JO": 30, "KW": 30, "KZ": 20, "LB": 28, "LC": 32, "LI": 21, "LT": 20,
	"LU": 20, "LV": 21, "LY": 25, "MC": 27, "MD": 24, "ME": 22, "MK": 19, "MR": 27, "MT": 31, "MU": 30, "NL": 18,
	"NO": 15, "PK": 24, "PL": 28, "PS": 29, "PT": 25, "QA": 29, "RO": 24, "RS": 22, "SA": 24, "SC": 31, "SD": 18,
	"SE": 24, "SI": 19, "SK": 24, "SM": 27, "ST": 25, "SV": 28, "TL": 23, "TN": 24, "TR": 26, "UA": 29, "VA": 22,
	"VG": 24, "XK": 20,
}

func validIBAN(s string) int {
	compact := strings.ToUpper(strings.ReplaceAll(s, " ", ""))
	n := ibanLength[compact[:2]]
	if n == 0 || len(compact) < n {
		return 0
	}
	compact = compact[4:n] + compact[:4]
	rest := 0
	for _, r := range compact {
		if r >= 'A' {
			rest = (rest*100 + int(r-'A') + 10) % 97
		} else {
			rest = (rest*10 + int(r-'0')) % 97
		}
	}
	if rest != 1 {
		return 0
	}
	return upTo(s, n)
}

// validSSN: numbers with these parts were never given out.
func validSSN(s string) int {
	d := digitsOf(s)
	return whole(s, d[:3] != "000" && d[:3] != "666" && d[3:5] != "00" && d[5:] != "0000" && strings.Trim(d, d[:1]) != "")
}

func validNINO(s string) int {
	switch strings.ToUpper(s[:2]) {
	case "BG", "GB", "KN", "NK", "NT", "TN", "ZZ":
		return 0
	}
	return len(s)
}
