package sqlserver

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"dcraft/platform/internal/connect"
)

// instance is one capture instance: a change table with a fixed list of columns. A table can have
// two of them, so that a new column can be captured before the old instance is dropped.
type instance struct {
	id      int64 // object ID of the change table
	name    string
	file    string // name of the change table
	start   lsn    // changes before this one are not there, or not there any more
	columns map[string]int
	ordered bool // it has __$command_id
	switchy bool // partitions may be switched in and out without a trace
}

type table struct {
	id           int64
	schema, name string
	columns      []column // as the table is now
	keys         []string
	unique       map[string]bool // columns of any unique index: somebody may have chosen them as the key
	rows         int64
	partitioned  bool
	readable     bool       // the login may select from it
	instances    []instance // newest first
}

func (t *table) quoted() string { return quote(t.schema) + "." + quote(t.name) }
func (t *table) String() string { return t.schema + "." + t.name }

func (t *table) column(name string) *column {
	for i := range t.columns {
		if t.columns[i].name == name {
			return &t.columns[i]
		}
	}
	return nil
}

// copied are the columns that the instance captures and the table still has. Computed columns are
// always empty in a change table, so they are left out everywhere.
func (t *table) copied(in *instance) (cols []column, missing []string) {
	for _, c := range t.columns {
		if _, ok := in.columns[c.name]; ok && !c.computed {
			cols = append(cols, c)
		} else if !c.computed {
			missing = append(missing, c.name)
		}
	}
	return cols, missing
}

// describe is the table for the base, with the columns of one instance.
func (t *table) describe(in *instance) (connect.Table, error) {
	out := connect.Table{Schema: t.schema, Name: t.name, Keys: t.keys, Rows: &t.rows}
	cols, _ := t.copied(in)
	var err error
	for _, c := range cols {
		one, ok := c.describe()
		if !ok && err == nil {
			err = connect.Fatal(fmt.Errorf("%s: the column %s has the type %s, which cannot be read. Capture the table without it (@captured_column_list)", t, c.name, c.kind))
		}
		out.Columns = append(out.Columns, one)
	}
	return out, err
}

// usable explains why a table cannot be followed.
func (t *table) usable(in *instance) error {
	if len(t.keys) == 0 {
		return connect.Fatal(fmt.Errorf("%s has no primary key and no unique index whose columns are all NOT NULL. Without one, changed rows cannot be told apart. Add one, or remove the table from the connection", t))
	}
	for i, k := range t.keys {
		if _, ok := in.columns[k]; !ok {
			return connect.Fatal(fmt.Errorf("%s: change data capture leaves out the key column %s. Enable it again with this column", t, k))
		}
		if _, ok := t.column(k).param(i + 1); !ok {
			return connect.Fatal(fmt.Errorf("%s: the key column %s has the type %s, which cannot be used to load the table in parts", t, k, t.column(k).kind))
		}
	}
	if !in.ordered {
		return connect.Fatal(fmt.Errorf("the change table %s is from an old version without __$command_id. A db_owner runs: EXEC sys.sp_cdc_vupgrade", in.file))
	}
	if t.partitioned && in.switchy {
		return connect.Fatal(fmt.Errorf("%s is partitioned, and SQL Server does not record switched partitions. Enable change data capture for it again with @allow_partition_switch = 0", t))
	}
	return nil
}

// tables describes the captured tables, or only the one with this object ID.
func (s *source) tables(ctx context.Context, id int64) (map[int64]*table, error) {
	out, err := s.instances(ctx, id)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT c.object_id, c.column_id, c.name, CASE WHEN y.is_user_defined = 1 AND y.is_assembly_type = 0 THEN TYPE_NAME(c.system_type_id) ELSE y.name END,
  c.max_length, c.precision, c.scale, c.is_nullable, c.is_computed, CASE WHEN c.encryption_type IS NULL THEN 0 ELSE 1 END, ISNULL(c.collation_name, '')
FROM sys.columns c JOIN sys.types y ON y.user_type_id = c.user_type_id
WHERE c.object_id IN (SELECT source_object_id FROM cdc.change_tables) AND (@p1 = 0 OR c.object_id = @p1)
ORDER BY c.object_id, c.column_id`, id)
	if err != nil {
		return nil, explain(err)
	}
	defer rows.Close()
	for rows.Next() {
		var at int64
		var c column
		if err := rows.Scan(&at, &c.id, &c.name, &c.kind, &c.length, &c.precision, &c.scale, &c.nullable, &c.computed, &c.encrypted, &c.collation); err != nil {
			return nil, explain(err)
		}
		if t := out[at]; t != nil {
			c.kind = strings.ToLower(c.kind)
			t.columns = append(t.columns, c)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, explain(err)
	}
	if err := s.keys(ctx, id, out); err != nil {
		return nil, err
	}
	return out, s.sizes(ctx, id, out)
}

// keys finds the primary key of each table, or else a unique index that never holds NULL.
func (s *source) keys(ctx context.Context, id int64, out map[int64]*table) error {
	rows, err := s.db.QueryContext(ctx, `
SELECT i.object_id, i.index_id, c.name
FROM sys.indexes i JOIN sys.index_columns x ON x.object_id = i.object_id AND x.index_id = i.index_id AND x.key_ordinal > 0
JOIN sys.columns c ON c.object_id = x.object_id AND c.column_id = x.column_id
WHERE i.is_unique = 1 AND i.has_filter = 0 AND i.is_disabled = 0 AND i.is_hypothetical = 0
  AND i.object_id IN (SELECT source_object_id FROM cdc.change_tables) AND (@p1 = 0 OR i.object_id = @p1)
ORDER BY i.object_id, i.is_primary_key DESC, i.index_id, x.key_ordinal`, id)
	if err != nil {
		return explain(err)
	}
	defer rows.Close()
	type index struct{ table, index int64 }
	found, order := map[index][]string{}, []index{}
	for rows.Next() {
		var at index
		var name string
		if err := rows.Scan(&at.table, &at.index, &name); err != nil {
			return explain(err)
		}
		if found[at] == nil {
			order = append(order, at)
		}
		found[at] = append(found[at], name)
	}
	for _, at := range order {
		t := out[at.table]
		if t == nil {
			continue
		}
		usable := true
		for _, name := range found[at] {
			c := t.column(name)
			t.unique[name] = true
			usable = usable && c != nil && !c.nullable && !c.computed
		}
		if usable && t.keys == nil {
			t.keys = found[at]
		}
	}
	return explain(rows.Err())
}

func (s *source) sizes(ctx context.Context, id int64, out map[int64]*table) error {
	rows, err := s.db.QueryContext(ctx, `
SELECT object_id, SUM(rows), MAX(partition_number) FROM sys.partitions
WHERE index_id IN (0, 1) AND object_id IN (SELECT source_object_id FROM cdc.change_tables) AND (@p1 = 0 OR object_id = @p1)
GROUP BY object_id`, id)
	if err != nil {
		return explain(err)
	}
	defer rows.Close()
	for rows.Next() {
		var at, n, parts int64
		if err := rows.Scan(&at, &n, &parts); err != nil {
			return explain(err)
		}
		if t := out[at]; t != nil {
			t.rows, t.partitioned = n, parts > 1
		}
	}
	return explain(rows.Err())
}

// instances lists every captured table with its capture instances, without its columns.
func (s *source) instances(ctx context.Context, id int64) (map[int64]*table, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT o.object_id, SCHEMA_NAME(o.schema_id), o.name, t.object_id, t.capture_instance, OBJECT_NAME(t.object_id), t.start_lsn, ISNULL(t.partition_switch, 1), c.name, c.column_id,
  ISNULL(HAS_PERMS_BY_NAME(QUOTENAME(SCHEMA_NAME(o.schema_id)) + '.' + QUOTENAME(o.name), 'OBJECT', 'SELECT'), 0)
FROM cdc.change_tables t JOIN sys.objects o ON o.object_id = t.source_object_id JOIN sys.columns c ON c.object_id = t.object_id
WHERE ISNULL(t.has_drop_pending, 0) = 0 AND (@p1 = 0 OR o.object_id = @p1)
ORDER BY o.object_id, t.create_date DESC, t.object_id DESC, c.column_id`, id)
	if err != nil {
		return nil, explain(err)
	}
	defer rows.Close()
	out := map[int64]*table{}
	for rows.Next() {
		t, in := table{unique: map[string]bool{}}, instance{columns: map[string]int{}}
		var start []byte
		var file sql.NullString
		var name string
		var at int
		if err := rows.Scan(&t.id, &t.schema, &t.name, &in.id, &in.name, &file, &start, &in.switchy, &name, &at, &t.readable); err != nil {
			return nil, explain(err)
		}
		if out[t.id] == nil {
			out[t.id] = &t
		}
		all := &out[t.id].instances
		if n := len(*all); n == 0 || (*all)[n-1].id != in.id {
			in.file = file.String
			in.start, _ = lsnOf(start) // zero means: not captured yet
			*all = append(*all, in)
		}
		last := &(*all)[len(*all)-1]
		if name == "__$command_id" {
			last.ordered = true
		} else if !strings.HasPrefix(name, "__$") {
			last.columns[name] = at
		}
	}
	return out, explain(rows.Err())
}

// glance returns a text per table that changes whenever the table or its capture instances do.
func (s *source) glance(ctx context.Context) (map[int64]string, map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT o.object_id, SCHEMA_NAME(o.schema_id), o.name, t.object_id, t.start_lsn, CONVERT(varchar(30), o.modify_date, 126), CONVERT(varchar(30), c.modify_date, 126)
FROM cdc.change_tables t JOIN sys.objects o ON o.object_id = t.source_object_id JOIN sys.objects c ON c.object_id = t.object_id
WHERE ISNULL(t.has_drop_pending, 0) = 0
ORDER BY o.object_id, t.object_id`)
	if err != nil {
		return nil, nil, explain(err)
	}
	defer rows.Close()
	look, ids := map[int64]string{}, map[string]int64{}
	for rows.Next() {
		var id, file int64
		var schema, name, changed, fileChanged string
		var start []byte
		if err := rows.Scan(&id, &schema, &name, &file, &start, &changed, &fileChanged); err != nil {
			return nil, nil, explain(err)
		}
		look[id] += fmt.Sprintf("%d %x %s %s;", file, start, changed, fileChanged)
		ids[tableKey(schema, name)] = id
	}
	return look, ids, explain(rows.Err())
}

func tableKey(schema, name string) string { return schema + "\x1f" + name }

// covering returns the newest instance that holds every change from this position on, and the
// place where a still newer one takes over (zero if there is none).
func (t *table) covering(from lsn) (in *instance, until lsn) {
	for i := range t.instances {
		one := &t.instances[i]
		if one.start == (lsn{}) {
			continue
		}
		if one.start.compare(from) <= 0 {
			return one, until
		}
		until = one.start
	}
	return nil, until
}

// Discover lists the captured tables that can be copied.
func (s *source) Discover(ctx context.Context) ([]connect.Table, error) {
	found, err := s.tables(ctx, 0)
	if err != nil {
		return nil, err
	}
	var out []connect.Table
	for _, t := range found {
		if !t.readable || len(t.instances) == 0 || len(t.keys) == 0 {
			continue // the needs text says that a key is required
		}
		one, _ := t.describe(&t.instances[0]) // Read explains a type that it cannot read
		out = append(out, one)
	}
	slices.SortFunc(out, func(a, b connect.Table) int {
		return strings.Compare(a.Schema+"\x00"+a.Name, b.Schema+"\x00"+b.Name)
	})
	return out, nil
}
