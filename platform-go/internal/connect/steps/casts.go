package steps

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var (
	errRange  = errors.New("the number is too large for its type")
	errNumber = errors.New("the text is not a number")
	errDate   = errors.New("the text is not a date or time in the form 2026-12-24 or 2026-12-24 10:15:30")
	errBool   = errors.New("the text is not true or false")
	plainNum  = regexp.MustCompile(`^[+-]?(?:\d+(?:_\d+)*(?:\.(?:\d+(?:_\d+)*)?)?|\.\d+(?:_\d+)*)(?:[eE][+-]?\d+(?:_\d+)*)?$`)
	hexNum    = regexp.MustCompile(`^0(?:[xX][0-9a-fA-F]+(?:_[0-9a-fA-F]+)*|[bB][01]+(?:_[01]+)*)$`)
	calendar  = regexp.MustCompile(`^\s*(\d+)([-/ ])(\d{1,2})([-/ ])(\d{1,2})(?:$|[^\d])`)
	clockTime = regexp.MustCompile(`^[\sT]\s*(\d+):(\d{1,2})(?::(\d{1,2})(?:\.(\d*))?(?:(Z|[+-]\d{2}(?::\d{2})?)|\s+(?i:utc))?\s*)?$`)
)

type convert func(any) (any, error)

func same(v any) (any, error) { return v, nil }

// caster returns DuckDB's CAST from one type to another. Values are never NULL.
func caster(from, to kind) (convert, error) {
	if from == to || from.id == null || from.isText() && to.isText() || from.id == date && to.id == timestamp {
		return same, nil
	}
	refused := fmt.Errorf("%s cannot be turned into %s here", from, to)
	switch {
	case from.id == unknown || to.id == unknown:
		return nil, errors.New("the column has a type that steps cannot use")
	case to.isText():
		return toText(from)
	case from.isText():
		return fromText(to)
	case from.id == boolean:
		if to.id == integer || to.id == bigint || to.id == float || to.id == double {
			return func(v any) (any, error) {
				n := int64(0)
				if v.(bool) {
					n = 1
				}
				return number(to, n), nil
			}, nil
		}
	case from.id == integer || from.id == bigint:
		switch to.id {
		case integer:
			return func(v any) (any, error) { return v, inRange(to, v.(int64)) }, nil
		case bigint:
			return same, nil
		case float, double:
			return func(v any) (any, error) { return number(to, v.(int64)), nil }, nil
		case boolean:
			return func(v any) (any, error) { return v.(int64) != 0, nil }, nil
		case decimal:
			return func(v any) (any, error) { return fits(new(big.Int).Mul(big.NewInt(v.(int64)), pow10(to.s)), to) }, nil
		}
	case from.id == float || from.id == double:
		return fromFloat(to, refused)
	case from.id == decimal:
		if to.id == boolean {
			return func(v any) (any, error) { return v.(*big.Int).Sign() != 0, nil }, nil
		}
		return fromDecimal(from, to, refused)
	case from.id == timestamp || from.id == timestamptz || from.id == date:
		switch to.id {
		case timestamp: // of a time with a zone, in UTC, as the workers run
			return same, nil
		case date:
			return func(v any) (any, error) { return v.(time.Time).Truncate(24 * time.Hour), nil }, nil
		}
	}
	return nil, refused
}

func number(to kind, n int64) any {
	switch to.id {
	case float:
		return float64(float32(n))
	case double:
		return float64(n)
	}
	return n
}

func inRange(k kind, n int64) error {
	if k.id == integer && n != int64(int32(n)) {
		return errRange
	}
	return nil
}

func fits(n *big.Int, k kind) (any, error) {
	if tooWide(n, k.p) {
		return nil, errRange
	}
	return n, nil
}

func fromFloat(to kind, refused error) (convert, error) {
	switch to.id {
	case double:
		return same, nil
	case float:
		return func(v any) (any, error) {
			f := float64(float32(v.(float64)))
			if math.IsInf(f, 0) && !math.IsInf(v.(float64), 0) {
				return nil, errRange
			}
			return f, nil
		}, nil
	case integer, bigint:
		return func(v any) (any, error) {
			f := math.RoundToEven(v.(float64))
			if math.IsNaN(f) || f < math.MinInt64 || f >= math.MaxInt64 {
				return nil, errRange
			}
			return int64(f), inRange(to, int64(f))
		}, nil
	case boolean:
		return func(v any) (any, error) { return v.(float64) != 0, nil }, nil
	case decimal:
		return func(v any) (any, error) {
			f := v.(float64) * math.Pow10(to.s)
			f += math.Copysign(1e-9, f) // as DuckDB does, so that 0.285 becomes 0.29
			if math.IsNaN(f) || math.Abs(f) >= math.Pow10(to.p) {
				return nil, errRange
			}
			n, _ := big.NewFloat(math.RoundToEven(f)).Int(nil)
			return n, nil
		}, nil
	}
	return nil, refused
}

func fromDecimal(from, to kind, refused error) (convert, error) {
	switch to.id {
	case float:
		return func(v any) (any, error) { return float64(float32(decimalFloat(v.(*big.Int), from.s))), nil }, nil
	case double:
		return func(v any) (any, error) { return decimalFloat(v.(*big.Int), from.s), nil }, nil
	case integer, bigint:
		return func(v any) (any, error) {
			n, _ := shrink(v.(*big.Int), from.s)
			if !n.IsInt64() {
				return nil, errRange
			}
			return n.Int64(), inRange(to, n.Int64())
		}, nil
	case decimal:
		return func(v any) (any, error) {
			if to.s >= from.s {
				return fits(new(big.Int).Mul(v.(*big.Int), pow10(to.s-from.s)), to)
			}
			n, _ := shrink(v.(*big.Int), from.s-to.s)
			return fits(n, to)
		}, nil
	}
	return nil, refused
}

// decimalFloat follows DuckDB: one division when the digits fit a double, else whole and rest apart.
func decimalFloat(n *big.Int, scale int) float64 {
	exact := new(big.Int).Lsh(big.NewInt(1), 53)
	power := math.Pow10(scale)
	if scale == 0 || n.CmpAbs(exact) <= 0 {
		return bigFloat(n) / power
	}
	whole, rest := new(big.Int).QuoRem(n, pow10(scale), new(big.Int))
	return bigFloat(whole) + bigFloat(rest)/power
}

func bigFloat(n *big.Int) float64 {
	f, _ := new(big.Float).SetInt(n).Float64()
	return f
}

func toText(from kind) (convert, error) {
	switch from.id {
	case boolean:
		return func(v any) (any, error) { return strconv.FormatBool(v.(bool)), nil }, nil
	case integer, bigint:
		return func(v any) (any, error) { return strconv.FormatInt(v.(int64), 10), nil }, nil
	case float:
		return func(v any) (any, error) { return floatText(v.(float64), 32), nil }, nil
	case double:
		return func(v any) (any, error) { return floatText(v.(float64), 64), nil }, nil
	case decimal:
		return func(v any) (any, error) { return scaledText(v.(*big.Int), from.s), nil }, nil
	case date:
		return func(v any) (any, error) { return v.(time.Time).Format(time.DateOnly), nil }, nil
	case clock:
		return same, nil
	case timestamp:
		return func(v any) (any, error) { return v.(time.Time).Format("2006-01-02 15:04:05.999999"), nil }, nil
	case timestamptz:
		return func(v any) (any, error) { return v.(time.Time).Format("2006-01-02 15:04:05.999999") + "+00", nil }, nil
	}
	return nil, fmt.Errorf("%s cannot be turned into text here", from)
}

// floatText writes a number like DuckDB: the shortest digits, with an exponent from 1e16 and below 1e-4.
func floatText(f float64, bits int) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case f == 0:
		if math.Signbit(f) {
			return "-0.0"
		}
		return "0.0"
	}
	s := strconv.FormatFloat(f, 'e', -1, bits)
	_, e, _ := strings.Cut(s, "e")
	if exp, _ := strconv.Atoi(e); exp < -4 || exp >= 16 {
		return s
	}
	s = strconv.FormatFloat(f, 'f', -1, bits)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

func fromText(to kind) (convert, error) {
	read := func(f func(s string) (any, error)) (convert, error) {
		return func(v any) (any, error) { return f(v.(string)) }, nil
	}
	number := func(f func(s string) (any, error)) (convert, error) {
		return read(func(s string) (any, error) {
			s = strings.TrimFunc(s, unicode.IsSpace)
			if !plainNum.MatchString(s) {
				return nil, errNumber
			}
			return f(strings.ReplaceAll(s, "_", ""))
		})
	}
	switch to.id {
	case boolean: // not trimmed, unlike numbers
		return read(func(s string) (any, error) {
			switch strings.ToLower(s) {
			case "true", "t", "1", "yes", "y":
				return true, nil
			case "false", "f", "0", "no", "n":
				return false, nil
			}
			return nil, errBool
		})
	case integer, bigint:
		plain, _ := number(func(s string) (any, error) {
			n, err := roundedNumber(s, 0)
			if err != nil {
				return nil, err
			}
			if !n.IsInt64() {
				return nil, errRange
			}
			return n.Int64(), inRange(to, n.Int64())
		})
		return read(func(s string) (any, error) {
			if hexNum.MatchString(s) { // without spaces around it, unlike other numbers
				n, err := strconv.ParseInt(strings.ReplaceAll(s, "_", ""), 0, 64)
				if err != nil {
					return nil, errRange
				}
				return n, inRange(to, n)
			}
			return plain(s)
		})
	case float, double:
		bits := 64
		if to.id == float {
			bits = 32
		}
		plain, _ := number(func(s string) (any, error) {
			f, err := strconv.ParseFloat(s, bits)
			if err != nil && !errors.Is(err, strconv.ErrRange) {
				return nil, errNumber
			}
			return f, nil // too large becomes infinite, as in DuckDB
		})
		return read(func(s string) (any, error) {
			switch t := strings.ToLower(strings.TrimFunc(s, unicode.IsSpace)); strings.TrimLeft(t, "+-") {
			case "nan":
				if t != "nan" && t != "-nan" {
					return nil, errNumber
				}
				return math.NaN(), nil
			case "inf", "infinity":
				if len(t)-len(strings.TrimLeft(t, "+-")) > 1 {
					return nil, errNumber
				}
				if t[0] == '-' {
					return math.Inf(-1), nil
				}
				return math.Inf(1), nil
			}
			return plain(s)
		})
	case decimal:
		return number(func(s string) (any, error) {
			n, err := roundedNumber(s, to.s)
			if err != nil {
				return nil, err
			}
			return fits(n, to)
		})
	case date:
		return read(func(s string) (any, error) {
			t, _, err := readDate(s)
			return t, err
		})
	case timestamp:
		return read(readStamp)
	}
	return nil, fmt.Errorf("text cannot be turned into %s here", to)
}

// roundedNumber reads a number that plainNum matched, rounded half away from zero to scale places.
func roundedNumber(s string, scale int) (*big.Int, error) {
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		exp, err := strconv.Atoi(s[i+1:])
		if err != nil || exp > 400 {
			if strings.Trim(s[:i], "+-0.") == "" {
				return new(big.Int), nil
			}
			return nil, errRange
		}
		if exp < -400 {
			return new(big.Int), nil
		}
	}
	n, _ := unscaled(s, scale)
	if n == nil {
		return nil, errNumber
	}
	return n, nil
}

// readDate reads a date the way DuckDB's cast to DATE does. It says how much of the text it used,
// because that cast ignores what comes after the day.
func readDate(s string) (time.Time, int, error) {
	if strings.TrimLeft(s, " \t\n\v\f\r") == "epoch" {
		return time.Unix(0, 0).UTC(), len(s), nil
	}
	m := calendar.FindStringSubmatch(s)
	if m == nil || m[2] != m[4] {
		return time.Time{}, 0, errDate
	}
	year, e1 := strconv.Atoi(m[1])
	month, _ := strconv.Atoi(m[3])
	day, _ := strconv.Atoi(m[5])
	if e1 != nil || year < 1 || year > 9999 {
		return time.Time{}, 0, errDate
	}
	t := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	if t.Month() != time.Month(month) || t.Day() != day || t.Year() != year {
		return time.Time{}, 0, errDate
	}
	used := strings.Index(s, m[1]) + len(m[1]) + len(m[2]) + len(m[3]) + len(m[4]) + len(m[5])
	return t, used, nil
}

// readStamp reads a date and time the way DuckDB's cast to TIMESTAMP does: a zone needs the seconds
// in front of it, and moves the time to UTC.
func readStamp(s string) (any, error) {
	t, used, err := readDate(s)
	if err != nil {
		return nil, err
	}
	rest := s[used:]
	if rest == "" {
		return t, nil
	}
	m := clockTime.FindStringSubmatch(rest)
	if m == nil {
		return nil, errDate
	}
	h, _ := strconv.Atoi(m[1])
	min, _ := strconv.Atoi(m[2])
	sec, _ := strconv.Atoi(m[3])
	frac := (m[4] + "000000")[:6]
	micros, _ := strconv.Atoi(frac)
	if min > 59 || sec > 59 || h > 24 || h == 24 && (min > 0 || sec > 0 || micros > 0) {
		return nil, errDate
	}
	t = t.Add(time.Duration(h)*time.Hour + time.Duration(min)*time.Minute + time.Duration(sec)*time.Second + time.Duration(micros)*time.Microsecond)
	if zone := m[5]; zone != "" && zone != "Z" {
		zh, _ := strconv.Atoi(zone[1:3])
		zm := 0
		if len(zone) > 3 {
			zm, _ = strconv.Atoi(zone[4:6])
		}
		shift := time.Duration(zh)*time.Hour + time.Duration(zm)*time.Minute
		if zone[0] == '+' {
			shift = -shift
		}
		t = t.Add(shift)
	}
	return t, nil
}

func castStep(t *table, s step) ([]func([]any) error, error) {
	col, want := "", "string"
	if err := s.texts(map[string]*string{"column": &col, "to_type": &want}); err != nil {
		return nil, err
	}
	to, err := kindNamed(want)
	if err != nil {
		return nil, err
	}
	at, err := t.find(col)
	if err != nil {
		return nil, err
	}
	out, err := s.text("output_column", col)
	if err != nil {
		return nil, err
	}
	from := t.types[at]
	conv, err := caster(from, to)
	if err != nil {
		return nil, err
	}
	cast := func(row []any) (any, error) {
		if row[at] == nil {
			return nil, nil
		}
		return conv(row[at])
	}
	if out != col {
		return one(t.assign(out, to, to, cast))
	}
	// In place, the column itself takes the new type.
	nullable := t.cols[at].Nullable
	name := t.cols[at].Name
	t.cols[at], t.types[at] = columnOf(name, to), to
	do, err := t.assign(name, to, to, cast)
	t.cols[at].Nullable = nullable
	return one(do, err)
}
