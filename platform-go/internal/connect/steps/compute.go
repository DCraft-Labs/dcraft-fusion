package steps

import (
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

// typed is a compiled expression. The value it gives is nil for NULL.
type typed struct {
	kind
	eval  value
	fixed any // the value of a constant
}

func mathStep(t *table, s step) ([]func([]any) error, error) {
	col, as := "", "double"
	if err := s.texts(map[string]*string{"column": &col, "output_type": &as}); err != nil {
		return nil, err
	}
	sql, err := s.text("expression", col)
	if err != nil {
		return nil, err
	}
	out, err := s.text("output_column", col)
	if err != nil {
		return nil, err
	}
	if _, err := t.find(col); err != nil {
		return nil, err
	}
	return computed(t, sql, out, as)
}

func expressionStep(t *table, s step) ([]func([]any) error, error) {
	sql, out, as := "", "expr_result", "string"
	if err := s.texts(map[string]*string{"expression": &sql, "output_column": &out, "output_type": &as}); err != nil {
		return nil, err
	}
	return computed(t, sql, out, as)
}

func computed(t *table, sql, out, as string) ([]func([]any) error, error) {
	to, err := kindNamed(as)
	if err != nil {
		return nil, err
	}
	n, err := parse(sql)
	if err != nil {
		return nil, err
	}
	x, err := t.compile(n)
	if err != nil {
		return nil, err
	}
	return one(t.assign(out, to, x.kind, x.eval))
}

func constant(k kind, v any) typed {
	return typed{kind: k, eval: func([]any) (any, error) { return v, nil }, fixed: v}
}

// to casts an expression.
func (x typed) to(k kind) (typed, error) {
	conv, err := caster(x.kind, k)
	if err != nil {
		return typed{}, err
	}
	return typed{kind: k, eval: func(row []any) (any, error) {
		v, err := x.eval(row)
		if err != nil || v == nil {
			return nil, err
		}
		return conv(v)
	}}, nil
}

// apply calls f when no argument is NULL; otherwise the result is NULL.
func apply(k kind, args []typed, f func(v []any) (any, error)) typed {
	return typed{kind: k, eval: func(row []any) (any, error) {
		vals, missing := make([]any, len(args)), false
		for i, a := range args {
			v, err := a.eval(row)
			if err != nil {
				return nil, err
			}
			vals[i], missing = v, missing || v == nil
		}
		if missing {
			return nil, nil
		}
		return f(vals)
	}}
}

func (t *table) compile(n *node) (typed, error) {
	switch n.op {
	case "column":
		at, err := t.find(n.text)
		if err != nil {
			return typed{}, err
		}
		if t.types[at].id == unknown {
			return typed{}, fmt.Errorf("the column %s has a type that steps cannot use", n.text)
		}
		return typed{kind: t.types[at], eval: func(row []any) (any, error) { return row[at], nil }}, nil
	case "number":
		return numberOf(n.text)
	case "string":
		return constant(kind{id: literal}, n.text), nil
	case "true", "false":
		return constant(kind{id: boolean}, n.op == "true"), nil
	case "null":
		return constant(kind{id: null}, nil), nil
	}
	args := make([]typed, len(n.args))
	for i, a := range n.args {
		x, err := t.compile(a)
		if err != nil {
			return typed{}, err
		}
		args[i] = x
	}
	switch n.op {
	case "cast":
		return args[0].to(n.as)
	case "negative":
		return arithmetic("-", constant(kind{id: integer}, int64(0)), args[0])
	case "+", "-", "*", "/", "%":
		return arithmetic(n.op, args[0], args[1])
	case "||":
		if !args[0].isText() || !args[1].isText() {
			return typed{}, errors.New("|| needs text on both sides. Use CAST(... AS VARCHAR)")
		}
		return apply(kind{id: text}, args, func(v []any) (any, error) { return v[0].(string) + v[1].(string), nil }), nil
	case "is null":
		return typed{kind: kind{id: boolean}, eval: func(row []any) (any, error) {
			v, err := args[0].eval(row)
			return v == nil, err
		}}, nil
	case "=", "<>", "<", ">", "<=", ">=":
		return compare(n.op, args[0], args[1])
	case "in":
		out := constant(kind{id: boolean}, false)
		if len(args) == 1 {
			return typed{}, errors.New("IN needs a list")
		}
		for _, a := range args[1:] {
			same, err := compare("=", args[0], a)
			if err != nil {
				return typed{}, err
			}
			out = logic("or", out, same)
		}
		return out, nil
	case "like":
		if !args[0].isText() || n.args[1].op != "string" {
			return typed{}, errors.New("LIKE needs text and a pattern in quotes")
		}
		match := like(n.args[1].text)
		return apply(kind{id: boolean}, args[:1], func(v []any) (any, error) { return match(v[0].(string)), nil }), nil
	case "and", "or", "not":
		for _, a := range args {
			if a.id != boolean && a.id != null {
				return typed{}, fmt.Errorf("%s needs conditions, not %s", strings.ToUpper(n.op), a.kind)
			}
		}
		if n.op == "not" {
			return apply(kind{id: boolean}, args, func(v []any) (any, error) { return !v[0].(bool), nil }), nil
		}
		return logic(n.op, args[0], args[1]), nil
	case "case":
		return choose(args)
	case "call":
		return call(n.text, args)
	}
	return typed{}, fmt.Errorf("%s is not supported", n.op)
}

func numberOf(s string) (typed, error) {
	if strings.ContainsAny(s, "eE") {
		f, err := strconv.ParseFloat(s, 64)
		return constant(kind{id: double}, f), err
	}
	whole, frac, isDecimal := strings.Cut(s, ".")
	if !isDecimal || frac == "" {
		n, err := strconv.ParseInt(whole, 10, 64)
		if err != nil || isDecimal {
			return typed{}, fmt.Errorf("the number %s is not supported", s)
		}
		if n == int64(int32(n)) {
			return constant(kind{id: integer}, n), nil
		}
		return constant(kind{id: bigint}, n), nil
	}
	n, _ := unscaled(s, len(frac))
	width := max(len(strings.TrimLeft(whole, "0"))+len(frac), len(frac), 1)
	if n == nil || width > 38 {
		return typed{}, fmt.Errorf("the number %s is too long", s)
	}
	return constant(kind{id: decimal, p: width, s: len(frac)}, n), nil
}

func logic(op string, a, b typed) typed {
	decides := op == "or"
	return typed{kind: kind{id: boolean}, eval: func(row []any) (any, error) {
		x, err := a.eval(row)
		if err != nil {
			return nil, err
		}
		y, err := b.eval(row)
		switch {
		case err != nil:
			return nil, err
		case x == decides || y == decides:
			return decides, nil
		case x == nil || y == nil:
			return nil, nil
		}
		return !decides, nil
	}}
}

func choose(args []typed) (typed, error) {
	results := []typed{args[len(args)-1]}
	for i := 0; i+1 < len(args); i += 2 {
		if args[i].id != boolean && args[i].id != null {
			return typed{}, errors.New("WHEN needs a condition")
		}
		results = append(results, args[i+1])
	}
	k, results, err := unify(results)
	if err != nil {
		return typed{}, err
	}
	return typed{kind: k, eval: func(row []any) (any, error) {
		for i := 0; i+1 < len(args); i += 2 {
			hit, err := args[i].eval(row)
			if err != nil {
				return nil, err
			}
			if hit == true {
				return results[1+i/2].eval(row)
			}
		}
		return results[0].eval(row)
	}}, nil
}

// asDecimal is the decimal type a whole number takes next to a decimal.
func asDecimal(k kind) kind {
	switch k.id {
	case integer:
		return kind{id: decimal, p: 10}
	case bigint:
		return kind{id: decimal, p: 19}
	}
	return k
}

func (k kind) isNumber() bool {
	return k.id == integer || k.id == bigint || k.id == double || k.id == decimal
}

// common is the type in which DuckDB compares or combines two types.
func common(a, b kind) (kind, error) {
	switch {
	case a == b || b.id == null:
		return a, nil
	case a.id == null:
		return b, nil
	case a.isText() && b.isText():
		return kind{id: text}, nil
	case b.id == literal && a.id != decimal && a.id != boolean: // the text in quotes takes the other type
		return a, nil
	case a.id == literal && b.id != decimal && b.id != boolean:
		return b, nil
	case a.isNumber() && b.isNumber():
		switch {
		case a.id == double || b.id == double:
			return kind{id: double}, nil
		case a.id == decimal || b.id == decimal:
			x, y := asDecimal(a), asDecimal(b)
			k := kind{id: decimal, s: max(x.s, y.s)}
			if k.p = max(x.p-x.s, y.p-y.s) + k.s; k.p > 38 {
				return k, errors.New("the numbers have too many digits together")
			}
			return k, nil
		}
		return kind{id: bigint}, nil
	case (a.id == date || a.id == timestamp) && (b.id == date || b.id == timestamp):
		return kind{id: timestamp}, nil
	}
	return kind{}, fmt.Errorf("%s and %s cannot be combined. Use CAST", a, b)
}

func unify(xs []typed) (kind, []typed, error) {
	k := xs[0].kind
	var err error
	for _, x := range xs[1:] {
		if x.id == literal && k.id != literal && !k.isText() && k.id != null || k.id == literal && !x.isText() && x.id != null {
			return k, nil, fmt.Errorf("%s and %s cannot be results of one expression. Use CAST", k, x.kind)
		}
		if k, err = common(k, x.kind); err != nil {
			return k, nil, err
		}
	}
	if k.id == literal {
		k.id = text
	}
	out := make([]typed, len(xs))
	for i, x := range xs {
		if out[i], err = x.to(k); err != nil {
			return k, nil, err
		}
	}
	return k, out, nil
}

func arithmetic(op string, a, b typed) (typed, error) {
	if !a.isNumber() && a.id != null || !b.isNumber() && b.id != null {
		return typed{}, fmt.Errorf("%s does not work here with %s and %s. Use CAST", op, a.kind, b.kind)
	}
	if a.id == null || b.id == null {
		return typed{}, errors.New("arithmetic with NULL is not supported")
	}
	if op == "/" || a.id == double || b.id == double {
		return floating(op, a, b)
	}
	if a.id != decimal && b.id != decimal {
		k := kind{id: integer}
		if a.id == bigint || b.id == bigint {
			k.id = bigint
		}
		return apply(k, []typed{a, b}, func(v []any) (any, error) { return whole(op, v[0].(int64), v[1].(int64), k) }), nil
	}
	x, y := asDecimal(a.kind), asDecimal(b.kind)
	var k kind
	switch op {
	case "*":
		k = kind{id: decimal, p: min(x.p+y.p, 38), s: x.s + y.s}
		if k.s > 38 {
			return typed{}, errors.New("the result has too many digits after the point")
		}
	case "+", "-":
		k = kind{id: decimal, s: max(x.s, y.s)}
		k.p = min(max(x.p-x.s, y.p-y.s)+k.s+1, 38)
	default:
		return typed{}, errors.New("% needs whole numbers")
	}
	if k.p > 18 && x.p <= 18 && y.p <= 18 && (op != "*" || k.s < 18) {
		k.p = 18 // DuckDB does not go from 64 to 128 bits by itself
	}
	if op != "*" {
		x.s, y.s = k.s, k.s
	}
	left, err := a.to(kind{id: decimal, p: 38, s: x.s})
	if err != nil {
		return typed{}, err
	}
	right, err := b.to(kind{id: decimal, p: 38, s: y.s})
	if err != nil {
		return typed{}, err
	}
	return apply(k, []typed{left, right}, func(v []any) (any, error) {
		n, p, q := new(big.Int), v[0].(*big.Int), v[1].(*big.Int)
		switch op {
		case "*":
			n.Mul(p, q)
		case "+":
			n.Add(p, q)
		default:
			n.Sub(p, q)
		}
		return fits(n, k)
	}), nil
}

func floating(op string, a, b typed) (typed, error) {
	x, err := a.to(kind{id: double})
	if err != nil {
		return typed{}, err
	}
	y, err := b.to(kind{id: double})
	if err != nil {
		return typed{}, err
	}
	if op == "%" {
		return typed{}, errors.New("% needs whole numbers")
	}
	return apply(kind{id: double}, []typed{x, y}, func(v []any) (any, error) {
		p, q := v[0].(float64), v[1].(float64)
		var r float64
		switch op {
		case "+":
			r = p + q
		case "-":
			r = p - q
		case "*":
			r = p * q
		default:
			if q == 0 {
				return nil, nil
			}
			r = p / q
		}
		return r, nil
	}), nil
}

func whole(op string, a, b int64, k kind) (any, error) {
	n := new(big.Int)
	switch x, y := big.NewInt(a), big.NewInt(b); op {
	case "+":
		n.Add(x, y)
	case "-":
		n.Sub(x, y)
	case "*":
		n.Mul(x, y)
	default:
		if b == 0 {
			return nil, nil
		}
		n.Rem(x, y)
	}
	if !n.IsInt64() {
		return nil, errRange
	}
	return n.Int64(), inRange(k, n.Int64())
}
