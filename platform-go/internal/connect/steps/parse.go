package steps

import (
	"fmt"
	"regexp"
	"strings"
)

// node is a part of an SQL expression.
type node struct {
	op   string // an operator, a function in lower case, or one of: column, number, string, true, false, null, case, cast
	text string // the name, the number or the string
	as   kind   // cast
	args []*node
}

var token = regexp.MustCompile(`^(?:(\d+\.?\d*(?:[eE][+-]?\d+)?|\.\d+(?:[eE][+-]?\d+)?)|([A-Za-z_][A-Za-z0-9_]*)|"((?:[^"]|"")+)"|'((?:[^']|'')*)'|(::|\|\||<>|!=|<=|>=|==|[-+*/%(),=<>]))`)

type parser struct {
	toks []tok
	at   int
}

type tok struct{ kind, text string } // kind: number, word, name, string, sign or end

func split(sql string) ([]tok, error) {
	var out []tok
	for {
		sql = strings.TrimLeft(sql, " \t\r\n")
		if sql == "" {
			return append(out, tok{kind: "end"}), nil
		}
		m := token.FindStringSubmatchIndex(sql)
		if m == nil || strings.HasPrefix(sql, "--") || strings.HasPrefix(sql, "/*") {
			return nil, fmt.Errorf("it uses a sign that is not supported here, at %q", short(sql))
		}
		for i, kind := range []string{"number", "word", "name", "string", "sign"} {
			if from := m[2+2*i]; from >= 0 {
				t := tok{kind, sql[from:m[3+2*i]]}
				switch kind {
				case "name":
					t.text = strings.ReplaceAll(t.text, `""`, `"`)
				case "string":
					t.text = strings.ReplaceAll(t.text, `''`, `'`)
				}
				out = append(out, t)
			}
		}
		sql = sql[m[1]:]
	}
}

func short(s string) string {
	if r := []rune(s); len(r) > 12 {
		return string(r[:12])
	}
	return s
}

func parse(sql string) (*node, error) {
	toks, err := split(sql)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks}
	n, err := p.expr(0)
	if err != nil {
		return nil, err
	}
	if p.peek().kind != "end" {
		return nil, p.unexpected()
	}
	return n, nil
}

func (p *parser) peek() tok { return p.toks[p.at] }

func (p *parser) unexpected() error {
	if p.peek().kind == "end" {
		return fmt.Errorf("the expression ends too early")
	}
	return fmt.Errorf("the expression has %q where it is not supported", short(p.peek().text))
}

// word takes the next token when it is this SQL word.
func (p *parser) word(w string) bool {
	if t := p.peek(); t.kind == "word" && strings.EqualFold(t.text, w) {
		p.at++
		return true
	}
	return false
}

func (p *parser) sign(s string) bool {
	if t := p.peek(); t.kind == "sign" && t.text == s {
		p.at++
		return true
	}
	return false
}

func (p *parser) need(ok bool) error {
	if ok {
		return nil
	}
	return p.unexpected()
}

// How tightly operators bind, as in PostgreSQL's grammar, which DuckDB uses.
const (
	byOr = iota + 1
	byAnd
	byNot
	byIs
	byCompare
	byIn
	byConcat
	byAdd
	byMultiply
	byMinus
)

var binds = map[string]int{"=": byCompare, "==": byCompare, "<>": byCompare, "!=": byCompare, "<": byCompare, ">": byCompare, "<=": byCompare,
	">=": byCompare, "||": byConcat, "+": byAdd, "-": byAdd, "*": byMultiply, "/": byMultiply, "%": byMultiply}

var spelled = map[string]string{"==": "=", "!=": "<>"}

func (p *parser) expr(least int) (*node, error) {
	left, err := p.prefix()
	if err != nil {
		return nil, err
	}
	for {
		next, more, err := p.infix(left, least)
		if err != nil {
			return nil, err
		}
		if !more {
			return left, nil
		}
		left = next
	}
}

func (p *parser) infix(left *node, least int) (*node, bool, error) {
	t, start := p.peek(), p.at
	if t.kind == "sign" {
		if t.text == "::" {
			p.at++
			as, err := p.typeName()
			return &node{op: "cast", as: as, args: []*node{left}}, true, err
		}
		bind, ok := binds[t.text]
		if !ok || bind <= least {
			return nil, false, nil
		}
		p.at++
		right, err := p.expr(bind)
		if err != nil {
			return nil, false, err
		}
		if n := p.peek(); bind == byCompare && n.kind == "sign" && binds[n.text] == byCompare {
			return nil, false, p.unexpected()
		}
		op := t.text
		if s, ok := spelled[op]; ok {
			op = s
		}
		return &node{op: op, args: []*node{left, right}}, true, nil
	}
	if t.kind != "word" {
		return nil, false, nil
	}
	switch strings.ToLower(t.text) {
	case "or", "and":
		bind := byOr
		if strings.EqualFold(t.text, "and") {
			bind = byAnd
		}
		if bind <= least {
			return nil, false, nil
		}
		p.at++
		right, err := p.expr(bind)
		return &node{op: strings.ToLower(t.text), args: []*node{left, right}}, true, err
	case "is":
		if byIs <= least {
			return nil, false, nil
		}
		p.at++
		not := p.word("not")
		if err := p.need(p.word("null")); err != nil {
			return nil, false, err
		}
		return negate(&node{op: "is null", args: []*node{left}}, not), true, nil
	case "not", "in", "between", "like":
		if byIn <= least {
			return nil, false, nil
		}
		not := p.word("not")
		n, err := p.test(left)
		if err != nil || n == nil {
			p.at = start
			return nil, false, err
		}
		return negate(n, not), true, nil
	}
	return nil, false, nil
}

func negate(n *node, not bool) *node {
	if not {
		return &node{op: "not", args: []*node{n}}
	}
	return n
}

func (p *parser) test(left *node) (*node, error) {
	switch {
	case p.word("in"):
		if err := p.need(p.sign("(")); err != nil {
			return nil, err
		}
		list, err := p.list()
		return &node{op: "in", args: append([]*node{left}, list...)}, err
	case p.word("like"):
		pattern, err := p.expr(byIn)
		return &node{op: "like", args: []*node{left, pattern}}, err
	case p.word("between"):
		low, err := p.expr(byIn)
		if err != nil {
			return nil, err
		}
		if err := p.need(p.word("and")); err != nil {
			return nil, err
		}
		high, err := p.expr(byIn)
		return &node{op: "and", args: []*node{{op: ">=", args: []*node{left, low}}, {op: "<=", args: []*node{left, high}}}}, err
	}
	return nil, p.unexpected()
}

// list reads expressions up to the closing bracket.
func (p *parser) list() ([]*node, error) {
	var out []*node
	if p.sign(")") {
		return nil, nil
	}
	for {
		n, err := p.expr(0)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
		if p.sign(")") {
			return out, nil
		}
		if err := p.need(p.sign(",")); err != nil {
			return nil, err
		}
	}
}

func (p *parser) prefix() (*node, error) {
	t := p.peek()
	switch t.kind {
	case "number", "string":
		p.at++
		return &node{op: t.kind, text: t.text}, nil
	case "name":
		p.at++
		return &node{op: "column", text: t.text}, nil
	case "sign":
		switch {
		case p.sign("("):
			n, err := p.expr(0)
			if err != nil {
				return nil, err
			}
			return n, p.need(p.sign(")"))
		case p.sign("-"):
			n, err := p.expr(byMinus)
			return &node{op: "negative", args: []*node{n}}, err
		}
	case "word":
		return p.named(strings.ToLower(t.text), t.text)
	}
	return nil, p.unexpected()
}

// Words that cannot be a column name without quotes, or that DuckDB gives a meaning of its own.
var reserved = map[string]bool{"and": true, "or": true, "in": true, "is": true, "like": true, "between": true, "then": true, "when": true,
	"else": true, "end": true, "select": true, "from": true, "where": true, "all": true, "any": true, "some": true, "order": true, "group": true,
	"user": true, "current_user": true, "session_user": true, "current_date": true, "current_time": true, "current_timestamp": true,
	"localtime": true, "localtimestamp": true, "interval": true, "array": true, "distinct": true, "exists": true, "table": true, "default": true,
	"desc": true, "asc": true, "limit": true, "offset": true, "using": true, "with": true, "union": true, "unique": true, "check": true,
	"collate": true, "column": true, "constraint": true, "create": true, "primary": true, "references": true, "to": true, "as": true, "on": true,
	"analyse": true, "analyze": true, "both": true, "leading": true, "trailing": true, "for": true, "foreign": true, "grant": true, "having": true,
	"into": true, "lateral": true, "only": true, "returning": true, "symmetric": true, "asymmetric": true, "variadic": true, "window": true,
	"fetch": true, "except": true, "intersect": true, "do": true, "deferrable": true, "initially": true, "placing": true, "current_role": true,
	"current_catalog": true, "current_schema": true, "date": true, "time": true, "timestamp": true, "qualify": true, "pivot": true, "unpivot": true,
	"glob": true, "ilike": true, "similar": true, "isnull": true, "notnull": true, "rowid": true}

func (p *parser) named(low, asWritten string) (*node, error) {
	p.at++
	switch low {
	case "true", "false", "null":
		return &node{op: low}, nil
	case "not":
		n, err := p.expr(byNot - 1)
		return &node{op: "not", args: []*node{n}}, err
	case "case":
		return p.cases()
	case "cast":
		if err := p.need(p.sign("(")); err != nil {
			return nil, err
		}
		n, err := p.expr(0)
		if err != nil {
			return nil, err
		}
		if err := p.need(p.word("as")); err != nil {
			return nil, err
		}
		as, err := p.typeName()
		if err != nil {
			return nil, err
		}
		return &node{op: "cast", as: as, args: []*node{n}}, p.need(p.sign(")"))
	}
	if reserved[low] {
		p.at--
		return nil, p.unexpected()
	}
	if p.sign("(") {
		args, err := p.list()
		return &node{op: "call", text: low, args: args}, err
	}
	return &node{op: "column", text: asWritten}, nil
}

// cases reads CASE. Its arguments are pairs of condition and result, then the ELSE part.
func (p *parser) cases() (*node, error) {
	var of *node
	var err error
	if !p.word("when") {
		if of, err = p.expr(0); err != nil {
			return nil, err
		}
		if err := p.need(p.word("when")); err != nil {
			return nil, err
		}
	}
	out := &node{op: "case"}
	for {
		when, err := p.expr(0)
		if err != nil {
			return nil, err
		}
		if of != nil {
			when = &node{op: "=", args: []*node{of, when}}
		}
		if err := p.need(p.word("then")); err != nil {
			return nil, err
		}
		then, err := p.expr(0)
		if err != nil {
			return nil, err
		}
		out.args = append(out.args, when, then)
		if !p.word("when") {
			break
		}
	}
	otherwise := &node{op: "null"}
	if p.word("else") {
		if otherwise, err = p.expr(0); err != nil {
			return nil, err
		}
	}
	out.args = append(out.args, otherwise)
	return out, p.need(p.word("end"))
}

var sqlTypes = map[string]ident{"varchar": text, "text": text, "string": text, "integer": integer, "int": integer, "int4": integer,
	"bigint": bigint, "int8": bigint, "long": bigint, "double": double, "float8": double, "float": float, "real": float, "float4": float,
	"boolean": boolean, "bool": boolean, "date": date, "timestamp": timestamp, "datetime": timestamp, "decimal": decimal, "numeric": decimal}

func (p *parser) typeName() (kind, error) {
	t := p.peek()
	id, ok := sqlTypes[strings.ToLower(t.text)]
	if t.kind != "word" || !ok {
		return kind{}, p.unexpected()
	}
	p.at++
	if id != decimal {
		if p.peek().text == "(" {
			return kind{}, p.unexpected()
		}
		return kind{id: id}, nil
	}
	k := kind{id: decimal, p: 18, s: 3} // DuckDB's default
	if p.sign("(") {
		k.s = 0
		for i, into := range []*int{&k.p, &k.s} {
			n := p.peek()
			if _, err := fmt.Sscanf(n.text+"\n", "%d\n", into); n.kind != "number" || err != nil {
				return k, p.unexpected()
			}
			p.at++
			if i == 0 && !p.sign(",") {
				break
			}
		}
		if err := p.need(p.sign(")")); err != nil {
			return k, err
		}
	}
	if k.p < 1 || k.p > 38 || k.s < 0 || k.s > k.p {
		return k, fmt.Errorf("DECIMAL(%d,%d) is not possible", k.p, k.s)
	}
	return k, nil
}
