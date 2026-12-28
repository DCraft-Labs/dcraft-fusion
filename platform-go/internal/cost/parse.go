package cost

import (
	"errors"
	"fmt"
	"strings"
)

// We read only what an estimate needs: tables, columns, stars, filters and joins. A full
// grammar is not used on purpose. No maintained Go parser covers Trino, Snowflake and
// Databricks together (see cost.go), and one that rejects a query tells us nothing about
// it. Names are checked against the columns we know, so a word we misread changes nothing.

const (
	maxDepth   = 200 // nested brackets
	maxQueries = 500 // subqueries, counting every use of a WITH query
)

type query struct {
	parent   *query
	branches []*query // UNION and the like; the other fields are then empty
	sources  []*source
	items    []item
	uses     []use // columns named outside the select list
	conds    []cond
	subs     []sub
	distinct bool
	limited  bool
	blocking bool // must read all its input before the first row: ORDER BY, GROUP BY, aggregates
}

type sub struct {
	q      *query
	exists bool // EXISTS (...) needs no columns
}

type item struct {
	out    string   // name of the output column, "" when it has none
	plain  []string // set when the item is just a column
	star   bool
	of     string // t.*
	except map[string]bool
	uses   []use
}

// use is a column mentioned somewhere, or a whole row (count_if(*), to_json(t.*)).
type use struct {
	path []string
	star bool
}

type source struct {
	alias   string
	ref     []string // table name parts, lower case
	at      int      // where the name stands in the text
	query   *query   // a subquery or WITH query
	columns []string // names given by the alias: t(a, b)
	wide    bool     // PIVOT and the like: every column is needed
	partial bool     // sampled: less than the table is read
	got     demand
}

type cte struct {
	name     string
	from, to int
	columns  []string
	self     bool // recursive
	outer    *cte
}

type parser struct {
	sql    string
	t      []token
	close  []int // index of the closing bracket of an opening one
	left   int
	notes  []string // things that make the result a guess
	seen   map[string]bool
	joins  int
	clock  func() string // today, for current_date
	failed error
}

func (p *parser) note(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	if !p.seen[s] {
		p.seen[s] = true
		p.notes = append(p.notes, s)
	}
}

func (p *parser) fail(msg string) {
	if p.failed == nil {
		p.failed = errors.New(msg)
	}
}

func (p *parser) brackets() error {
	p.close = make([]int, len(p.t))
	pairs := map[string]string{")": "(", "]": "[", "}": "{"}
	var open []int
	for i, t := range p.t {
		if t.kind != symbol {
			continue
		}
		switch t.text {
		case "(", "[", "{":
			if open = append(open, i); len(open) > maxDepth {
				return errors.New("the query is nested too deeply")
			}
		case ")", "]", "}":
			if len(open) == 0 || p.t[open[len(open)-1]].text != pairs[t.text] {
				return errors.New("brackets do not match")
			}
			p.close[open[len(open)-1]] = i
			open = open[:len(open)-1]
		}
	}
	if len(open) > 0 {
		return errors.New("a bracket is not closed")
	}
	return nil
}

// at returns the token at i, or an empty one past the end.
func (p *parser) at(i, end int) token {
	if i < 0 || i >= end || i >= len(p.t) {
		return token{kind: symbol}
	}
	return p.t[i]
}

// next steps over one token, or over a whole bracketed part.
func (p *parser) next(i int) int {
	if p.t[i].kind == symbol && p.close[i] > 0 {
		return p.close[i] + 1
	}
	return i + 1
}

func (p *parser) names(from, to int) (out []string) {
	for i := from; i < to; i++ {
		if p.t[i].isName() && (i == from || p.t[i-1].is(",")) && !p.at(i+1, to).is(".") {
			out = append(out, strings.ToLower(p.t[i].text))
		}
	}
	return out
}

func (p *parser) query(from, to int, env *cte, parent *query) *query {
	q := &query{parent: parent}
	if p.left--; p.left < 0 {
		p.fail("the query has too many subqueries")
		return q
	}
	for from < to && p.t[from].is("(") && p.close[from] == to-1 {
		from, to = from+1, to-1
	}
	if from < to && p.t[from].is("with") {
		if from, env = p.with(from+1, to, env); p.failed != nil {
			return q
		}
	}
	if parts := p.setParts(from, to); len(parts) > 1 {
		for _, r := range parts {
			q.branches = append(q.branches, p.query(r[0], r[1], env, parent))
		}
		return q
	}
	if from < to && p.t[from].is("(") { // (select ...) limit 10
		inner := p.query(from+1, p.close[from], env, q)
		q.sources = []*source{{query: inner, at: from}}
		q.items = []item{{star: true}}
		q.limited = p.at(p.close[from]+1, to).is("limit", "fetch")
		return q
	}
	p.selectQuery(q, from, to, env)
	return q
}

func (p *parser) with(i, to int, env *cte) (int, *cte) {
	recursive := p.at(i, to).is("recursive")
	if recursive {
		i++
	}
	for {
		name := p.at(i, to)
		c := &cte{name: strings.ToLower(name.text), self: recursive, outer: env}
		i++
		if p.at(i, to).is("(") {
			c.columns = p.names(i+1, p.close[i])
			i = p.close[i] + 1
		}
		if !name.isName() || !p.at(i, to).is("as") {
			p.fail("the WITH part could not be read")
			return i, env
		}
		for i++; p.at(i, to).is("not", "materialized"); i++ {
		}
		if !p.at(i, to).is("(") {
			p.fail("the WITH part could not be read")
			return i, env
		}
		c.from, c.to = i+1, p.close[i]
		env = c
		i = p.close[i] + 1
		if !p.at(i, to).is(",") {
			return i, env
		}
		i++
	}
}

func (p *parser) setParts(from, to int) (parts [][2]int) {
	start := from
	for i := from; i < to; i = p.next(i) {
		if !p.t[i].is("union", "intersect", "except", "minus") || p.at(i-1, to).is("*", ".") || i == from {
			continue
		}
		n := i + 1
		for p.at(n, to).is("all", "distinct", "by", "name") {
			n++
		}
		if !p.at(n, to).is("select", "(", "values", "with", "from", "table") {
			continue
		}
		parts = append(parts, [2]int{start, i})
		start = n
		i = n - 1
	}
	return append(parts, [2]int{start, to})
}

type clause struct {
	word     string
	from, to int
}

// clauses cuts a SELECT at its main keywords.
func (p *parser) clauses(from, to int) (out []clause) {
	for i := from; i < to; i = p.next(i) {
		t := p.t[i]
		if t.kind != word || p.at(i-1, to).is(".") && i > from {
			continue
		}
		n := p.at(i+1, to)
		skip := 1
		switch t.text {
		case "select", "where", "having", "qualify", "limit":
		case "from":
			if i > from && p.t[i-1].is("distinct") && i > from+1 && p.t[i-2].is("is", "not") {
				continue
			}
		case "group", "order", "cluster", "distribute", "sort":
			if !n.is("by") {
				continue
			}
			skip = 2
		case "fetch":
			if !n.is("first", "next") {
				continue
			}
		case "offset":
			if !isValue(n) {
				continue
			}
		case "window":
			if !n.isName() || !p.at(i+2, to).is("as") {
				continue
			}
		default:
			continue
		}
		if len(out) > 0 {
			out[len(out)-1].to = i
		}
		out = append(out, clause{t.text, i + skip, to})
		i += skip - 1
	}
	return out
}

func (p *parser) selectQuery(q *query, from, to int, env *cte) {
	first := p.at(from, to)
	switch {
	case first.is("values"):
		p.exprs(q, &q.uses, from+1, to, env)
		return
	case first.is("table") && p.at(from+1, to).isName():
		q.items = []item{{star: true}}
		p.sources(q, from+1, to, env)
		return
	case !first.is("select", "from"):
		p.fail("this part of the query could not be read: " + first.text)
		return
	}
	q.items = []item{{star: true}} // "FROM t" alone reads every column
	for _, c := range p.clauses(from, to) {
		switch c.word {
		case "select":
			q.items = nil
			p.selectList(q, c.from, c.to, env)
		case "from":
			p.sources(q, c.from, c.to, env)
		case "where":
			p.exprs(q, &q.uses, c.from, c.to, env)
			q.conds = append(q.conds, p.conditions(c.from, c.to)...)
		case "limit", "fetch":
			q.limited = !p.at(c.from, to).is("all")
		case "group", "order", "distribute", "cluster", "sort", "having", "qualify", "window":
			q.blocking = true
			if !p.at(c.from, to).is("all") {
				p.exprs(q, &q.uses, c.from, c.to, env)
			}
		}
	}
	q.blocking = q.blocking || q.distinct
}

func (p *parser) selectList(q *query, i, to int, env *cte) {
	switch {
	case p.at(i, to).is("distinct"):
		q.distinct = true
		if i++; p.at(i, to).is("on") {
			p.exprs(q, &q.uses, i+1, p.next(i+1), env)
			i = p.next(i + 1)
		}
	case p.at(i, to).is("all"):
		i++
	case p.at(i, to).is("top") && p.at(i+1, to).kind == number:
		q.limited = true
		i += 2
	}
	for start := i; start < to; {
		end := start
		for end < to && !p.t[end].is(",") {
			end = p.next(end)
		}
		if start < end {
			q.items = append(q.items, p.item(q, start, end, env))
		}
		start = end + 1
	}
}

func (p *parser) item(q *query, from, to int, env *cte) (it item) {
	path, n := p.path(from, to)
	if p.t[from].is("*") || (len(path) > 0 && p.at(n, to).is(".") && p.at(n+1, to).is("*")) {
		it.star = true
		if len(path) > 0 {
			it.of, n = path[len(path)-1], n+1
		} else {
			n = from
		}
		for i := n + 1; i < to; i = p.next(i) {
			switch {
			case p.t[i].is("exclude", "except") && p.at(i+1, to).is("("):
				it.except = map[string]bool{}
				for _, name := range p.names(i+2, p.close[i+1]) {
					it.except[name] = true
				}
			case p.t[i].is("exclude") && p.at(i+1, to).isName():
				it.except = map[string]bool{strings.ToLower(p.t[i+1].text): true}
			case p.t[i].is("replace") && p.at(i+1, to).is("("):
				p.exprs(q, &it.uses, i+2, p.close[i+1], env)
			}
		}
		return it
	}
	last := p.t[to-1]
	named := to-from > 1 && last.isName()
	body := to
	switch {
	case named && p.t[to-2].is("as"):
		it.out, body = strings.ToLower(last.text), to-2
	case named && last.kind == quoted, named && !reserved[last.text] && (isValue(p.t[to-2]) || p.t[to-2].is(")", "]", "end") ||
		p.t[to-2].isName() && !reserved[p.t[to-2].text]):
		it.out, body = strings.ToLower(last.text), to-1
	}
	if len(path) > 0 && n == body {
		it.plain = path
		if it.out == "" {
			it.out = path[len(path)-1]
		}
	}
	p.exprs(q, &it.uses, from, body, env)
	return it
}

// path reads a dotted name such as a.b.c.
func (p *parser) path(i, to int) (parts []string, end int) {
	if !p.at(i, to).isName() {
		return nil, i
	}
	parts = []string{strings.ToLower(p.t[i].text)}
	for i++; p.at(i, to).is(".") && p.at(i+1, to).isName(); i += 2 {
		parts = append(parts, strings.ToLower(p.t[i+1].text))
	}
	return parts, i
}
