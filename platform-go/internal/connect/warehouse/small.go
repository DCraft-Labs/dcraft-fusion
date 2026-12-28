package warehouse

var tens = func() (out [19]int64) {
	out[0] = 1
	for i := 1; i < len(out); i++ {
		out[i] = out[i-1] * 10
	}
	return out
}()

// Small reads a decimal text like "-12.50" as Unscaled does, without a big number. ok is false when the text is
// written in another way or has too many digits: then Unscaled has to decide.
func Small(text string, precision, scale int) (n int64, ok bool) {
	rest, minus := text, false
	if rest != "" && rest[0] == '-' {
		rest, minus = rest[1:], true
	}
	if rest == "" || len(rest) > 19 || scale < 0 || scale > 18 { // 18 digits and a point always fit
		return 0, false
	}
	point := -1
	for i := range len(rest) {
		switch c := rest[i]; {
		case c >= '0' && c <= '9':
			n = n*10 + int64(c-'0')
		case c == '.' && point < 0:
			point = i
		default:
			return 0, false
		}
	}
	digits, places := len(rest), 0
	if point >= 0 {
		digits--
		places = digits - point
	}
	if digits == 0 || digits > 18 || places > scale || digits+scale-places > 18 {
		return 0, false
	}
	if n *= tens[scale-places]; precision < 18 && (precision < 1 || n >= tens[precision]) {
		return 0, false
	}
	if minus {
		n = -n
	}
	return n, true
}
