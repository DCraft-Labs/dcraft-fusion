package main

// Text and numbers from the message -> column values. Every function reports ok=false instead of rounding, cutting
// or otherwise changing a value that does not fit.

import (
	"math"
	"math/big"
	"math/bits"
	"strconv"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow/decimal128"
)

const (
	microsPerDay = 24 * 60 * 60 * 1_000_000
	exactFloat   = 1 << 53 // whole numbers up to here have an exact float64
)

func parseWhole(tok string) (int64, bool) {
	if n, err := strconv.ParseInt(tok, 10, 64); err == nil {
		return n, true
	}
	f, err := strconv.ParseFloat(tok, 64) // 7.0 or 1e3
	if err != nil || f != math.Trunc(f) || math.Abs(f) > exactFloat {
		return 0, false
	}
	return int64(f), true
}

func parseWhole32(tok string) (int32, bool) {
	n, ok := parseWhole(tok)
	return int32(n), ok && n >= math.MinInt32 && n <= math.MaxInt32
}

func parseFloat(tok string, size int) (float64, bool) {
	f, err := strconv.ParseFloat(tok, size)
	if err != nil {
		return 0, false
	}
	if len(tok) > 15 && math.Abs(f) > exactFloat && !strings.ContainsAny(tok, ".eE") { // a long whole number: did it keep every digit?
		if n, err := strconv.ParseInt(tok, 10, 64); err != nil || int64(f) != n || f == 1<<63 {
			return 0, false
		}
	}
	return f, true
}

// parseDecimal reads "19.90" for decimal(prec, scale). Digits after the scale must be zeros.
func parseDecimal(s string, prec, scale int32) (decimal128.Num, bool) {
	var none decimal128.Num
	i, neg := 0, false
	if i < len(s) && (s[i] == '-' || s[i] == '+') {
		neg = s[i] == '-'
		i++
	}
	var hi, lo uint64
	digits, frac, point, any := 0, int32(0), false, false
	push := func(d uint64) {
		if digits > 0 || d > 0 {
			digits++
		}
		h, l := bits.Mul64(lo, 10)
		var carry uint64
		lo, carry = bits.Add64(l, d, 0)
		hi = hi*10 + h + carry
	}
	for ; i < len(s); i++ {
		switch ch := s[i]; {
		case ch >= '0' && ch <= '9':
			any = true
			if point {
				if frac == scale {
					if ch != '0' {
						return none, false
					}
					continue
				}
				frac++
			}
			push(uint64(ch - '0'))
		case ch == '.' && !point:
			point = true
		case (ch == 'e' || ch == 'E') && any:
			return parseDecimalExp(s, prec, scale)
		default:
			return none, false
		}
		if digits > 38 {
			return none, false
		}
	}
	for ; frac < scale; frac++ {
		push(0)
	}
	if !any || digits > int(prec) {
		return none, false
	}
	n := decimal128.New(int64(hi), lo)
	if neg {
		n = n.Negate()
	}
	return n, true
}

// parseDecimalExp handles the rare "1.5E+3" form.
func parseDecimalExp(s string, prec, scale int32) (decimal128.Num, bool) {
	var none decimal128.Num
	at := strings.IndexAny(s, "eE")
	exp, err := strconv.Atoi(s[at+1:])
	if err != nil || exp < -100 || exp > 100 || at > 100 {
		return none, false
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return none, false
	}
	r.Mul(r, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)))
	if !r.IsInt() || r.Num().BitLen() > 127 {
		return none, false
	}
	n := decimal128.FromBigInt(r.Num())
	return n, n.FitsInPrecision(prec)
}

// digits reads n digits at s[i:], -1 when there is anything else.
func digits(s string, i, n int) int {
	v := 0
	for _, ch := range []byte(s[i : i+n]) {
		if ch < '0' || ch > '9' {
			return -1
		}
		v = v*10 + int(ch-'0')
	}
	return v
}

// parseDay reads "YYYY-MM-DD" into days since 1970.
func parseDay(s string) (int64, bool) {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return 0, false
	}
	y, m, d := digits(s, 0, 4), digits(s, 5, 2), digits(s, 8, 2)
	if y < 0 || m < 1 || m > 12 || d < 1 || d > 31 {
		return 0, false
	}
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	if t.Day() != d { // 30 February
		return 0, false
	}
	return t.Unix() / (24 * 60 * 60), true
}

// parseClock reads "HH:MM:SS[.ffffff]" into microseconds since midnight.
func parseClock(s string) (int64, bool) {
	if len(s) < 8 || s[2] != ':' || s[5] != ':' {
		return 0, false
	}
	h, m, sec := digits(s, 0, 2), digits(s, 3, 2), digits(s, 6, 2)
	if h < 0 || h > 23 || m < 0 || m > 59 || sec < 0 || sec > 59 {
		return 0, false
	}
	us := int64(h*3600+m*60+sec) * 1_000_000
	if len(s) == 8 {
		return us, true
	}
	frac := s[9:]
	if s[8] != '.' || len(frac) == 0 || len(frac) > 6 {
		return 0, false
	}
	f := digits(frac, 0, len(frac))
	if f < 0 {
		return 0, false
	}
	for range 6 - len(frac) {
		f *= 10
	}
	return us + int64(f), true
}

// parseMicros reads a date and time, with or without a zone, into microseconds since 1970 (UTC).
func parseMicros(s string) (int64, error) {
	if len(s) >= 19 && (s[10] == 'T' || s[10] == ' ') { // fast path: no zone or Z
		if day, ok := parseDay(s[:10]); ok {
			if us, ok := parseClock(strings.TrimSuffix(s[11:], "Z")); ok {
				return day*microsPerDay + us, nil
			}
		}
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixMicro(), nil
		}
	}
	return 0, errValue
}

// parseDate also accepts a date and time at midnight.
func parseDate(s string) (int64, bool) {
	if day, ok := parseDay(s); ok {
		return day, true
	}
	if len(s) <= 10 {
		return 0, false
	}
	us, err := parseMicros(s)
	return us / microsPerDay, err == nil && us%microsPerDay == 0
}
