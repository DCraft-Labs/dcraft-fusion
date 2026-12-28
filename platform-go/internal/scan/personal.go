package scan

import (
	"cmp"
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/apache/iceberg-go/table"
	"github.com/jackc/pgx/v5"

	"dcraft/platform/internal/access/personal"
	sampler "dcraft/platform/internal/access/scan"
)

const (
	sampleRows = 2000
	longest    = 4096 // characters of a value that are looked at
)

// column is a guess with its table.
type column struct {
	table string
	rows  int
	personal.Guess
}

// PersonalPostgres samples the tables of a database and says which columns seem to hold personal data.
func PersonalPostgres(ctx context.Context, address, tables string, most int, say func(string)) (*Report, error) {
	conn, err := openPostgres(ctx, address)
	if err != nil {
		return nil, err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	pattern := cmp.Or(strings.ToLower(tables), "*")
	if _, err := path.Match(pattern, ""); err != nil {
		return nil, fmt.Errorf("the pattern %q for tables is not valid", tables)
	}
	rows, err := conn.Query(ctx, `SELECT n.nspname::text, c.relname::text, greatest(c.reltuples, 0)::bigint, array_agg(a.attname::text ORDER BY a.attnum), array_agg(t.typcategory::text ORDER BY a.attnum),
			array_agg(t.typname::text ORDER BY a.attnum)
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		JOIN pg_type t ON t.oid = a.atttypid
		WHERE c.relkind IN ('r', 'p', 'm') AND NOT c.relispartition AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\_%'
		GROUP BY 1, 2, 3 ORDER BY 1, 2`)
	if err != nil {
		return nil, fmt.Errorf("the tables cannot be listed: %s", why(err))
	}
	type source struct {
		schema, name            string
		rows                    int64
		columns, category, kind []string
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (s source, err error) {
		return s, row.Scan(&s.schema, &s.name, &s.rows, &s.columns, &s.category, &s.kind)
	})
	if err != nil {
		return nil, fmt.Errorf("the tables cannot be listed: %s", why(err))
	}
	list = slices.DeleteFunc(list, func(s source) bool {
		ok, _ := path.Match(pattern, strings.ToLower(s.schema+"."+s.name))
		return !ok
	})
	r := &Report{Title: "Personal data in a PostgreSQL database", Of: "Database " + conn.Config().Database + " on " + conn.Config().Host, Taken: time.Now()}
	var found []column
	var failed [][]string
	looked := 0
	for _, s := range list[:min(len(list), most)] {
		name := s.schema + "." + s.name
		say(name)
		n, guesses, err := samplePostgres(ctx, conn, pgx.Identifier{s.schema, s.name}.Sanitize(), s.rows, s.columns, s.category, s.kind)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			failed = append(failed, []string{name, why(err)})
			continue
		}
		looked++
		for _, g := range guesses {
			found = append(found, column{name, n, g})
		}
	}
	judgePersonal(r, found, looked, len(list), failed)
	return r, nil
}

func samplePostgres(ctx context.Context, conn *pgx.Conn, name string, about int64, columns, category, kind []string) (int, []personal.Guess, error) {
	looks := make([]*personal.Column, len(columns))
	var ask []string
	var into []int
	for i, c := range columns {
		looks[i] = &personal.Column{Name: c}
		q := pgx.Identifier{c}.Sanitize()
		switch {
		case kind[i] == "bytea": // unreadable to us, so it stays unchecked
			continue
		case category[i] == "D", category[i] == "T", category[i] == "B", kind[i] == "float4", kind[i] == "float8": // dates, times, true or false, amounts
			ask = append(ask, "CASE WHEN "+q+" IS NOT NULL THEN '' END")
		default:
			ask = append(ask, "left("+q+"::text, "+fmt.Sprint(longest)+")")
		}
		into = append(into, i)
	}
	if len(ask) == 0 {
		ask = []string{"NULL::text"}
	}
	part := ""
	if about > 50*sampleRows { // spread over the table, not only its first pages
		part = fmt.Sprintf(" TABLESAMPLE SYSTEM (%.6f)", min(100, 300*float64(sampleRows)/float64(about)))
	}
	rows, err := conn.Query(ctx, "SELECT "+strings.Join(ask, ", ")+" FROM "+name+part+" LIMIT "+fmt.Sprint(sampleRows))
	if err != nil {
		return 0, nil, err
	}
	n := 0
	values, targets := make([]*string, len(ask)), make([]any, len(ask))
	for i := range values {
		targets[i] = &values[i]
	}
	_, err = pgx.ForEachRow(rows, targets, func() error {
		n++
		for j, i := range into {
			switch {
			case values[j] == nil:
			case strings.HasPrefix(ask[j], "CASE"):
				looks[i].AddPlain()
			default:
				looks[i].Add(*values[j])
			}
		}
		return nil
	})
	if err != nil {
		return n, nil, err
	}
	var out []personal.Guess
	for _, l := range looks {
		out = append(out, l.Guess(part == "" && n < sampleRows))
	}
	return n, out, nil
}

// PersonalIceberg does the same for the tables of a catalog.
func (o Iceberg) PersonalIceberg(ctx context.Context, say func(string)) (*Report, error) {
	cat, _, err := o.open(ctx)
	if err != nil {
		return nil, err
	}
	r := &Report{Title: "Personal data in an Iceberg catalog", Of: o.Type + " catalog " + cmp.Or(host(o.URI), o.Warehouse, o.Region), Taken: time.Now()}
	var found []column
	var failed [][]string
	looked := 0
	matched, err := o.each(ctx, cat, func(name string, id table.Identifier) {
		say(name)
		t, err := cat.LoadTable(ctx, id)
		if err == nil {
			var guesses []personal.Guess
			var n int
			if guesses, n, _, err = sampler.Look(ctx, t); err == nil {
				looked++
				for _, g := range guesses {
					found = append(found, column{name, n, g})
				}
				return
			}
		}
		failed = append(failed, []string{name, err.Error()})
	})
	if err != nil {
		return nil, err
	}
	judgePersonal(r, found, looked, matched, failed)
	return r, nil
}

func judgePersonal(r *Report, found []column, looked, matched int, failed [][]string) {
	kinds, tables := map[string]int{}, map[string]bool{}
	list := Table{Title: "Columns that seem to hold personal data", Head: []string{"Table", "Column", "Looks like", "How sure", "Values looked at", "Values that match"}}
	open := Table{Title: "Columns that a person should decide", Head: []string{"Table", "Column", "Could be", "Values looked at"}}
	slices.SortStableFunc(found, func(a, b column) int { return cmp.Compare(b.Confidence, a.Confidence) })
	for _, c := range found {
		switch c.Tag {
		case "personal":
			kinds[c.Kind]++
			tables[c.table] = true
			list.Rows = append(list.Rows, []string{c.table, c.Column, c.Kind, fmt.Sprintf("%.0f%%", 100*c.Confidence), fmt.Sprint(c.Values), fmt.Sprint(c.Hits)})
		case "":
			open.Rows = append(open.Rows, []string{c.table, c.Column, cmp.Or(c.Kind, "not known"), fmt.Sprint(c.Values)})
		}
	}
	r.fact("Tables looked at", "%d", looked)
	r.fact("Columns", "%d", len(found))
	r.fact("Seem personal", "%d", len(list.Rows))
	r.fact("Not decided", "%d", len(open.Rows))
	if len(list.Rows) > 0 {
		var parts []string
		for k, n := range kinds {
			parts = append(parts, fmt.Sprintf("%s (%d)", k, n))
		}
		slices.Sort(parts)
		r.find(Look, fmt.Sprintf("Probably personal data: %s in %s, %s.", some(len(list.Rows), "column", "columns"), some(len(tables), "table", "tables"), strings.Join(parts, ", ")),
			"Copies of these tables need a reason, limits on who may read them, and a way to delete a person.", "Check the list, and mask or leave out what a copy does not need.")
	}
	if len(open.Rows) > 0 {
		r.find(Unknown, some(len(open.Rows), "column", "columns")+" could not be decided.", "They held too few values, or a form that a program cannot read.", "Look at them yourself.")
	}
	if len(failed) > 0 {
		r.find(Unknown, some(len(failed), "table", "tables")+" could not be read.", "The list below says why.", "")
	}
	if matched > looked+len(failed) {
		r.find(Unknown, fmt.Sprintf("Only %d of %d tables were looked at.", looked+len(failed), matched), "", "Use --most to look at more.")
	}
	if len(r.Findings) == 0 && looked > 0 {
		r.find(Fine, "No column in the sample looks like personal data.", "", "")
	}
	r.Tables = append(r.Tables, list, open, Table{Title: "Not read", Head: []string{"Table", "Why"}, Rows: failed})
	r.Limits = append(r.Limits, "A sample of each table was read, not all rows, and a program judged names and forms of values. It can miss personal data, names and addresses above all, and it can be wrong. This is no legal advice.")
}
