// Package staged is for warehouses that read a batch from a file in Amazon S3 and are reached over the protocol
// of PostgreSQL: Redshift and MotherDuck. A batch is one compressed file, and one transaction that merges it. So it
// is there whole or not at all, and once. The statements hold no values of rows, because both keep their text.
package staged

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
)

// Type is a column type of a warehouse.
type Type struct {
	Write string // in CREATE TABLE
	Kind  string // what the catalog calls it, in small letters
	P, S  int
	Read  string // how the text in the file becomes a value; %s is the text
}

// Dialect is in what the warehouses differ.
type Dialect interface {
	Name() string
	Limits() warehouse.Limits
	Longest() int // bytes of one row in the file
	Type(c connect.Column) Type
	Fold(name string) string              // a name as the warehouse stores it
	Usable(t *connect.Target) error       // more rules for names
	Lock(t *connect.Target) string        // first statement of a transaction, see Destination.transaction
	LockTable(t *connect.Target) []string // makes what Lock needs, when it is not there
	Create(t *connect.Target, table, columns string) string
	AddColumn(table, column string) string
	// Load gives statements that make the file readable, and from where its rows are then read.
	Load(t *connect.Target, address string) (before []string, from string, after []string)
	// Merge writes the rows of from into table.
	Merge(t *connect.Target, table, from string) []string
	// Columns asks the catalog: name, type in small letters, precision, scale, in their order. The names are folded.
	Columns(schema, table string) string
	Find(schema, table string) string // schema and name of a table in any letter case, the exact one first
	HasSchema(schema string) string   // a count
	Hash(expression string) string    // SHA-256 as hex
	Trim(expression string) string    // small letters, without spaces around them
	Native(s Stored) (kind string, p, s2 *int)
	Text(c connect.StoredColumn) string // a value as text, see connect.TextReader
	Batch(e *pgconn.PgError) (text string, badRow bool)
	Refuses(text string) bool // a sign-in that is refused without a code
}

type Destination struct {
	how    Dialect
	login  Login
	files  *Bucket
	conn   *pgconn.PgConn // one session, because the calls never overlap
	inside bool           // a transaction is open
	noting map[string]bool
	check  func(ctx context.Context) error
}

// New gives a destination. check does what this package cannot know, and may be nil.
func New(how Dialect, login Login, files *Bucket, check func(ctx context.Context) error) *Destination {
	return &Destination{how: how, login: login, files: files, noting: map[string]bool{}, check: check}
}

func (d *Destination) Close() error {
	d.drop()
	d.files.close()
	return nil
}

// Query runs a statement of a connector's own check.
func (d *Destination) Query(ctx context.Context, statement string, each func([][]byte) error) error {
	return d.query(ctx, statement, each)
}

func (d *Destination) Check(ctx context.Context) error {
	if err := d.query(ctx, "SELECT 1", func([][]byte) error { return nil }); err != nil {
		return err
	}
	if d.check != nil {
		if err := d.check(ctx); err != nil {
			return err
		}
	}
	if err := d.files.sweep(ctx, time.Now()); err != nil {
		return err
	}
	return d.reads(ctx)
}

// reads lets the warehouse read a file with one row, as it will read every batch.
func (d *Destination) reads(ctx context.Context) error {
	t := &connect.Target{Schema: "check", Name: "check", Keys: []string{"id"}, Columns: []connect.Column{{Name: "id", Type: connect.String}}}
	body, err := lines(t, []connect.Row{{Key: []any{"1"}, Values: []any{"1"}}}, d.how.Limits(), d.how.Longest())
	if err != nil {
		return err
	}
	file, err := d.files.put(ctx, body)
	if err != nil {
		return err
	}
	try := func() error {
		before, from, _ := d.how.Load(t, d.files.Address(file))
		for _, s := range append([]string{"BEGIN"}, before...) {
			if _, err := d.exec(ctx, s); err != nil {
				return d.refused(err)
			}
		}
		n, err := d.count(ctx, from)
		if err == nil && n != 1 {
			err = fmt.Errorf("%s read %d rows from a file with one row", d.how.Name(), n)
		}
		return err
	}
	err = try()
	d.drop() // and with it the transaction
	return errors.Join(err, d.files.remove(context.WithoutCancel(ctx), file))
}

// count says how many rows there are. What a DELETE says about itself is not the same everywhere.
func (d *Destination) count(ctx context.Context, from string) (n int64, err error) {
	err = d.query(ctx, "SELECT count(*) FROM "+from, func(v [][]byte) error {
		n, err = strconv.ParseInt(string(v[0]), 10, 64)
		return err
	})
	return n, err
}

// remove deletes the rows and says how many there were.
func (d *Destination) remove(ctx context.Context, rows string) (int64, error) {
	n, err := d.count(ctx, rows)
	if err != nil || n == 0 {
		return 0, err
	}
	return n, d.run(ctx, "DELETE FROM "+rows)
}

func columnOf(t *connect.Target, name string) connect.Column {
	return t.Columns[slices.IndexFunc(t.Columns, func(c connect.Column) bool { return c.Name == name })]
}

// Name is a column name in a statement.
func Name(how Dialect, column string) string { return Quote(how.Fold(column)) }

func (d *Destination) table(t *connect.Target) string {
	return Quote(d.how.Fold(t.Schema)) + "." + Quote(d.how.Fold(t.Name))
}

func (d *Destination) usable(t *connect.Target) error {
	for _, n := range [][2]string{{"schema", t.Schema}, {"table", t.Name + reloadSuffix}} {
		if err := warehouse.Name(n[0], n[1], 127); err != nil {
			return err
		}
		if strings.Contains(n[1], `\`) {
			return connect.Fatal(fmt.Errorf("the %s name %q cannot be used at this destination", n[0], n[1]))
		}
	}
	if len(t.Keys) == 0 {
		return connect.Fatal(fmt.Errorf("%s.%s has no key columns", t.Schema, t.Name))
	}
	seen := map[string]string{}
	for _, c := range t.Columns {
		if err := warehouse.Name("column", c.Name, 127); err != nil {
			return err
		}
		n := strings.ToLower(c.Name)
		if other, twice := seen[n]; twice {
			return connect.Fatal(fmt.Errorf("the columns %s and %s of %s.%s have the same name in %s, which does not tell capital letters apart", other, c.Name, t.Schema, t.Name, d.how.Name()))
		}
		seen[n] = c.Name
		if (c.Type == connect.Struct || c.Type == connect.List) && slices.Contains(t.Keys, c.Name) {
			return connect.Fatal(fmt.Errorf("the nested column %s cannot be a key in %s", c.Name, d.how.Name()))
		}
	}
	return d.how.Usable(t)
}

// Stored is a column as the catalog has it.
type Stored struct {
	Name, Kind string
	P, S       int
}

func (s Stored) String() string {
	if s.P > 0 && (s.Kind == "numeric" || s.Kind == "decimal") {
		return fmt.Sprintf("%s(%d,%d)", s.Kind, s.P, s.S)
	}
	return s.Kind
}

func (d *Destination) columns(ctx context.Context, schema, table string) ([]Stored, error) {
	var out []Stored
	err := d.query(ctx, d.how.Columns(schema, table), func(v [][]byte) error {
		s := Stored{Name: string(v[0]), Kind: string(v[1])}
		_, _ = fmt.Sscan(string(v[2]), &s.P)
		_, _ = fmt.Sscan(string(v[3]), &s.S)
		out = append(out, s)
		return nil
	})
	return out, err
}

func (d *Destination) have(ctx context.Context, t *connect.Target) ([]Stored, error) {
	return d.columns(ctx, d.how.Fold(t.Schema), d.how.Fold(t.Name))
}

func (d *Destination) run(ctx context.Context, statements ...string) error {
	for _, s := range statements {
		if _, err := d.exec(ctx, s); err != nil {
			return d.explain(err)
		}
	}
	return nil
}

func (d *Destination) Prepare(ctx context.Context, t *connect.Target) error {
	if err := d.usable(t); err != nil {
		return err
	}
	if err := d.files.sweep(ctx, time.Now()); err != nil {
		return err
	}
	have, err := d.have(ctx, t)
	if err != nil {
		return err
	}
	if len(have) == 0 {
		// Asked first, so that a user without the right to make schemas can use one that is there.
		missing := func() (bool, error) {
			there := ""
			err := d.query(ctx, d.how.HasSchema(d.how.Fold(t.Schema)), func(v [][]byte) error { there = string(v[0]); return nil })
			return there == "0", err
		}
		none, err := missing()
		if err != nil {
			return err
		}
		if none {
			if err := d.run(ctx, "CREATE SCHEMA IF NOT EXISTS "+Quote(d.how.Fold(t.Schema))); err != nil {
				if still, again := missing(); still || again != nil { // else another connection made it at the same moment
					return err
				}
			}
		}
		if err := d.run(ctx, d.create(t)); err != nil {
			return err
		}
		if have, err = d.have(ctx, t); err != nil {
			return err
		}
	}
	var add []string
	for _, c := range t.Columns {
		want := d.how.Type(c)
		at := slices.IndexFunc(have, func(s Stored) bool { return strings.EqualFold(s.Name, d.how.Fold(c.Name)) })
		switch {
		case at < 0:
			add = append(add, d.how.AddColumn(d.table(t), Name(d.how, c.Name)+" "+want.Write))
		case !strings.EqualFold(have[at].Kind, want.Kind) || want.P > 0 && (have[at].S < want.S || have[at].P-have[at].S < want.P-want.S):
			return connect.Fatal(fmt.Errorf("the column %s of %s.%s is %s in %s, but its values are now %s", c.Name, t.Schema, t.Name, have[at], d.how.Name(), want.Write))
		}
	}
	return d.run(ctx, append(add, d.how.LockTable(t)...)...)
}

func (d *Destination) create(t *connect.Target) string {
	var cols []string
	for _, c := range t.Columns {
		line := Name(d.how, c.Name) + " " + d.how.Type(c).Write
		if slices.Contains(t.Keys, c.Name) {
			line += " NOT NULL"
		}
		cols = append(cols, line)
	}
	return d.how.Create(t, d.table(t), strings.Join(cols, ", "))
}

// Rows is what the merge reads: every column with its type, and "gone" for a deleted row.
func Rows(how Dialect, t *connect.Target, from string) string {
	var out []string
	for i, k := range t.Keys {
		out = append(out, read(how, columnOf(t, k), "k", i))
	}
	for i, c := range t.Columns {
		out = append(out, read(how, c, "c", i))
	}
	return "SELECT " + strings.Join(append(out, "d IS NOT NULL AS gone"), ", ") + " FROM " + from
}

func read(how Dialect, c connect.Column, name string, n int) string {
	at := fmt.Sprintf("%s%d", name, n)
	return fmt.Sprintf(how.Type(c).Read, at) + " AS " + at
}

func (d *Destination) Apply(ctx context.Context, t *connect.Target, rows []connect.Row) error {
	if len(rows) == 0 {
		return nil
	}
	rows, err := d.how.Limits().Fit(t, rows)
	if err != nil {
		return err
	}
	body, err := lines(t, rows, d.how.Limits(), d.how.Longest())
	if err != nil {
		return err
	}
	noting, err := d.notes(ctx, t)
	if err != nil {
		return err
	}
	file, err := d.files.put(ctx, body)
	if err != nil {
		return err
	}
	defer func() {
		tidy, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := d.files.remove(tidy, file); err != nil {
			slog.Warn("a file stays in the bucket for a day, because it could not be deleted", "error", err)
		}
	}()
	return d.transaction(ctx, t, func() error {
		before, from, after := d.how.Load(t, d.files.Address(file))
		statements := append(before, d.how.Merge(t, d.table(t), from)...)
		if noting {
			statements = append(statements, d.note(t, from))
		}
		for _, s := range append(statements, after...) {
			if _, err := d.exec(ctx, s); err != nil {
				return d.refused(err)
			}
		}
		return nil
	})
}

// Truncate deletes in a transaction, for the same reason as Apply. TRUNCATE of Redshift would end it.
func (d *Destination) Truncate(ctx context.Context, t *connect.Target) error {
	return d.transaction(ctx, t, func() error { return d.run(ctx, "DELETE FROM "+d.table(t)) })
}

// Erase deletes the rows of the people. The warehouse keeps old states for some days: see needs in
// control-plane/app/connectors/warehouses.py and REMAINS in privacy_copies.py.
func (d *Destination) Erase(ctx context.Context, t *connect.Target, column string, values []string) (gone int64, err error) {
	hashes := warehouse.Hashes(values)
	if len(hashes) == 0 {
		return 0, nil
	}
	col, err := warehouse.Column(t, column)
	if err != nil {
		return 0, err
	}
	noted := false // a reload keeps the keys that arrived in a table of its own
	if slices.Contains(t.Keys, col.Name) {
		have, err := d.have(ctx, written(t))
		if err != nil {
			return 0, err
		}
		noted = len(have) > 0
	}
	if err := d.run(ctx, d.how.LockTable(t)...); err != nil {
		return 0, err
	}
	where := " WHERE " + d.how.Hash(d.how.Trim(d.how.Text(connect.StoredColumn{Column: connect.Column{Name: d.how.Fold(col.Name), Type: col.Type}}))) +
		" IN ('" + strings.Join(hashes, "', '") + "')"
	err = d.transaction(ctx, t, func() error {
		if noted {
			if err := d.run(ctx, "DELETE FROM "+d.table(written(t))+where); err != nil {
				return err
			}
		}
		var err error
		gone, err = d.remove(ctx, d.table(t)+where)
		return err
	})
	if err != nil {
		return 0, err
	}
	return gone, nil
}

var (
	_ connect.Eraser     = (*Destination)(nil)
	_ connect.Lister     = (*Destination)(nil)
	_ connect.Reloader   = (*Destination)(nil)
	_ connect.TextReader = (*Destination)(nil)
)
