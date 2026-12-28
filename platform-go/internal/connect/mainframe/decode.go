package mainframe

import (
	"encoding/hex"
	"math"
	"math/bits"
	"strconv"
	"strings"
	"unicode/utf16"
)

const (
	blank = 0x40 // a space in EBCDIC
	plus  = 0x4e
	minus = 0x60
)

// value reads one field. ok is false when the bytes are not what the picture says; the value is
// then their hexadecimal form, so that nothing gets lost. nil means that nothing was written there.
func (it *item) value(b []byte, page *[256]rune, sure bool) (v any, ok bool) {
	if it.usage != float32s && it.usage != float64s && it.usage != binary && all(b, 0) || it.pic != nil && it.pic.number && it.usage != binary && all(b, blank) {
		return nil, true // never filled: LOW-VALUES, or spaces where a number belongs
	}
	switch it.usage {
	case float32s, float64s:
		return hexFloat(b), true
	case binary:
		return it.integer(b), true
	case packed:
		digits, negative, ok := unpack(b)
		return it.number(b, digits, negative, ok)
	}
	if it.pic.number {
		digits, negative, ok := it.unzone(b)
		return it.number(b, digits, negative, ok)
	}
	if all(b, 0xff) { // HIGH-VALUES
		return nil, true
	}
	return it.text(b, page, sure)
}

func all(b []byte, c byte) bool {
	for _, x := range b {
		if x != c {
			return false
		}
	}
	return true
}

func raw(b []byte) string { return "hex:" + hex.EncodeToString(b) }

func (it *item) text(b []byte, page *[256]rune, sure bool) (any, bool) {
	var out strings.Builder
	out.Grow(len(b))
	if it.usage == national || it.pic.national {
		units := make([]uint16, len(b)/2)
		for i := range units {
			units[i] = uint16(b[2*i])<<8 | uint16(b[2*i+1])
		}
		out.WriteString(string(utf16.Decode(units)))
	} else {
		for _, c := range b {
			if c < blank && c != 0 && !sure {
				return nil, true // the record holds another view of these bytes
			}
			if c == 0 {
				c = blank // most databases refuse a zero byte inside a text
			}
			out.WriteRune(page[c])
		}
	}
	// Fields are filled up with spaces, and by some programs with zero bytes.
	return strings.TrimRight(out.String(), " \x00"), true
}

// unzone reads digits that have a byte each. The sign is in the zone of the first or last digit, or apart.
func (it *item) unzone(b []byte) (digits []byte, negative, ok bool) {
	signAt := len(b) - 1
	if it.leading {
		signAt = 0
	}
	if it.pic.signed && it.separate {
		switch b[signAt] {
		case plus, blank:
		case minus:
			negative = true
		default:
			return nil, false, false
		}
		if it.leading {
			b = b[1:]
		} else {
			b = b[:signAt]
		}
		signAt = -1
	}
	digits = make([]byte, len(b))
	for i, c := range b {
		if c&0x0f > 9 {
			return nil, false, false
		}
		if zone := c >> 4; i == signAt {
			switch zone {
			case 0xf, 0xc, 0xa, 0xe:
			case 0xd, 0xb:
				negative = true
			default:
				return nil, false, false
			}
		} else if zone != 0xf {
			return nil, false, false
		}
		digits[i] = '0' + c&0x0f
	}
	return digits, negative, true
}

// unpack reads two digits from a byte. The last half byte is the sign.
func unpack(b []byte) (digits []byte, negative, ok bool) {
	digits = make([]byte, 0, 2*len(b))
	for i, c := range b {
		high, low := c>>4, c&0x0f
		if high > 9 {
			return nil, false, false
		}
		digits = append(digits, '0'+high)
		if i < len(b)-1 {
			if low > 9 {
				return nil, false, false
			}
			digits = append(digits, '0'+low)
			continue
		}
		if low < 10 {
			return nil, false, false
		}
		negative = low == 0xd || low == 0xb
	}
	return digits, negative, true
}

// number puts the point where the picture has it.
func (it *item) number(b, digits []byte, negative, ok bool) (any, bool) {
	if !ok {
		return raw(b), false
	}
	if scale := it.pic.scale; scale < 0 {
		digits = append(digits, strings.Repeat("0", -scale)...)
	} else if scale > 0 {
		return placed(string(digits), scale, negative), true
	}
	text := strings.TrimLeft(string(digits), "0")
	if text == "" {
		text = "0"
	} else if negative {
		text = "-" + text
	}
	if n, err := strconv.ParseInt(text, 10, 64); err == nil && len(digits) <= 18 {
		return n, true
	}
	return text, true
}

func placed(digits string, scale int, negative bool) string {
	if len(digits) <= scale {
		digits = strings.Repeat("0", scale-len(digits)+1) + digits
	}
	whole := strings.TrimLeft(digits[:len(digits)-scale], "0")
	if whole == "" {
		whole = "0"
	}
	text := whole + "." + digits[len(digits)-scale:]
	if negative && strings.Trim(text, "0.") != "" {
		text = "-" + text
	}
	return text
}

// integer reads a binary number, the high byte first.
func (it *item) integer(b []byte) any {
	var u uint64
	for _, c := range b {
		u = u<<8 | uint64(c)
	}
	text := ""
	if it.pic.signed {
		shift := 64 - 8*len(b)
		n := int64(u<<shift) >> shift
		if it.pic.scale == 0 {
			return n
		}
		text = strconv.FormatInt(n, 10)
	} else {
		if it.pic.scale == 0 && len(b) < 8 {
			return int64(u)
		}
		text = strconv.FormatUint(u, 10)
	}
	switch scale := it.pic.scale; {
	case scale > 0:
		digits, negative := strings.CutPrefix(text, "-")
		return placed(digits, scale, negative)
	case scale < 0 && text != "0":
		return text + strings.Repeat("0", -scale)
	}
	return text
}

// hexFloat reads the format of COMP-1 and COMP-2: a sign, an exponent of 16, and a fraction below 1.
func hexFloat(b []byte) any {
	var fraction uint64
	for _, c := range b[1:] {
		fraction = fraction<<8 | uint64(c)
	}
	if fraction == 0 {
		return 0.0
	}
	exponent := 4*(int(b[0]&0x7f)-64) - 8*(len(b)-1)
	// 56 bits do not fit into the 53 of a double: round to the nearest, as conversion instructions do.
	if extra := bits.Len64(fraction) - 53; extra > 0 {
		half, rest := uint64(1)<<(extra-1), fraction&(1<<extra-1)
		fraction >>= extra
		if rest > half || rest == half && fraction&1 == 1 {
			fraction++
		}
		exponent += extra
	}
	f := math.Ldexp(float64(fraction), exponent)
	if b[0]&0x80 != 0 {
		f = -f
	}
	return f
}
