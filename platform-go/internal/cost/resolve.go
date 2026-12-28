package cost

import (
	"maps"
	"slices"
	"strings"
)

// demand is what the rest of the query needs from one source.
type demand struct {
	all      bool // SELECT * that reaches the result
	names    map[string]bool
	filters  []filter
	filtered map[string]bool
	partial  bool // the engine may stop before the end: LIMIT or sampling
}

type filter struct {
	column string
	op     string // "" when the filter could not be read
	values []string
}

func (d *demand) add(name string) {
	if d.names == nil {
		d.names = map[string]bool{}
	}
	d.names[name] = true
}

func (d *demand) filter(f filter) {
	if d.filtered == nil {
		d.filtered = map[string]bool{}
	}
	d.filtered[f.column] = true
	d.filters = append(d.filters, f)
}

// Scan is one read of one table.
type Scan struct {
	Ref []string
	demand
}

// resolver finds the table each column belongs to and carries what the outer query needs
// down into subqueries, so "SELECT id FROM (SELECT * FROM t)" reads only id.
type resolver struct {
	columns func(ref []string) (known bool, has func(string) bool)
	each    bool // the engine runs a WITH query again for every use
	scans   []*Scan
	byPlace map[int]*Scan
}

func (r *resolver) run(q *query, want demand) {
	if len(q.branches) > 0 {
		for _, b := range q.branches {
			down := want
			down.all, down.names = true, nil // columns match by position, so count them all
			if len(q.branches[0].items) == 0 && len(b.items) == 0 {
				down = want
			}
			r.run(b, down)
		}
		return
	}
	for _, it := range q.items {
		if it.star {
			r.star(q, it, want)
		} else if !(want.all || q.distinct || it.out == "" || want.names[it.out]) {
			continue
		}
		r.uses(q, it.uses)
	}
	r.uses(q, q.uses)
	partial := want.partial || (q.limited && !q.blocking)
	for _, s := range q.sources {
		s.got.partial = s.got.partial || s.partial || (partial && !q.blocking)
		s.got.all = s.got.all || s.wide
	}
	for _, c := range q.conds {
		r.condition(q, c)
	}
	if !q.limited && !q.blocking {
		r.pushDown(q, want.filters)
	}
	for _, s := range q.subs {
		r.run(s.q, demand{all: !s.exists})
	}
	for _, s := range slices.Backward(q.sources) {
		if s.query != nil {
			d := s.got
			if len(s.columns) > 0 { // renamed by position
				d.all, d.names, d.filters = true, nil, nil
			}
			r.run(s.query, d)
		} else if s.ref != nil {
			r.scan(s)
		}
	}
}

func (r *resolver) scan(s *source) {
	if old := r.byPlace[s.at]; old != nil && !r.each {
		// The engine keeps the result of a WITH query: one read serves every use. A
		// filter of one use may or may not shrink it.
		old.all = old.all || s.got.all
		for n := range s.got.names {
			old.add(n)
		}
		old.partial = old.partial && s.got.partial
		old.filters = append(old.filters, s.got.filters...)
		for i := range old.filters {
			old.filters[i].op = ""
		}
		return
	}
	sc := &Scan{Ref: s.ref, demand: s.got}
	sc.names, sc.filtered = maps.Clone(s.got.names), maps.Clone(s.got.filtered)
	r.scans = append(r.scans, sc)
	if r.byPlace == nil {
		r.byPlace = map[int]*Scan{}
	}
	r.byPlace[s.at] = sc
}

func (r *resolver) star(q *query, it item, want demand) {
	for _, s := range q.sources {
		if it.of != "" && !s.named(it.of) {
			continue
		}
		if !want.all && !q.distinct {
			for n := range want.names {
				if !it.except[n] && r.has(s, n) != no {
					s.got.add(n)
				}
			}
			continue
		}
		if len(it.except) == 0 || !r.allBut(s, it.except) {
			s.got.all = true
		}
	}
}

// allBut handles "* EXCLUDE (a, b)". It needs the table's column list, so it reports
// whether that is known; the estimator then leaves the columns out.
func (r *resolver) allBut(s *source, except map[string]bool) bool {
	if s.ref == nil {
		return false
	}
	known, _ := r.columns(s.ref)
	if known {
		for n := range except {
			s.got.add("-" + n)
		}
	}
	return known
}

func (r *resolver) uses(q *query, uses []use) {
	for _, u := range uses {
		if u.star && len(u.path) == 0 {
			for _, s := range q.sources {
				s.got.all = true
			}
			continue
		}
		if u.star {
			if s := q.find(u.path); s != nil {
				s.got.all = true
			}
			continue
		}
		for _, h := range r.resolve(q, u.path) {
			if h.column == "" {
				h.source.got.all = true
			} else {
				h.source.got.add(h.column)
			}
		}
	}
}

type hit struct {
	source *source
	column string // "" = the whole row
	inside bool   // a field in the column, not the column itself
}

// filter leaves the operator out for a field in a column: partition values are listed under the
// column's name, so they may belong to another field.
func (h hit) filter(op string, values []string) filter {
	if h.inside {
		return filter{column: h.column}
	}
	return filter{h.column, op, values}
}

func (s *source) named(name string) bool {
	if s.alias != "" {
		return s.alias == name
	}
	return len(s.ref) > 0 && s.ref[len(s.ref)-1] == name
}

// find looks up a source by its alias, or by its table name when it has no alias.
func (q *query) find(path []string) *source {
	for ; q != nil; q = q.parent {
		for _, s := range q.sources {
			if len(path) == 1 && s.named(path[0]) || s.alias == "" && len(s.ref) >= len(path) &&
				slices.Equal(s.ref[len(s.ref)-len(path):], path) {
				return s
			}
		}
	}
	return nil
}

func (r *resolver) resolve(q *query, path []string) []hit {
	for n := min(len(path)-1, 3); n >= 1; n-- {
		if s := q.find(path[:n]); s != nil {
			return []hit{{s, path[n], len(path) > n+1}}
		}
	}
	for scope := q; scope != nil; scope = scope.parent {
		var sure, unsure []hit
		for _, s := range scope.sources {
			switch r.has(s, path[0]) {
			case yes:
				sure = append(sure, hit{s, path[0], len(path) > 1})
			case maybe:
				unsure = append(unsure, hit{s, path[0], len(path) > 1})
			}
		}
		if len(sure) > 0 {
			return sure
		}
		if len(path) == 1 {
			for _, s := range scope.sources {
				if s.named(path[0]) {
					return []hit{{source: s}} // the row itself: to_json(t)
				}
			}
		}
		if len(unsure) > 0 {
			return unsure
		}
	}
	return nil
}

type answer uint8

const (
	no answer = iota
	maybe
	yes
)

func (r *resolver) has(s *source, name string) answer {
	switch {
	case len(s.columns) > 0:
		if slices.Contains(s.columns, name) {
			return yes
		}
		return no
	case s.query != nil:
		return r.outputs(s.query, name)
	case s.ref == nil:
		return no
	}
	known, has := r.columns(s.ref)
	switch {
	case !known:
		return maybe
	case has(name):
		return yes
	}
	return no
}

func (r *resolver) outputs(q *query, name string) answer {
	for len(q.branches) > 0 {
		q = q.branches[0]
	}
	best := no
	for _, it := range q.items {
		if !it.star {
			if it.out == name {
				return yes
			}
			continue
		}
		for _, s := range q.sources {
			if it.except[name] || (it.of != "" && !s.named(it.of)) {
				continue
			}
			best = max(best, r.has(s, name))
		}
	}
	return best
}

func (r *resolver) condition(q *query, c cond) {
	for _, path := range c.paths {
		for _, h := range r.resolve(q, path) {
			if h.column != "" && (c.only == nil || c.only == h.source) && slices.Contains(q.sources, h.source) {
				h.source.got.filter(h.filter(c.op, c.values))
			}
		}
	}
}

// pushDown applies an outer filter to the tables below, as every engine here does.
func (r *resolver) pushDown(q *query, filters []filter) {
	for _, f := range filters {
		for _, it := range q.items {
			switch {
			case it.star && !it.except[f.column]:
				for _, s := range q.sources {
					if (it.of == "" || s.named(it.of)) && r.has(s, f.column) != no {
						s.got.filter(f)
					}
				}
			case !it.star && it.out == f.column && it.plain != nil:
				for _, h := range r.resolve(q, it.plain) {
					if h.column != "" && slices.Contains(q.sources, h.source) {
						h.source.got.filter(h.filter(f.op, f.values))
					}
				}
			}
		}
	}
}

// analysis is what we understood of one statement.
type analysis struct {
	Scans []*Scan
	Joins int
	Notes []string // why the result is a guess
	None  string   // set when the statement reads no table data
}

var readsNothing = wordSet(`show describe desc use set reset begin start commit rollback explain grant revoke
	comment`)

// analyze reads one statement. An error means that it could not be understood at all.
func analyze(tokens []token, closed bool, each bool, today func() string,
	columns func([]string) (bool, func(string) bool)) (*analysis, error) {
	for len(tokens) > 0 && tokens[len(tokens)-1].is(";") {
		tokens = tokens[:len(tokens)-1]
	}
	p := &parser{t: tokens, left: maxQueries, seen: map[string]bool{}, clock: today}
	if !closed {
		p.fail("a quote or comment is not closed")
	} else if err := p.brackets(); err != nil {
		p.failed = err
	}
	if len(tokens) == 0 {
		p.fail("the query is empty")
	}
	if p.failed != nil {
		return nil, p.failed
	}
	for i := range tokens {
		if tokens[i].is(";") {
			p.fail("only one statement can be estimated at a time")
			return nil, p.failed
		}
	}
	from, none := p.statement()
	if p.failed != nil || none != "" {
		return &analysis{None: none}, p.failed
	}
	q := p.query(from, len(tokens), nil, nil)
	if p.failed != nil {
		return nil, p.failed
	}
	r := &resolver{columns: columns, each: each}
	r.run(q, demand{all: true})
	return &analysis{Scans: r.scans, Joins: p.joins, Notes: p.notes}, nil
}

// statement finds where the reading part of a statement starts.
func (p *parser) statement() (from int, none string) {
	first, end := p.t[0], len(p.t)
	switch {
	case first.is("select", "with", "from", "values", "table", "("):
		return 0, ""
	case first.is("explain") && (p.at(1, end).is("analyze") || p.at(1, end).is("(") && p.at(2, end).is("analyze")):
		for i := 1; i < end; i = p.next(i) {
			if p.t[i].is("select", "with", "from") {
				return i, ""
			}
		}
	case first.kind == word && readsNothing[first.text]:
		return 0, strings.ToUpper(first.text) + " reads no table data"
	case first.is("insert", "create", "replace"):
		for i := 1; i < end; i = p.next(i) {
			t := p.t[i]
			if t.is("select", "from") || t.is("with") && p.at(i+1, end).isName() && p.at(i+2, end).is("as", "(") {
				if first.is("create") && p.creates("view") {
					return 0, "creating a view reads no table data"
				}
				return i, ""
			}
			if t.is("(") && p.at(i+1, end).is("select", "with") {
				return i, ""
			}
			if t.is("values") {
				return 0, "the values are in the statement itself"
			}
		}
		if first.is("create", "replace") {
			return 0, "this statement reads no table data"
		}
	}
	p.fail("only queries can be estimated, not " + strings.ToUpper(first.text))
	return 0, ""
}

func (p *parser) creates(what string) bool {
	for i := 1; i < min(len(p.t), 6); i++ {
		if p.t[i].is("as") {
			return false
		}
		if p.t[i].is(what) {
			return !p.at(i-1, len(p.t)).is("materialized")
		}
	}
	return false
}
