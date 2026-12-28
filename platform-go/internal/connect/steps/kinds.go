package steps

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// kind is a DuckDB type. While the steps run, values are held as:
//
//	boolean bool; integer, bigint int64; float, double float64; decimal *big.Int, scaled;
//	date, timestamp, timestamptz time.Time in UTC; text, literal, clock string; blob []byte
type kind struct {
	id   ident
	p, s int // of a decimal
}

type ident int

const (
	unknown ident = iota
	null
	boolean
	integer
	bigint
	float
	double
	decimal
	date
	clock
	timestamp
	timestamptz
	text
	literal // a string in quotes: DuckDB lets it become any type
	blob
	document // JSON that Python holds as text
)

var names = map[ident]string{unknown: "a type that is not known here", null: "NULL", boolean: "boolean", integer: "int", bigint: "long",
	float: "float", double: "double", decimal: "decimal", date: "date", clock: "time", timestamp: "timestamp", timestamptz: "timestamptz",
	text: "string", literal: "string", blob: "binary", document: "string"}

func (k kind) String() string { return names[k.id] }

func (k kind) isText() bool { return k.id == text || k.id == literal || k.id == document }

var byColumn = map[string]ident{"boolean": boolean, "int": integer, "long": bigint, "float": float, "double": double, "date": date,
	"time": clock, "timestamp": timestamp, "timestamptz": timestamptz, "string": text, "binary": blob, "struct": document, "list": document}

func kindOf(c Column) kind {
	if c.Type == "decimal" {
		if c.Precision == nil || c.Scale == nil || *c.Precision < 1 || *c.Precision > 38 || *c.Scale < 0 || *c.Scale > *c.Precision {
			return kind{id: unknown}
		}
		return kind{id: decimal, p: *c.Precision, s: *c.Scale}
	}
	return kind{id: byColumn[c.Type]}
}

func columnOf(name string, k kind) Column {
	c := Column{Name: name, Type: names[k.id], Nullable: true}
	if k.id == decimal {
		p, s := k.p, k.s
		c.Precision, c.Scale = &p, &s
	}
	return c
}

// named are the types a step can ask for. Python stores text for every other name, so those are refused.
var named = map[string]kind{"string": {id: text}, "str": {id: text}, "int": {id: integer}, "integer": {id: integer}, "long": {id: bigint}, "double": {id: double},
	"float": {id: float}, "boolean": {id: boolean}, "bool": {id: boolean}, "timestamp": {id: timestamp}, "date": {id: date}}

func kindNamed(name string) (kind, error) {
	if k, ok := named[name]; ok {
		return k, nil
	}
	return kind{}, fmt.Errorf("the type %q is not one of string, int, long, float, double, boolean, date, timestamp", name)
}

// loader turns a value of a row into the form the steps work with.
func loader(k kind) func(any) (any, error) {
	wrong := errors.New("the value does not have the type of its column")
	return func(v any) (any, error) {
		switch k.id {
		case decimal:
			s, ok := v.(string)
			if !ok {
				return nil, wrong
			}
			n, exact := unscaled(s, k.s)
			if n == nil || !exact || tooWide(n, k.p) {
				return nil, errors.New("the number does not fit the decimal column")
			}
			return n, nil
		case float:
			f, ok := v.(float64)
			if !ok {
				return nil, wrong
			}
			return float64(float32(f)), nil
		case date, timestamp, timestamptz:
			t, ok := v.(time.Time)
			if !ok {
				return nil, wrong
			}
			if t = t.UTC().Truncate(time.Microsecond); t.Year() < 1 || t.Year() > 9999 {
				return nil, errors.New("the year is outside 1 to 9999")
			}
			return t, nil
		case clock:
			s, ok := v.(string)
			if !ok {
				return nil, wrong
			}
			t, err := time.Parse("15:04:05.999999", s)
			if err != nil {
				return nil, errors.New("not a time of day")
			}
			return t.Format("15:04:05.999999"), nil
		case document:
			raw, ok := v.(json.RawMessage)
			if !ok {
				return nil, wrong
			}
			return pythonJSON(raw)
		}
		return v, nil
	}
}

// storer is the way back, for columns that a step wrote.
func storer(k kind) func(any) any {
	if k.id == decimal {
		return func(v any) any { return scaledText(v.(*big.Int), k.s) }
	}
	return func(v any) any { return v }
}

// unscaled reads a decimal number as a whole number of 10^-scale. When digits are lost it rounds
// half away from zero and says that it was not exact. It returns nil for text that is no number.
func unscaled(s string, scale int) (n *big.Int, exact bool) {
	mantissa, exp := strings.TrimSpace(s), 0
	if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
		if _, err := fmt.Sscanf(mantissa[i+1:]+"\n", "%d\n", &exp); err != nil || exp > 1000 || exp < -1000 {
			return nil, false
		}
		mantissa = mantissa[:i]
	}
	whole, frac, _ := strings.Cut(mantissa, ".")
	digits := whole + frac
	if len(strings.TrimLeft(digits, "+-")) == 0 || strings.ContainsAny(frac, "+-_") || strings.Contains(whole, "_") {
		return nil, false
	}
	n, ok := new(big.Int).SetString(digits, 10)
	if !ok {
		return nil, false
	}
	shift := scale + exp - len(frac)
	if shift >= 0 {
		return n.Mul(n, pow10(shift)), true
	}
	return shrink(n, -shift)
}

// shrink divides by a power of ten and rounds half away from zero.
func shrink(n *big.Int, places int) (*big.Int, bool) {
	by := pow10(places)
	q, r := new(big.Int).QuoRem(n, by, new(big.Int))
	if r.Sign() == 0 {
		return q, true
	}
	if r.Abs(r).Lsh(r, 1).Cmp(by) >= 0 {
		q.Add(q, big.NewInt(int64(n.Sign())))
	}
	return q, false
}

func pow10(n int) *big.Int { return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil) }

func tooWide(n *big.Int, precision int) bool { return n.CmpAbs(pow10(precision)) >= 0 }

func scaledText(n *big.Int, scale int) string {
	s := new(big.Int).Abs(n).String()
	if scale > 0 {
		if len(s) <= scale {
			s = strings.Repeat("0", scale-len(s)+1) + s
		}
		s = s[:len(s)-scale] + "." + s[len(s)-scale:]
	}
	if n.Sign() < 0 {
		s = "-" + s
	}
	return s
}
