// Package person knows the ways one person's ID can be written. A person is kept as a keyed hash of
// Normal(what somebody typed). A stored value belongs to them when one of its spellings gives that hash.
//
// The same rules are in cdc-sink-go/spellings.go, control-plane/app/services/platform/privacy_spelling.py and
// transform-worker/person_spelling.py. All four are tested with testdata/spellings.json: change them together.
package person

import (
	"encoding/base64"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Normal is the text a person is hashed by. Outer spaces, letter case and the Unicode form do not count, and a
// UUID is always written with dashes. A text without a rule stays as it is: 7 and 7.0 are two IDs.
func Normal(v string) string {
	if raw, ok := uuidBytes(v); ok {
		return dashed(raw)
	}
	return norm.NFC.String(plain(v))
}

// Text gives the spellings of a value in a column of text, or of no known type. The first one is Normal.
func Text(v string) []string {
	if raw := strings.TrimSpace(v); len(raw) == 24 && strings.HasSuffix(raw, "==") {
		if b, err := base64.StdEncoding.Strict().DecodeString(raw); err == nil {
			return Bytes(b)
		}
	}
	return both(Normal(v), plain(v))
}

// Number gives the spellings of a value in a column of numbers. There 7, 7.0, 007 and 7e0 are the same.
func Number(v string) []string {
	old := plain(v)
	if n, ok := PlainNumber(old); ok {
		return both(n, Normal(n), old) // 32 digits are also a UUID
	}
	return both(Normal(v), old)
}

// Bytes gives the spellings of a binary value.
func Bytes(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	var out []string
	if len(b) == 16 {
		out = append(out, dashed(b),
			dashed(slices.Concat(b[4:8], b[2:4], b[:2], b[8:])),                   // MySQL's UUID_TO_BIN(id, 1)
			dashed(slices.Concat(back(b[:4]), back(b[4:6]), back(b[6:8]), b[8:])), // .NET
			dashed(slices.Concat(back(b[:8]), back(b[8:]))))                       // old MongoDB drivers for Java
	}
	out = append(out, hex.EncodeToString(b), strings.ToLower(base64.StdEncoding.EncodeToString(b)))
	if text := strings.TrimRight(string(b), "\x00"); text != "" && utf8.ValidString(text) {
		out = append(out, Normal(text), plain(text))
	}
	return both(out...)
}

// Written gives how a person, whose Normal is known, may stand in texts: in a file name, a message or a shortened value.
func Written(normal string) []string {
	out := []string{normal, norm.NFD.String(normal)}
	if b, ok := uuidBytes(normal); ok {
		out = append(append(out, "{"+normal, "urn:uuid:"+normal), Bytes(b)...)
	}
	return both(out...)
}

// PlainNumber writes a decimal number without an exponent and without zeros that mean nothing. No digit is lost.
func PlainNumber(v string) (string, bool) {
	rest, sign := strings.TrimPrefix(v, "+"), ""
	if len(rest) == len(v) && strings.HasPrefix(v, "-") {
		rest, sign = v[1:], "-"
	}
	exp := 0
	if i := strings.IndexAny(rest, "eE"); i >= 0 {
		n, err := strconv.Atoi(rest[i+1:])
		if err != nil || n > 400 || n < -400 {
			return "", false
		}
		rest, exp = rest[:i], n
	}
	whole, part, _ := strings.Cut(rest, ".")
	digits := whole + part
	if whole == "" || strings.Trim(digits, "0123456789") != "" {
		return "", false
	}
	point := len(whole) + exp
	if point < 0 {
		digits, point = strings.Repeat("0", -point)+digits, 0
	}
	if point > len(digits) {
		digits += strings.Repeat("0", point-len(digits))
	}
	whole, part = strings.TrimLeft(digits[:point], "0"), strings.TrimRight(digits[point:], "0")
	switch {
	case whole == "" && part == "":
		return "0", true
	case whole == "":
		whole = "0"
	}
	if part != "" {
		part = "." + part
	}
	return sign + whole + part, true
}

func plain(v string) string { return strings.ToLower(strings.TrimSpace(v)) }

// uuidBytes reads a UUID in any of its usual spellings: with or without dashes, in braces, as urn, in base64.
func uuidBytes(v string) ([]byte, bool) {
	v = strings.TrimSpace(v)
	switch len(v) {
	case 24:
		b, err := base64.StdEncoding.Strict().DecodeString(v)
		return b, err == nil && len(b) == 16
	case 38:
		if v[0] != '{' || v[37] != '}' {
			return nil, false
		}
		v = v[1:37]
	case 45:
		if !strings.EqualFold(v[:9], "urn:uuid:") {
			return nil, false
		}
		v = v[9:]
	case 32, 36:
	default:
		return nil, false
	}
	if len(v) == 36 {
		if v[8] != '-' || v[13] != '-' || v[18] != '-' || v[23] != '-' {
			return nil, false
		}
		v = v[:8] + v[9:13] + v[14:18] + v[19:23] + v[24:]
	}
	b, err := hex.DecodeString(v)
	return b, err == nil
}

func dashed(b []byte) string {
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func back(b []byte) []byte {
	b = slices.Clone(b)
	slices.Reverse(b)
	return b
}

// both leaves out what is there already.
func both(all ...string) []string {
	out := all[:0]
	for _, v := range all {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}
