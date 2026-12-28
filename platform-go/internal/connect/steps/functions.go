package steps

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

func compare(op string, a, b typed) (typed, error) {
	k, err := common(a.kind, b.kind)
	if err != nil {
		return typed{}, err
	}
	if k.id == null || k.id == blob || k.id == float || k.id == timestamptz || k.id == clock || k.id == unknown {
		return typed{}, fmt.Errorf("%s cannot compare %s here", op, k)
	}
	x, err := a.to(k)
	if err != nil {
		return typed{}, err
	}
	y, err := b.to(k)
	if err != nil {
		return typed{}, err
	}
	return apply(kind{id: boolean}, []typed{x, y}, func(v []any) (any, error) {
		c, err := order(v[0], v[1])
		if err != nil {
			return nil, err
		}
		switch op {
		case "=":
			return c == 0, nil
		case "<>":
			return c != 0, nil
		case "<":
			return c < 0, nil
		case ">":
			return c > 0, nil
		case "<=":
			return c <= 0, nil
		}
		return c >= 0, nil
	}), nil
}

func order(a, b any) (int, error) {
	switch x := a.(type) {
	case int64:
		return cmp.Compare(x, b.(int64)), nil
	case float64:
		if math.IsNaN(x) || math.IsNaN(b.(float64)) {
			return 0, errors.New("NaN cannot be compared here")
		}
		return cmp.Compare(x, b.(float64)), nil
	case string:
		return strings.Compare(x, b.(string)), nil
	case *big.Int:
		return x.Cmp(b.(*big.Int)), nil
	case time.Time:
		return x.Compare(b.(time.Time)), nil
	case bool:
		switch {
		case x == b.(bool):
			return 0, nil
		case x:
			return 1, nil
		}
		return -1, nil
	}
	return 0, errors.New("these values cannot be compared")
}

func like(pattern string) func(string) bool {
	var re strings.Builder
	re.WriteString(`(?s)\A`)
	for _, r := range pattern {
		switch r {
		case '%':
			re.WriteString(`.*`)
		case '_':
			re.WriteString(`.`)
		default:
			re.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	return regexp.MustCompile(re.String() + `\z`).MatchString
}

// texts are functions of text to text or number.
var textFunctions = map[string]struct {
	gives ident
	do    func(string) any
}{
	"upper": {text, func(s string) any { return upper(s) }}, "ucase": {text, func(s string) any { return upper(s) }},
	"lower": {text, func(s string) any { return lower(s) }}, "lcase": {text, func(s string) any { return lower(s) }},
	"trim":   {text, func(s string) any { return strings.TrimFunc(s, isSpace) }},
	"ltrim":  {text, func(s string) any { return strings.TrimLeftFunc(s, isSpace) }},
	"rtrim":  {text, func(s string) any { return strings.TrimRightFunc(s, isSpace) }},
	"sha256": {text, func(s string) any { return hashText(s) }},
	"length": {bigint, func(s string) any { return int64(utf8.RuneCountInString(s)) }},
	"len":    {bigint, func(s string) any { return int64(utf8.RuneCountInString(s)) }},
	"strlen": {bigint, func(s string) any { return int64(len(s)) }},
}

func call(name string, args []typed) (typed, error) {
	if f, ok := textFunctions[name]; ok {
		if len(args) != 1 || !args[0].isText() {
			return typed{}, fmt.Errorf("%s needs one text", name)
		}
		return apply(kind{id: f.gives}, args, func(v []any) (any, error) { return f.do(v[0].(string)), nil }), nil
	}
	switch name {
	case "coalesce", "ifnull":
		if len(args) == 0 || name == "ifnull" && len(args) != 2 {
			return typed{}, fmt.Errorf("%s has the wrong number of values", name)
		}
		k, xs, err := unify(args)
		return typed{kind: k, eval: func(row []any) (any, error) {
			for _, x := range xs {
				if v, err := x.eval(row); err != nil || v != nil {
					return v, err
				}
			}
			return nil, nil
		}}, err
	case "nullif":
		if len(args) != 2 || args[0].id == null || args[0].id == literal {
			return typed{}, errors.New("nullif needs a column and a value")
		}
		same, err := compare("=", args[0], args[1])
		return typed{kind: args[0].kind, eval: func(row []any) (any, error) {
			if hit, err := same.eval(row); err != nil || hit == true {
				return nil, err
			}
			return args[0].eval(row)
		}}, err
	case "concat":
		xs := make([]typed, len(args))
		for i, a := range args {
			var err error
			if xs[i], err = a.to(kind{id: text}); err != nil {
				return typed{}, err
			}
		}
		return typed{kind: kind{id: text}, eval: func(row []any) (any, error) {
			var b strings.Builder
			for _, x := range xs {
				v, err := x.eval(row)
				if err != nil {
					return nil, err
				}
				if v != nil {
					b.WriteString(v.(string))
				}
			}
			return b.String(), nil
		}}, nil
	case "replace":
		if len(args) != 3 || !args[0].isText() || !args[1].isText() || !args[2].isText() {
			return typed{}, errors.New("replace needs three texts")
		}
		return apply(kind{id: text}, args, func(v []any) (any, error) {
			return replaceAll(v[0].(string), v[1].(string), v[2].(string)), nil
		}), nil
	case "left", "right", "substring", "substr":
		return part(name, args)
	case "year", "month", "day", "hour", "minute":
		if len(args) != 1 || args[0].id != date && args[0].id != timestamp {
			return typed{}, fmt.Errorf("%s needs a date or timestamp", name)
		}
		return apply(kind{id: bigint}, args, func(v []any) (any, error) {
			t := v[0].(time.Time)
			return int64(map[string]int{"year": t.Year(), "month": int(t.Month()), "day": t.Day(), "hour": t.Hour(), "minute": t.Minute()}[name]), nil
		}), nil
	case "abs", "round", "floor", "ceil", "ceiling":
		return rounded(name, args)
	}
	return typed{}, fmt.Errorf("the function %s is not supported here", name)
}

// part is left, right and substring, with places given as whole numbers that are not negative.
func part(name string, args []typed) (typed, error) {
	if len(args) < 2 || len(args) > 3 || len(args) == 3 && name[0] != 's' || !args[0].isText() {
		return typed{}, fmt.Errorf("%s needs a text and whole numbers", name)
	}
	for _, a := range args[1:] {
		if a.id != integer && a.id != bigint {
			return typed{}, fmt.Errorf("%s needs a text and whole numbers", name)
		}
	}
	return apply(kind{id: text}, args, func(v []any) (any, error) {
		s := []rune(v[0].(string))
		at, length := v[1].(int64), int64(len(s))
		if len(v) == 3 {
			length = v[2].(int64)
		}
		if at < 0 || length < 0 {
			return nil, fmt.Errorf("%s with a negative number is not supported", name)
		}
		at, length = min(at, 1<<31), min(length, 1<<31)
		switch name {
		case "left":
			return string(s[:min(at, int64(len(s)))]), nil
		case "right":
			return string(s[max(int64(len(s))-at, 0):]), nil
		}
		if len(v) == 2 {
			length++ // place 0 uses one up
		}
		return piece(string(s), int(at), int(length)), nil
	}), nil
}

func rounded(name string, args []typed) (typed, error) {
	bad := fmt.Errorf("%s needs a double or decimal", name)
	if len(args) == 0 || len(args) > 2 || len(args) == 2 && name != "round" {
		return typed{}, bad
	}
	places, k := 0, args[0].kind
	if len(args) == 2 {
		n, ok := args[1].fixed.(int64)
		if !ok || n < 0 || n > 15 {
			return typed{}, errors.New("round needs a fixed number of places from 0 to 15")
		}
		places = int(n)
	}
	args = args[:1]
	switch {
	case k.id == double:
		return apply(k, args, func(v []any) (any, error) { return roundFloat(name, v[0].(float64), places), nil }), nil
	case k.id == decimal && name == "abs":
		return apply(k, args, func(v []any) (any, error) { return new(big.Int).Abs(v[0].(*big.Int)), nil }), nil
	case k.id == decimal:
		if places >= k.s {
			return args[0], nil
		}
		by := k.s - places
		out := kind{id: decimal, p: k.p, s: places}
		return apply(out, args, func(v []any) (any, error) {
			n := v[0].(*big.Int)
			if name == "round" {
				q, _ := shrink(n, by)
				return q, nil
			}
			q, r := new(big.Int).QuoRem(n, pow10(by), new(big.Int))
			if name == "floor" && r.Sign() < 0 {
				q.Sub(q, big.NewInt(1))
			} else if name != "floor" && r.Sign() > 0 {
				q.Add(q, big.NewInt(1))
			}
			return q, nil
		}), nil
	case (k.id == integer || k.id == bigint) && name == "abs":
		return apply(k, args, func(v []any) (any, error) {
			n := v[0].(int64)
			if n < 0 {
				return whole("-", 0, n, k)
			}
			return n, nil
		}), nil
	}
	return typed{}, bad
}

func roundFloat(name string, f float64, places int) float64 {
	switch name {
	case "abs":
		return math.Abs(f)
	case "floor":
		return math.Floor(f)
	case "round":
		if places == 0 {
			return math.Round(f)
		}
		by := math.Pow10(places)
		if r := math.Round(f*by) / by; !math.IsInf(r, 0) && !math.IsNaN(r) {
			return r
		}
		return f
	}
	return math.Ceil(f)
}
