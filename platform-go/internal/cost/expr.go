package cost

import (
	"strconv"
	"strings"
	"time"
)

// cond is one filter. Without an op it only says that these columns are filtered.
type cond struct {
	paths  [][]string
	op     string // = in between < <= > >=
	values []string
	only   *source // the one table it limits, or nil for all
}

// exprs collects the columns and subqueries of an expression.
func (p *parser) exprs(q *query, into *[]use, i, to int, env *cte) {
	for i < to {
		t, n := p.t[i], p.at(i+1, to)
		switch {
		case t.is("("):
			if n.is("select", "with", "from") {
				q.subs = append(q.subs, sub{p.query(i+1, p.close[i], env, q), p.at(i-1, to).is("exists")})
				i = p.close[i] + 1
				continue
			}
			i++
		case t.is("*") && p.at(i-1, to).is("(") && n.is(")"):
			if !p.at(i-2, to).is("count") {
				*into = append(*into, use{star: true})
			}
			i++
		case t.is("::", ":"): // a type, or a field inside a JSON column
			_, end := p.path(i+1, to)
			i = max(end, i+1)
		case t.is("as"): // CAST(x AS type)
			_, end := p.path(i+1, to)
			i = max(end, i+1)
		case t.is("interval"):
			if i += 2; p.at(i, to).kind == word && units[p.t[i].text] {
				i++
			}
		case t.isName():
			i = p.nameInExpr(q, into, i, to)
		default:
			i++
		}
	}
}

func (p *parser) nameInExpr(q *query, into *[]use, i, to int) int {
	path, end := p.path(i, to)
	n := p.at(end, to)
	switch {
	case n.is(".") && p.at(end+1, to).is("*"):
		if !(p.at(i-1, to).is("(") && p.at(i-2, to).is("count")) {
			*into = append(*into, use{path: path, star: true})
		}
		return end + 2
	case n.is("("):
		name := path[len(path)-1]
		if aggregates[name] {
			q.blocking = true
		}
		if unitFirst[name] && p.at(end+1, to).kind == word && units[p.t[end+1].text] {
			return end + 2
		}
		return end
	case n.is("=>", ":=") || (len(path) == 1 && p.t[i].kind == word && (reserved[path[0]] || n.kind == text)):
		return end
	}
	*into = append(*into, use{path: path})
	return end
}

// conditions reads the filters that must all hold. An OR makes them one unreadable filter.
func (p *parser) conditions(from, to int) (out []cond) {
	for from < to && p.t[from].is("(") && p.close[from] == to-1 && !p.at(from+1, to).is("select", "with", "from") {
		from, to = from+1, to-1
	}
	start, between := from, false
	var parts [][2]int
	for i := from; i < to; i = p.next(i) {
		switch t := p.t[i]; {
		case t.is("or"):
			return p.unreadable(from, to)
		case t.is("between"):
			between = true
		case t.is("and") && between:
			between = false
		case t.is("and"):
			parts, start = append(parts, [2]int{start, i}), i+1
		case t.is("case"):
			for i < to && !p.t[i].is("end") {
				i = p.next(i)
			}
			if i >= to {
				return p.unreadable(from, to)
			}
		}
	}
	if len(parts) > 0 {
		for _, part := range append(parts, [2]int{start, to}) {
			out = append(out, p.conditions(part[0], part[1])...)
		}
		return out
	}
	if c, ok := p.condition(from, to); ok {
		return []cond{c}
	}
	return p.unreadable(from, to)
}

func (p *parser) unreadable(from, to int) []cond {
	var c cond
	for i := from; i < to; {
		if path, end := p.path(i, to); len(path) > 0 {
			if !p.at(end, to).is("(") {
				c.paths = append(c.paths, path)
			}
			i = end
			continue
		}
		i++
	}
	if len(c.paths) == 0 {
		return nil
	}
	return []cond{c}
}

var flipped = map[string]string{"=": "=", "<": ">", "<=": ">=", ">": "<", ">=": "<="}

// condition reads "column op value", either way round, IN lists and BETWEEN.
func (p *parser) condition(from, to int) (c cond, ok bool) {
	path, i := p.column(from, to)
	if path == nil {
		v, n, ok := p.literal(from, to)
		op := flipped[p.at(n, to).text]
		if !ok || op == "" {
			return c, false
		}
		path, end := p.column(n+1, to)
		return cond{paths: [][]string{path}, op: op, values: []string{v}}, path != nil && end == to
	}
	c.paths = [][]string{path}
	c.op = p.at(i, to).text
	switch op := p.at(i, to); {
	case op.kind == symbol && flipped[op.text] != "":
		v, n, ok := p.literal(i+1, to)
		c.values = []string{v}
		return c, ok && n == to
	case op.is("between"):
		low, n, ok1 := p.literal(i+1, to)
		if !ok1 || !p.at(n, to).is("and") {
			return c, false
		}
		high, n, ok2 := p.literal(n+1, to)
		c.values = []string{low, high}
		return c, ok2 && n == to
	case op.is("in") && p.at(i+1, to).is("(") && p.close[i+1] == to-1:
		for n := i + 2; n < to-1; n++ {
			v, end, ok := p.literal(n, to-1)
			if !ok || (end < to-1 && !p.t[end].is(",")) {
				return c, false
			}
			c.values = append(c.values, v)
			n = end
		}
		return c, len(c.values) > 0
	}
	return c, false
}

// column reads a column, also inside a cast to a date, which keeps the order of values.
func (p *parser) column(i, to int) ([]string, int) {
	path, n := p.path(i, to)
	if len(path) == 0 || (len(path) == 1 && p.t[i].kind == word && (reserved[path[0]] || path[0] == "current_date" || p.at(n, to).kind == text)) {
		if !p.at(i, to).is("cast", "try_cast") || !p.at(i+1, to).is("(") {
			return nil, i
		}
		end := p.close[i+1]
		inner, n := p.path(i+2, end)
		if len(inner) == 0 || !p.at(n, end).is("as") || !typed[p.at(n+1, end).text] {
			return nil, i
		}
		return inner, end + 1
	}
	if p.at(n, to).is("(") {
		if !typed[path[0]] && path[0] != "to_date" && path[0] != "try_to_date" {
			return nil, i
		}
		inner, end := p.path(n+1, p.close[n])
		if len(inner) == 0 || end != p.close[n] {
			return nil, i
		}
		return inner, end + 1
	}
	if p.at(n, to).is("::") && typed[p.at(n+1, to).text] {
		n += 2
	}
	return path, n
}

// literal reads a constant. Dates relative to today are worked out.
func (p *parser) literal(i, to int) (v string, end int, ok bool) {
	t, n := p.at(i, to), p.at(i+1, to)
	switch {
	case t.kind == text:
		v, i = unquote(t.text), i+1
	case t.kind == number:
		v, i = t.text, i+1
	case t.is("-") && n.kind == number:
		v, i = "-"+n.text, i+2
	case t.is("true", "false"):
		v, i = t.text, i+1
	case t.kind == word && typed[t.text] && n.kind == text:
		v, i = unquote(n.text), i+2
	case t.is("current_date", "curdate", "today"):
		if i++; p.at(i, to).is("(") {
			i = p.close[i] + 1
		}
		day, err := time.Parse(time.DateOnly, p.clock())
		if err != nil {
			return "", i, false
		}
		for p.at(i, to).is("+", "-") {
			var days int
			if days, i, ok = p.days(i, to); !ok {
				return "", i, false
			}
			day = day.AddDate(0, 0, days)
		}
		v = day.Format(time.DateOnly)
	case t.is("date", "timestamp", "to_date", "to_timestamp", "cast", "try_cast") && n.is("("):
		inner, e, good := p.literal(i+2, p.close[i+1])
		if !good || (e != p.close[i+1] && !p.at(e, to).is("as")) {
			return "", i, false
		}
		v, i = inner, p.close[i+1]+1
	default:
		return "", i, false
	}
	if p.at(i, to).is("::") {
		_, i = p.path(i+1, to)
	}
	return v, i, true
}

// days reads "- interval '7' day", "- interval 7 days" or "- 7" after today's date.
func (p *parser) days(i, to int) (days, end int, ok bool) {
	sign := 1
	if p.t[i].is("-") {
		sign = -1
	}
	i++
	unit := "day"
	if p.at(i, to).is("interval") {
		i++
	}
	v := strings.Fields(unquote(p.at(i, to).text))
	if !isValue(p.at(i, to)) || len(v) == 0 {
		return 0, i, false
	}
	i++
	if len(v) == 2 {
		unit = strings.ToLower(v[1])
	} else if p.at(i, to).kind == word && units[p.at(i, to).text] {
		unit, i = p.t[i].text, i+1
	}
	n, err := strconv.Atoi(v[0])
	size := map[string]int{"day": 1, "week": 7}[strings.TrimSuffix(unit, "s")]
	return sign * n * size, i, err == nil && size > 0
}

func unquote(s string) string {
	if at := strings.IndexAny(s, `'"`); at >= 0 && len(s) > at+1 {
		q := s[at : at+1]
		return strings.ReplaceAll(strings.TrimSuffix(s[at+1:], q), q+q, q)
	}
	return s
}
