package steps

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

func dateStep(t *table, s step) ([]func([]any) error, error) {
	col, op := "", "year"
	if err := s.texts(map[string]*string{"column": &col, "operation": &op}); err != nil {
		return nil, err
	}
	out, err := s.text("output_column", col+"_"+op)
	if err != nil {
		return nil, err
	}
	at, moment, err := t.moment(col)
	if err != nil {
		return nil, err
	}
	extra, err := s.params("extra")
	if err != nil {
		return nil, err
	}
	var do func(row []any, x time.Time) (any, error)
	if op == "date_diff" {
		do, err = difference(t, extra, col)
	} else {
		var f func(time.Time) (any, error)
		f, err = datePart(op, extra)
		do = func(_ []any, x time.Time) (any, error) { return f(x) }
	}
	if err != nil {
		return nil, err
	}
	return one(t.assign(out, kind{id: text}, kind{id: text}, func(row []any) (any, error) {
		if row[at] == nil {
			return nil, nil
		}
		x, err := moment(row[at])
		if err != nil {
			return nil, err
		}
		return do(row, x)
	}))
}

// moment finds a column and reads it as a timestamp.
func (t *table) moment(col string) (int, func(any) (time.Time, error), error) {
	at, err := t.find(col)
	if err != nil {
		return 0, nil, err
	}
	conv, err := caster(t.types[at], kind{id: timestamp})
	if err != nil {
		return 0, nil, err
	}
	return at, func(v any) (time.Time, error) {
		x, err := conv(v)
		if err != nil {
			return time.Time{}, err
		}
		return x.(time.Time), nil
	}, nil
}

func datePart(op string, extra step) (func(time.Time) (any, error), error) {
	whole := func(f func(time.Time) int) (func(time.Time) (any, error), error) {
		return func(x time.Time) (any, error) { return strconv.Itoa(f(x)), nil }, nil
	}
	switch op {
	case "year":
		return whole(time.Time.Year)
	case "month":
		return whole(func(x time.Time) int { return int(x.Month()) })
	case "day":
		return whole(time.Time.Day)
	case "hour":
		return whole(time.Time.Hour)
	case "minute":
		return whole(time.Time.Minute)
	case "epoch":
		return func(x time.Time) (any, error) { return floatText(float64(x.UnixMicro())/1e6, 64), nil }, nil
	case "date_format":
		format, err := extra.text("format", "%Y-%m-%d")
		if err != nil {
			return nil, err
		}
		f, err := strftime(format)
		return func(x time.Time) (any, error) { return f(x), nil }, err
	case "date_add":
		n := 1
		if raw, ok := extra.fields["value"]; ok {
			var err error
			if n, err = strconv.Atoi(strings.TrimSpace(strings.Trim(string(raw), `"`))); err != nil || n > 1e6 || n < -1e6 {
				return nil, errors.New("value must be a whole number, at most a million")
			}
		}
		unit, err := extra.text("unit", "DAY")
		if err != nil {
			return nil, err
		}
		add, err := adder(strings.ToLower(unit), n)
		if err != nil {
			return nil, err
		}
		return func(x time.Time) (any, error) {
			y := add(x)
			if y.Year() < 1 {
				return nil, errors.New("the result is before the year 1")
			}
			return y.Format("2006-01-02 15:04:05.999999"), nil
		}, nil
	}
	return nil, fmt.Errorf("the date operation %q is not known", op)
}

func adder(unit string, n int) (func(time.Time) time.Time, error) {
	fixed := map[string]time.Duration{"second": time.Second, "minute": time.Minute, "hour": time.Hour, "day": 24 * time.Hour, "week": 7 * 24 * time.Hour}
	unit = strings.TrimSuffix(unit, "s")
	if d, ok := fixed[unit]; ok {
		if days := int(d / (24 * time.Hour)); days > 0 {
			return func(x time.Time) time.Time { return x.AddDate(0, 0, days*n) }, nil
		}
		return func(x time.Time) time.Time { return x.Add(time.Duration(n) * d) }, nil
	}
	switch unit {
	case "year":
		n *= 12
	case "month":
	default:
		return nil, fmt.Errorf("the unit %q is not known", unit)
	}
	return func(x time.Time) time.Time { // the last day of a shorter month, not the first of the next
		first := time.Date(x.Year(), x.Month()+time.Month(n), 1, 0, 0, 0, 0, time.UTC)
		day := min(x.Day(), first.AddDate(0, 1, -1).Day())
		return first.AddDate(0, 0, day-1).Add(x.Sub(x.Truncate(24 * time.Hour)))
	}, nil
}

// difference counts how many borders of the unit lie between two times, like DuckDB's datediff.
func difference(t *table, extra step, col string) (func([]any, time.Time) (any, error), error) {
	unit, other := "day", col
	if err := extra.texts(map[string]*string{"unit": &unit, "other": &other}); err != nil {
		return nil, err
	}
	at, moment, err := t.moment(other)
	if err != nil {
		return nil, err
	}
	var place func(time.Time) int64
	since := func(seconds int64) func(time.Time) int64 {
		return func(x time.Time) int64 { // down, also before 1970
			n := x.Unix()
			if n%seconds < 0 {
				n -= seconds
			}
			return n / seconds
		}
	}
	switch strings.ToLower(unit) {
	case "year":
		place = func(x time.Time) int64 { return int64(x.Year()) }
	case "month":
		place = func(x time.Time) int64 { return int64(x.Year())*12 + int64(x.Month()) }
	case "day":
		place = func(x time.Time) int64 { return x.Truncate(24*time.Hour).Unix() / 86400 }
	case "hour":
		place = since(3600)
	case "minute":
		place = since(60)
	case "second":
		place = since(1)
	default:
		return nil, fmt.Errorf("the unit %q is not known", unit)
	}
	return func(row []any, x time.Time) (any, error) {
		if row[at] == nil {
			return nil, nil
		}
		from, err := moment(row[at])
		if err != nil {
			return nil, err
		}
		return strconv.FormatInt(place(x)-place(from), 10), nil
	}, nil
}

var stamps = map[string]string{"Y": "2006", "y": "06", "m": "01", "d": "02", "H": "15", "I": "03", "M": "04", "S": "05", "p": "PM",
	"a": "Mon", "A": "Monday", "b": "Jan", "B": "January", "j": "002", "-d": "2", "-m": "1", "-I": "3", "-M": "4", "-S": "5"}

func strftime(format string) (func(time.Time) string, error) {
	var parts []func(time.Time) string
	for format != "" {
		i := strings.IndexByte(format, '%')
		if i < 0 {
			i = len(format)
		}
		if plain := format[:i]; plain != "" {
			parts = append(parts, func(time.Time) string { return plain })
		}
		if format = format[i:]; format == "" {
			break
		}
		n := 2
		if strings.HasPrefix(format, "%-") {
			n = 3
		}
		if len(format) < n {
			return nil, errors.New("the date format ends in the middle of a code")
		}
		code := format[1:n]
		format = format[n:]
		switch layout, known := stamps[code]; {
		case known:
			parts = append(parts, func(x time.Time) string { return x.Format(layout) })
		case code == "%":
			parts = append(parts, func(time.Time) string { return "%" })
		case code == "f":
			parts = append(parts, func(x time.Time) string { return fmt.Sprintf("%06d", x.Nanosecond()/1000) })
		case code == "-H":
			parts = append(parts, func(x time.Time) string { return strconv.Itoa(x.Hour()) })
		default:
			return nil, fmt.Errorf("the date code %%%s is not known here", code)
		}
	}
	return func(x time.Time) string {
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(p(x))
		}
		return b.String()
	}, nil
}
