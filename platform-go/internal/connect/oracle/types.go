package oracle

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"dcraft/platform/internal/connect"
)

type column struct {
	name, kind       string // kind without its size: TIMESTAMP WITH TIME ZONE, NUMBER
	length           int    // bytes
	precision, scale *int
	nullable         bool
	virtual          bool
	at               int // SEGMENT_COLUMN_ID: LogMiner calls it "COL <at>" when the table has changed since
}

// Formats of dates in our queries. S puts a minus before years BC.
const (
	dayTime = `SYYYY-MM-DD"T"HH24:MI:SS`
	exact   = dayTime + ".FF9"
)

func quote(name string) string { return `"` + name + `"` } // Oracle allows no quotes in names
func text(s string) string     { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// kindOf removes the sizes from a type: TIMESTAMP(6) WITH TIME ZONE.
func kindOf(s string) string {
	for {
		a := strings.IndexByte(s, '(')
		if a < 0 {
			return strings.ToUpper(strings.TrimSpace(s))
		}
		b := strings.IndexByte(s[a:], ')')
		if b < 0 {
			return s
		}
		s = s[:a] + s[a+b+1:]
	}
}

// describe gives the type in our words. ok is false for a type that cannot be followed.
func (c column) describe() (connect.Column, bool) {
	out := connect.Column{Name: c.name, Nullable: c.nullable, Type: connect.String}
	decimal := func(p, s int) { out.Type, out.Precision, out.Scale = connect.Decimal, &p, &s }
	switch c.kind {
	case "NUMBER":
		if c.scale == nil {
			return out, true // any size: text keeps every digit
		}
		p, s := 38, *c.scale
		if c.precision != nil {
			p = *c.precision
		}
		switch {
		case s <= 0 && p-s <= 9:
			out.Type = connect.Int
		case s <= 0 && p-s <= 18:
			out.Type = connect.Long
		case s <= 0 && p-s <= 38:
			decimal(p-s, 0)
		case s > 0 && max(p, s) <= 38:
			decimal(max(p, s), s)
		}
	case "BINARY_FLOAT":
		out.Type = connect.Float
	case "BINARY_DOUBLE":
		out.Type = connect.Double
	case "DATE", "TIMESTAMP": // an Oracle DATE has a time of day
		out.Type = connect.Timestamp
	case "TIMESTAMP WITH TIME ZONE", "TIMESTAMP WITH LOCAL TIME ZONE":
		out.Type = connect.Timestamptz
	case "RAW", "BLOB":
		out.Type = connect.Binary
	case "FLOAT", "CHAR", "VARCHAR2", "NCHAR", "NVARCHAR2", "CLOB", "NCLOB", "INTERVAL YEAR TO MONTH", "INTERVAL DAY TO SECOND", "ROWID", "XMLTYPE":
	default:
		return out, false
	}
	return out, true
}

// read is the SQL that reads the column in an exact form. at is the column or an expression.
func (c column) read(at string) string {
	switch c.kind {
	case "NUMBER", "FLOAT":
		return "TO_CHAR(" + at + ", 'TM9', 'NLS_NUMERIC_CHARACTERS=''.,''')"
	case "DATE":
		return "TO_CHAR(" + at + ", '" + dayTime + "')"
	case "TIMESTAMP":
		return "TO_CHAR(" + at + ", '" + exact + "')"
	case "TIMESTAMP WITH TIME ZONE":
		return "TO_CHAR(SYS_EXTRACT_UTC(" + at + "), '" + exact + "')"
	case "TIMESTAMP WITH LOCAL TIME ZONE":
		return "TO_CHAR(SYS_EXTRACT_UTC(CAST(" + at + " AS TIMESTAMP(9) WITH TIME ZONE)), '" + exact + "')"
	case "INTERVAL YEAR TO MONTH", "INTERVAL DAY TO SECOND":
		return "TO_CHAR(" + at + ")"
	case "ROWID":
		return "ROWIDTOCHAR(" + at + ")"
	case "RAW":
		return "RAWTOHEX(" + at + ")"
	case "XMLTYPE":
		return "XMLSERIALIZE(CONTENT " + at + " AS CLOB)"
	}
	return at
}

// param turns the text of a key back into the column's type. ok is false if it cannot be a key.
func (c column) param(n int) (string, bool) {
	p := ":" + strconv.Itoa(n)
	switch c.kind {
	case "NUMBER", "FLOAT":
		return "TO_NUMBER(" + p + ")", true
	case "CHAR", "VARCHAR2":
		return p, true
	case "NCHAR", "NVARCHAR2":
		return "UNISTR(" + p + ")", true // see bind
	case "DATE":
		return "TO_DATE(" + p + ", '" + dayTime + "')", true
	case "TIMESTAMP":
		return "TO_TIMESTAMP(" + p + ", '" + exact + "')", true
	case "TIMESTAMP WITH LOCAL TIME ZONE":
		return "FROM_TZ(TO_TIMESTAMP(" + p + ", '" + exact + "'), '+00:00')", true
	case "RAW":
		return "HEXTORAW(" + p + ")", true
	}
	return "", false
}

// bind is the parameter for param. National text is escaped, so that it does not depend on the
// character set of the database.
func (c column) bind(key string) string {
	if c.kind != "NCHAR" && c.kind != "NVARCHAR2" {
		return key
	}
	var b strings.Builder
	for _, u := range utf16.Encode([]rune(key)) {
		if u >= ' ' && u < 0x7f && u != '\\' {
			b.WriteByte(byte(u))
		} else {
			fmt.Fprintf(&b, `\%04X`, u)
		}
	}
	return b.String()
}

// value turns the result of read into the form of contract/README.md.
func (c column) value(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	shape, _ := c.describe()
	switch v := v.(type) {
	case float32:
		return c.value(float64(v))
	case float64:
		switch { // JSON has no such numbers
		case math.IsNaN(v):
			return "NaN", nil
		case math.IsInf(v, 1):
			return "Infinity", nil
		case math.IsInf(v, -1):
			return "-Infinity", nil
		}
		return v, nil
	case []byte:
		if c.kind == "BLOB" {
			return base64.StdEncoding.EncodeToString(v), nil
		}
	case string:
		switch c.kind {
		case "NUMBER", "FLOAT":
			n, err := number(v)
			if err != nil || shape.Type != connect.Int && shape.Type != connect.Long {
				return n, err
			}
			if whole, err := strconv.ParseInt(n, 10, 64); err == nil {
				return whole, nil
			}
			return n, nil
		case "DATE", "TIMESTAMP":
			return moment(v), nil
		case "TIMESTAMP WITH TIME ZONE", "TIMESTAMP WITH LOCAL TIME ZONE":
			return moment(v) + "Z", nil
		case "RAW":
			raw, err := hex.DecodeString(v)
			if err != nil {
				return nil, errors.New("a RAW value is not hexadecimal")
			}
			return base64.StdEncoding.EncodeToString(raw), nil
		case "BLOB":
			return nil, errors.New("a BLOB came as text")
		}
		return v, nil
	}
	return nil, fmt.Errorf("the type %s came as %T", c.kind, v)
}

// moment removes the sign's place and zeros at the end of a date and time.
func moment(s string) string {
	s = strings.TrimSpace(s)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}

// number writes a number as people do: Oracle leaves out the zero of 0.5 and writes 1E-130.
func number(s string) (string, error) {
	bad := errors.New("a number has an unknown form")
	s = strings.TrimSpace(s)
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	s, power, _ := strings.Cut(strings.ToUpper(s), "E")
	exp := 0
	if power != "" {
		var err error
		if exp, err = strconv.Atoi(power); err != nil || exp > 200 || exp < -200 {
			return "", bad
		}
	}
	whole, frac, _ := strings.Cut(s, ".")
	if whole+frac == "" || strings.Trim(whole+frac, "0123456789") != "" {
		return "", bad
	}
	for ; exp > 0; exp-- {
		if frac == "" {
			frac = "0"
		}
		whole, frac = whole+frac[:1], frac[1:]
	}
	for ; exp < 0; exp++ {
		if whole == "" {
			whole = "0"
		}
		whole, frac = whole[:len(whole)-1], whole[len(whole)-1:]+frac
	}
	whole, frac = strings.TrimLeft(whole, "0"), strings.TrimRight(frac, "0")
	if whole == "" {
		whole = "0"
	}
	if frac != "" {
		return sign + whole + "." + frac, nil
	}
	if whole == "0" {
		sign = ""
	}
	return sign + whole, nil
}

// keyText is the text of a key from the log, in the form that param reads.
func (c column) keyText(v literal, charset string) (string, error) {
	if v.null || v.odd {
		return "", errRedo
	}
	if v.raw && c.kind != "RAW" {
		raw, err := hex.DecodeString(v.text)
		if err != nil {
			return "", errRedo
		}
		return c.decode(raw, charset)
	}
	switch c.kind {
	case "NUMBER", "FLOAT":
		return number(v.text)
	case "DATE":
		return strings.Replace(strings.TrimSpace(v.text), " ", "T", 1), nil
	case "TIMESTAMP", "TIMESTAMP WITH LOCAL TIME ZONE": // the session is in UTC
		at := strings.Replace(strings.TrimSpace(v.text), " ", "T", 1)
		at, _, _ = strings.Cut(at, " ")
		return at, nil
	case "RAW":
		return strings.ToUpper(v.text), nil
	}
	return v.text, nil
}

// decode reads the bytes that Oracle stores for a value.
func (c column) decode(raw []byte, charset string) (string, error) {
	if len(raw) == 0 {
		return "", errRedo
	}
	switch c.kind {
	case "NUMBER", "FLOAT":
		return decodeNumber(raw)
	case "CHAR", "VARCHAR2":
		if charset == "AL32UTF8" || charset == "UTF8" || charset == "US7ASCII" {
			return string(raw), nil
		}
		return "", fmt.Errorf("a key from before a change of the table is in the character set %s, which this version cannot read there", charset)
	case "NCHAR", "NVARCHAR2":
		units := make([]uint16, len(raw)/2)
		for i := range units {
			units[i] = binary.BigEndian.Uint16(raw[2*i:])
		}
		return string(utf16.Decode(units)), nil
	case "DATE", "TIMESTAMP":
		if len(raw) != 7 && len(raw) != 11 {
			return "", errRedo
		}
		year := (int(raw[0])-100)*100 + int(raw[1]) - 100
		if year < 1 {
			return "", errors.New("a key from before a change of the table has a year BC")
		}
		nano := 0
		if len(raw) == 11 {
			nano = int(binary.BigEndian.Uint32(raw[7:]))
		}
		at := time.Date(year, time.Month(raw[2]), int(raw[3]), int(raw[4])-1, int(raw[5])-1, int(raw[6])-1, nano, time.UTC)
		if c.kind == "DATE" {
			return at.Format("2006-01-02T15:04:05"), nil
		}
		return at.Format("2006-01-02T15:04:05.000000000"), nil
	}
	return "", fmt.Errorf("a key of the type %s from before a change of the table cannot be read", c.kind)
}

// decodeNumber reads Oracle's NUMBER: an exponent of 100, then digits of 100. Negative numbers
// are stored as complements and end with 102.
func decodeNumber(raw []byte) (string, error) {
	if len(raw) == 1 && raw[0] == 0x80 {
		return "0", nil
	}
	negative := raw[0] < 0x80
	exp := int(raw[0]) - 193
	digits := raw[1:]
	if negative {
		exp = 62 - int(raw[0])
		if n := len(digits); n > 0 && digits[n-1] == 102 {
			digits = digits[:n-1]
		}
	}
	if len(digits) == 0 {
		return "", errRedo
	}
	var b strings.Builder
	for _, d := range digits {
		n := int(d) - 1
		if negative {
			n = 101 - int(d)
		}
		if n < 0 || n > 99 {
			return "", errRedo
		}
		fmt.Fprintf(&b, "%02d", n)
	}
	sign := ""
	if negative {
		sign = "-"
	}
	return number(fmt.Sprintf("%s0.%sE%d", sign, b.String(), 2*(exp+1)))
}
