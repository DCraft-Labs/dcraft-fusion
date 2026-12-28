package cost

import "strings"

var joinWords = wordSet("natural left right full inner outer cross semi anti asof positional global any")

// harmless table functions work on values in the query, not on stored data.
var harmless = wordSet(`unnest flatten explode explode_outer posexplode posexplode_outer inline inline_outer
	stack json_tuple generate_series generate_subscripts range sequence generator split_to_table
	json_table json_each json_tree variant_explode values`)

func wordSet(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

func (p *parser) sources(q *query, i, to int, env *cte) {
	join, pending := "", ""
	for i < to && p.failed == nil {
		i = p.source(q, i, to, env)
		for i < to {
			t := p.t[i]
			if t.is(",", "join", "apply") {
				p.joins++
				join, pending = pending, ""
				i++
				break
			}
			switch {
			case t.is("lateral") && p.at(i+1, to).is("view"):
				i = p.lateralView(q, i+2, to, env)
			case t.is("on"):
				end := p.conditionEnd(i+1, to)
				p.exprs(q, &q.uses, i+1, end, env)
				p.joinConditions(q, join, i+1, end)
				i = end
			case t.is("using", "match_condition") && p.at(i+1, to).is("("):
				p.exprs(q, &q.uses, i+2, p.close[i+1], env)
				i = p.close[i+1] + 1
			case t.is("using") && p.at(i+1, to).is("sample"):
				for _, s := range q.sources {
					s.partial = true
				}
				i = to
			case t.kind == word && joinWords[t.text]:
				if !t.is("outer", "semi") {
					pending = t.text
				}
				i++
			default:
				p.note("part of the FROM clause could not be read near %q", t.text)
				i = p.next(i)
			}
		}
	}
}

// joinConditions keeps the filters in an ON clause that limit what is read. In a left join
// they limit only the right-hand table; in a full join, neither.
func (p *parser) joinConditions(q *query, join string, from, to int) {
	if len(q.sources) == 0 || join == "full" || join == "right" {
		return
	}
	for _, c := range p.conditions(from, to) {
		if join == "left" || join == "anti" || join == "asof" {
			c.only = q.sources[len(q.sources)-1]
		}
		q.conds = append(q.conds, c)
	}
}

func (p *parser) conditionEnd(i, to int) int {
	for ; i < to; i = p.next(i) {
		t := p.t[i]
		if t.is(",", "join", "lateral") || (t.kind == word && joinWords[t.text] && !p.at(i+1, to).is("(", ".")) &&
			!p.at(i-1, to).is(".") && !p.at(i-1, to).is("=") {
			break
		}
	}
	return i
}

// lateralView is Databricks: LATERAL VIEW [OUTER] explode(x) t AS a, b
func (p *parser) lateralView(q *query, i, to int, env *cte) int {
	for i < to && !p.t[i].is("(") {
		i++
	}
	if i >= to {
		return to
	}
	p.exprs(q, &q.uses, i, p.close[i]+1, env)
	i = p.close[i] + 1
	for i < to && !p.t[i].is("lateral", "join", ",") && !(p.t[i].kind == word && joinWords[p.t[i].text]) {
		if p.t[i].is("as") {
			for i++; p.at(i, to).isName() && p.at(i+1, to).is(","); i += 2 {
			}
		}
		i++
	}
	return i
}

func (p *parser) source(q *query, i, to int, env *cte) int {
	if p.at(i, to).is("lateral", "only") {
		i++
	}
	t := p.at(i, to)
	s := &source{at: i}
	switch {
	case t.is("("):
		end := p.close[i]
		if !p.holdsQuery(i+1, end) {
			p.sources(q, i+1, end, env) // brackets around a join
			i, _ = p.alias(&source{}, end+1, to)
			return i
		}
		s.query = p.query(i+1, end, env, q)
		i = end + 1
	case t.kind == text:
		p.note("a file is read directly; its size is not known")
		i++
	case t.isName():
		path, n := p.path(i, to)
		if p.at(n, to).is("(") {
			p.exprs(q, &q.uses, n, p.close[n]+1, env)
			name := path[len(path)-1]
			if name == "table" || name == "lateral" {
				inner, _ := p.path(n+1, p.close[n])
				if len(inner) > 0 {
					name = inner[len(inner)-1]
				}
			}
			if !harmless[name] {
				p.note("it is not known what the table function %q reads", name)
			}
			i = p.close[n] + 1
			break
		}
		if c := env.find(path); c != nil {
			s.query = p.cteQuery(c, q)
			s.columns, s.alias = c.columns, path[0]
		} else {
			s.ref = path
		}
		i = n
	default:
		p.note("a source in the FROM clause could not be read near %q", t.text)
		return p.skipSource(i, to)
	}
	q.sources = append(q.sources, s)
	i = p.modifiers(q, s, i, to, env)
	i, named := p.alias(s, i, to)
	if named {
		i = p.modifiers(q, s, i, to, env)
		if s.wide {
			i, _ = p.alias(s, i, to)
		}
	}
	return i
}

func (p *parser) skipSource(i, to int) int {
	for i < to && !p.t[i].is(",", "join", "on") && !(p.t[i].kind == word && joinWords[p.t[i].text]) {
		i = p.next(i)
	}
	return i
}

func (c *cte) find(path []string) *cte {
	if len(path) != 1 {
		return nil
	}
	for ; c != nil; c = c.outer {
		if c.name == path[0] {
			return c
		}
	}
	return nil
}

func (p *parser) cteQuery(c *cte, parent *query) *query {
	if c.from < 0 { // a recursive query naming itself
		p.note("a recursive query runs an unknown number of times")
		return &query{parent: parent}
	}
	env := c.outer
	if c.self {
		env = &cte{name: c.name, from: -1, outer: c.outer}
	}
	return p.query(c.from, c.to, env, nil)
}

// holdsQuery tells "(select ...)" from brackets around a join.
func (p *parser) holdsQuery(i, to int) bool {
	if p.at(i, to).is("select", "with", "values", "from", "table") {
		return true
	}
	if !p.at(i, to).is("(") {
		return false
	}
	after := p.close[i] + 1
	return p.holdsQuery(i+1, p.close[i]) &&
		(after == to || p.t[after].is("union", "intersect", "except", "minus", "limit", "order"))
}

func (p *parser) alias(s *source, i, to int) (int, bool) {
	t := p.at(i, to)
	if t.is("as") {
		i++
		t = p.at(i, to)
	} else if t.kind == word && (joinWords[t.text] || reserved[t.text]) {
		return i, false
	}
	if !t.isName() {
		return i, false
	}
	s.alias = strings.ToLower(t.text)
	if i++; p.at(i, to).is("(") {
		s.columns = p.names(i+1, p.close[i])
		i = p.close[i] + 1
	}
	return i, true
}

// modifiers reads what may follow a table name: time travel, sampling, pivots.
func (p *parser) modifiers(q *query, s *source, i, to int, env *cte) int {
	for i < to {
		t, n := p.t[i], p.at(i+1, to)
		switch {
		case t.is("for") && n.is("timestamp", "version", "system_time", "system_version"):
			i = p.value(i+4, to)
		case t.is("timestamp", "version") && n.is("as"):
			i = p.value(i+3, to)
		case t.is("at", "before", "changes") && n.is("("):
			i = p.close[i+1] + 1
		case t.is("with") && n.is("ordinality", "offset"):
			i += 2
		case t.is("tablesample", "sample"):
			s.partial = true
			for i++; i < to && !p.t[i].is("("); i++ {
			}
			i = min(to, i)
			if i < to {
				i = p.close[i] + 1
			}
		case t.is("pivot", "unpivot", "match_recognize") && (n.is("(") || n.is("include", "exclude")):
			s.wide = true
			for !p.t[i].is("(") {
				if i++; i >= to {
					return to
				}
			}
			p.exprs(q, &q.uses, i, p.close[i]+1, env)
			i = p.close[i] + 1
		default:
			return i
		}
	}
	return i
}

// value steps over one value, with a following + or - part.
func (p *parser) value(i, to int) int {
	for i < to {
		if p.t[i].kind == word && (p.at(i+1, to).kind == text || p.at(i+1, to).is("(")) {
			i++
		}
		if i = p.next(i); i < to && p.t[i].kind == word && p.at(i-1, to).kind == text && units[p.t[i].text] {
			i++
		}
		if !p.at(i, to).is("+", "-") {
			break
		}
		i++
	}
	return min(i, to)
}
