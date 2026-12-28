package outside

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"dcraft/platform/internal/erase"
	"dcraft/platform/internal/worker"
)

type sqlSystem struct {
	db     *sql.DB
	tunnel io.Closer
	place  *place
	d      *dialect
	clean  func(error) error
}

func (s *sqlSystem) Close() error { return errors.Join(s.db.Close(), s.tunnel.Close()) }

// table is one that the place names.
type table struct {
	schema, name, column, typ string // column is empty when its rows are found by a foreign key
}

func (t *table) String() string { return t.schema + "." + t.name }

// key is a foreign key from child to a table whose rows go.
type key struct {
	name, schema, table string
	child, parent       []string
	action              string // cascade, clear or none
}

func (k *key) String() string { return k.schema + "." + k.table }

// step is a set of rows: those of the person in a table, or those that point to the rows of step up.
type step struct {
	table  *table
	schema string
	name   string
	up     *step
	by     *key
	part   part
	own    bool // we delete these. Otherwise the database does, or they only lose their reference
}

func (s *step) String() string { return s.schema + "." + s.name }

const (
	deepest = 12
)

func (s *sqlSystem) begin(ctx context.Context) (*sql.Tx, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("sign in to the database: %w", s.explain(err))
	}
	for _, q := range s.d.prepare {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf("prepare the session: %w", s.explain(err))
		}
	}
	return tx, nil
}

// strings reads one column of text, or several joined into one row each.
func rows(ctx context.Context, tx *sql.Tx, q string, columns int, args ...any) ([][]string, error) {
	found, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer found.Close()
	var out [][]string
	for found.Next() {
		row, at := make([]string, columns), make([]any, columns)
		for i := range row {
			at[i] = &row[i]
		}
		if err := found.Scan(at...); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, found.Err()
}

// tables looks up what the place names, and refuses what this account could not do completely.
func (s *sqlSystem) tables(ctx context.Context, tx *sql.Tx) (out []*table, notes []string, err error) {
	for _, i := range s.place.Items {
		t := &table{schema: i.Schema, name: i.Name}
		if t.schema == "" {
			at, err := rows(ctx, tx, "SELECT "+s.d.schema+map[bool]string{true: " FROM DUAL"}[s.place.Kind == "oracle"], 1)
			if err != nil || len(at) != 1 {
				return nil, nil, fmt.Errorf("find the schema: %w", s.explain(err))
			}
			t.schema = at[0][0]
		}
		columns, err := rows(ctx, tx, s.d.columns, 2, t.schema, t.name)
		if err != nil {
			return nil, nil, fmt.Errorf("read the columns of %s: %w", t, s.explain(err))
		}
		if len(columns) == 0 {
			return nil, nil, worker.Permanent(fmt.Errorf("the table %s does not exist, or this account may not read it", t))
		}
		if i.Column != "" {
			at := slices.IndexFunc(columns, func(c []string) bool { return c[0] == i.Column })
			if at < 0 {
				at = slices.IndexFunc(columns, func(c []string) bool { return strings.EqualFold(c[0], i.Column) })
			}
			if at < 0 {
				return nil, nil, worker.Permanent(fmt.Errorf("the table %s has no column %s", t, i.Column))
			}
			t.column, t.typ = columns[at][0], strings.ToLower(columns[at][1])
			if kindOf(t.typ) == "" {
				return nil, nil, worker.Permanent(fmt.Errorf("a person cannot be found by the column %s of %s, because it has the type %s", t.column, t, t.typ))
			}
		}
		if s.d.rights != "" && !s.place.ReadOnly {
			ok, err := rows(ctx, tx, s.d.rights, 1, t.schema, t.name)
			if err != nil {
				return nil, nil, fmt.Errorf("read the rights of this account: %w", s.explain(err))
			}
			if len(ok) == 0 {
				return nil, nil, worker.Permanent(fmt.Errorf("this account may not do everything that is needed on %s. %s", t, needed[s.place.Kind]))
			}
		}
		for _, w := range s.d.warn {
			said, err := rows(ctx, tx, w.query, 1, t.schema, t.name)
			if err != nil && w.needs != "" {
				return nil, nil, fmt.Errorf("%s: %s: %w", t, w.needs, s.explain(err))
			}
			if err != nil {
				if s.place.Kind == "postgres" || ctx.Err() != nil { // the transaction is broken
					return nil, nil, s.explain(err)
				}
				continue
			}
			for _, one := range said {
				text := strings.NewReplacer("%[1]s", t.String(), "%[2]s", one[0]).Replace(w.text)
				if w.stop {
					return nil, nil, worker.Permanent(errors.New(text))
				}
				notes = append(notes, text)
			}
		}
		if slices.ContainsFunc(out, func(o *table) bool { return o.schema == t.schema && o.name == t.name }) {
			return nil, nil, worker.Permanent(fmt.Errorf("the table %s is named twice", t))
		}
		out = append(out, t)
	}
	return out, notes, nil
}

var needed = map[string]string{
	"postgres":  "It needs SELECT and DELETE on the table",
	"mysql":     "It needs SELECT on the whole database, granted to it directly and not through a role, because MySQL otherwise hides which other tables point to this one, and DELETE on the table",
	"sqlserver": "It needs SELECT and DELETE on the table, and VIEW DEFINITION on the database, because SQL Server otherwise hides which other tables point to this one",
}

func (s *sqlSystem) keys(ctx context.Context, tx *sql.Tx, schema, name string, known map[string][]*key) ([]*key, error) {
	at := schema + "\x00" + name
	if found, ok := known[at]; ok {
		return found, nil
	}
	list, err := rows(ctx, tx, s.d.refs, 6, schema, name)
	if err != nil {
		if s.place.Kind == "oracle" {
			return nil, worker.Permanent(fmt.Errorf("this account cannot see which tables point to %s.%s. Grant it SELECT on SYS.DBA_CONSTRAINTS and SYS.DBA_CONS_COLUMNS: %w", schema, name, s.explain(err)))
		}
		return nil, fmt.Errorf("read the foreign keys: %w", s.explain(err))
	}
	var out []*key
	for _, r := range list {
		var k *key
		if n := len(out); n > 0 && out[n-1].name == r[0] && out[n-1].schema == r[1] && out[n-1].table == r[2] {
			k = out[n-1]
		} else {
			k = &key{name: r[0], schema: r[1], table: r[2], action: "none"}
			switch strings.ToUpper(strings.ReplaceAll(r[5], "_", " ")) {
			case "C", "CASCADE":
				k.action = "cascade"
			case "N", "D", "SET NULL", "SET DEFAULT":
				k.action = "clear"
			}
			out = append(out, k)
		}
		k.child, k.parent = append(k.child, r[3]), append(k.parent, r[4])
	}
	known[at] = out
	return out, nil
}

// where names the rows of a step as a condition on the alias x0. args are added for the person's values.
func (s *sqlSystem) where(st *step, who erase.Person, args *[]any) string {
	at, close, b := "x0", "", &strings.Builder{}
	for n := 1; st.up != nil; n++ {
		up := fmt.Sprintf("x%d", n)
		fmt.Fprintf(b, "EXISTS (SELECT 1 FROM %s %s WHERE %s AND ", s.name(st.up.schema, st.up.name), up, s.on(st.by, at, up))
		at, st, close = up, st.up, close+")"
	}
	return b.String() + s.person(st.table, at, who, args) + close
}

func (s *sqlSystem) on(k *key, child, parent string) string {
	var all []string
	for i := range k.child {
		all = append(all, fmt.Sprintf("%s.%s = %s.%s", parent, s.d.quote(k.parent[i]), child, s.d.quote(k.child[i])))
	}
	return strings.Join(all, " AND ")
}

func (s *sqlSystem) name(schema, name string) string {
	return s.d.quote(schema) + "." + s.d.quote(name)
}

func (s *sqlSystem) count(ctx context.Context, tx *sql.Tx, st *step, who erase.Person) (n int64, err error) {
	var args []any
	q := fmt.Sprintf("SELECT COUNT(*) FROM %s x0 WHERE %s", s.name(st.schema, st.name), s.where(st, who, &args))
	if st.up != nil && st.table != nil && st.table.column != "" { // its own rows are a step of their own
		q += fmt.Sprintf(" AND NOT (x0.%s IS NOT NULL AND %s)", s.d.quote(st.table.column), s.person(st.table, "x0", who, &args))
	}
	if err = tx.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("count the rows in %s: %w", st, s.explain(err))
	}
	return n, nil
}

// plan counts the person's rows in every table, and everything that hangs on them. The steps are in the order in
// which their rows can be deleted.
func (s *sqlSystem) plan(ctx context.Context, tx *sql.Tx, who erase.Person) (steps []*step, r *report, err error) {
	named, notes, err := s.tables(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	r = &report{Notes: notes}
	known, reached := map[string][]*key{}, map[*table]bool{}
	var stuck []string
	var follow func(st *step, depth int) error
	follow = func(st *step, depth int) error {
		found, err := s.keys(ctx, tx, st.schema, st.name, known)
		if err != nil {
			return err
		}
		for _, k := range found {
			next := &step{schema: k.schema, name: k.table, up: st, by: k}
			if i := slices.IndexFunc(named, func(t *table) bool { return t.schema == k.schema && t.name == k.table }); i >= 0 {
				next.table = named[i]
				next.own = next.table.column == ""
				reached[next.table] = true
			}
			if st.part.Rows == 0 {
				continue // nothing can point to no rows
			}
			n, err := s.count(ctx, tx, next, who)
			if err != nil {
				return err
			}
			if n == 0 {
				continue
			}
			next.part = part{Name: next.String(), Rows: n, How: fmt.Sprintf("points to %s (foreign key %s)", st, k.name)}
			switch {
			case next.own:
				next.part.Effect = "delete"
			case k.action == "cascade":
				next.part.Effect = "cascade"
			case k.action == "clear":
				next.part.Effect = "clear"
			default:
				next.part.Effect = "none"
				next.part.Stuck = fmt.Sprintf("%d row(s) of %s point to rows that would be deleted, and the foreign key %s forbids that. Add this table to the place, or remove the rows first", n, next, k.name)
				stuck = append(stuck, next.part.Stuck)
			}
			if next.part.Effect == "delete" || next.part.Effect == "cascade" {
				if depth >= deepest {
					stuck = append(stuck, fmt.Sprintf("More than %d tables point to each other below %s", deepest, next))
					continue
				}
				if err := follow(next, depth+1); err != nil {
					return err
				}
			}
			steps = append(steps, next)
		}
		return nil
	}
	for _, t := range s.sorted(ctx, tx, named, known, &err) {
		st := &step{table: t, schema: t.schema, name: t.name, own: true, part: part{Name: t.String(), How: "by the column " + t.column, Effect: "delete"}}
		if st.part.Rows, err = s.count(ctx, tx, st, who); err != nil {
			return nil, nil, err
		}
		if err := follow(st, 1); err != nil {
			return nil, nil, err
		}
		steps = append(steps, st)
	}
	if err != nil {
		return nil, nil, err
	}
	for _, t := range named {
		if t.column == "" && !reached[t] {
			return nil, nil, worker.Permanent(fmt.Errorf("no foreign key of %s points to another table of this place. Name the column that says who a row is about", t))
		}
	}
	for _, st := range steps {
		r.add(st.part)
	}
	r.Blocked = strings.Join(stuck, " ")
	return steps, r, nil
}

// sorted gives the tables with a person column, those that point to another one first.
func (s *sqlSystem) sorted(ctx context.Context, tx *sql.Tx, named []*table, known map[string][]*key, failed *error) (out []*table) {
	seen := map[*table]bool{}
	var visit func(t *table)
	visit = func(t *table) {
		if seen[t] || *failed != nil {
			return
		}
		seen[t] = true
		found, err := s.keys(ctx, tx, t.schema, t.name, known)
		if err != nil {
			*failed = err
			return
		}
		for _, k := range found {
			if i := slices.IndexFunc(named, func(o *table) bool { return o.schema == k.schema && o.name == k.table }); i >= 0 {
				visit(named[i])
			}
		}
		if t.column != "" {
			out = append(out, t)
		}
	}
	for _, t := range named {
		visit(t)
	}
	return out
}

func (s *sqlSystem) delete(ctx context.Context, tx *sql.Tx, st *step, who erase.Person) (int64, error) {
	var args []any
	at := s.name(st.schema, st.name)
	q := "DELETE FROM " + at + " x0 WHERE "
	if s.d.from {
		q = "DELETE x0 FROM " + at + " x0 WHERE "
	}
	if s.d.join {
		q = "DELETE x0 FROM " + at + " AS x0"
		child := st
		for n := 1; child.up != nil; n++ {
			q += fmt.Sprintf(" JOIN %s AS x%d ON %s", s.name(child.up.schema, child.up.name), n, s.on(child.by, fmt.Sprintf("x%d", n-1), fmt.Sprintf("x%d", n)))
			child = child.up
			if child.up == nil {
				q += " WHERE " + s.person(child.table, fmt.Sprintf("x%d", n), who, &args)
			}
		}
		if st.up == nil {
			q += " WHERE " + s.person(st.table, "x0", who, &args)
		}
	} else {
		q += s.where(st, who, &args)
	}
	done, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, fmt.Errorf("delete from %s: %w", st, s.explain(err))
	}
	n, err := done.RowsAffected()
	return n, err
}

func (s *sqlSystem) Check(ctx context.Context) (*report, error) {
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	named, notes, err := s.tables(ctx, tx)
	if err != nil {
		return nil, err
	}
	r, known := &report{Parts: []part{}, Notes: notes}, map[string][]*key{}
	reached := map[string]bool{}
	for _, t := range named {
		found, err := s.keys(ctx, tx, t.schema, t.name, known)
		if err != nil {
			return nil, err
		}
		for _, k := range found {
			reached[k.String()] = reached[k.String()] || k.String() != t.String()
			if !slices.ContainsFunc(named, func(o *table) bool { return o.String() == k.String() }) {
				r.Notes = append(r.Notes, fmt.Sprintf("%s points to %s (foreign key %s): %s", k, t, k.name, map[string]string{
					"cascade": "the database deletes its rows too", "clear": "the reference in its rows is emptied",
					"none": "a person with rows there cannot be deleted before these are gone. Add this table to the place if they may go too"}[k.action]))
			}
		}
	}
	for _, t := range named {
		if t.column == "" && !reached[t.String()] {
			return nil, worker.Permanent(fmt.Errorf("no foreign key of %s points to another table of this place. Name the column that says who a row is about", t))
		}
	}
	return r, nil
}

func (s *sqlSystem) Look(ctx context.Context, who erase.Person) (*report, error) {
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if !s.place.ReadOnly {
		_, r, err := s.plan(ctx, tx, who)
		return r, err
	}
	named, notes, err := s.tables(ctx, tx)
	if err != nil {
		return nil, err
	}
	r := &report{Notes: notes}
	for _, t := range named {
		if t.column == "" {
			r.Notes = append(r.Notes, fmt.Sprintf("%s was not looked at, because no column says who a row is about", t))
			continue
		}
		st := &step{table: t, schema: t.schema, name: t.name, part: part{Name: t.String(), How: "by the column " + t.column, Effect: "none"}}
		if st.part.Rows, err = s.count(ctx, tx, st, who); err != nil {
			return nil, err
		}
		r.add(st.part)
	}
	return r, nil
}

func (s *sqlSystem) Erase(ctx context.Context, who erase.Person) (*report, error) {
	if s.place.ReadOnly {
		return nil, worker.Permanent(errors.New("nothing may be deleted here, because the owner does it"))
	}
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	steps, r, err := s.plan(ctx, tx, who)
	if err != nil || r.Blocked != "" {
		return r, err
	}
	if r.Blocked = changed(r.Parts, s.place.Approved); r.Blocked != "" {
		return r, nil
	}
	for _, st := range steps {
		if !st.own {
			continue
		}
		n, err := s.delete(ctx, tx, st, who)
		if err != nil {
			return nil, err
		}
		if n > st.part.Rows {
			return nil, fmt.Errorf("%s got more rows of this person while they were deleted, so nothing was deleted", st)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("finish the deletion: %w", s.explain(err))
	}
	r.Left = 0 // a look on a new connection, which is the next job, has to confirm it
	return r, nil
}

// name of a part together with how its rows were found: a table can be in a plan more than once.
func (p part) id() string { return p.Name + ", " + p.How }

// changed tells whether more would go than the second person has approved.
func changed(now []part, approved map[string]int64) string {
	for _, p := range now {
		if p.Rows > approved[p.id()] {
			return fmt.Sprintf("Since the approval %s got more rows of this person: %d instead of %d. Nothing was deleted. Look at the new numbers and approve again", p.Name, p.Rows, approved[p.id()])
		}
	}
	return ""
}
