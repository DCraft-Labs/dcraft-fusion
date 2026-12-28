package oracle

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"dcraft/platform/internal/connect"
)

type table struct {
	id           int64 // OBJECT_ID: another one after the table was dropped and created again
	schema, name string
	columns      []column
	keys         []string
	primary      bool // keys are the primary key, not another unique index
	rows         *int64
	problem      string // why it cannot be followed at all
	unlogged     bool   // NOLOGGING
	cascades     bool   // it has a foreign key with ON DELETE CASCADE
	groups       map[string]map[string]bool
	allKeys      bool // supplemental logging of this table
	allCols      bool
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

// places are the numbers of the key columns in the stored rows.
func (t *table) places() []int {
	out := make([]int, len(t.keys))
	for i, k := range t.keys {
		out[i] = t.column(k).at
	}
	return out
}

// copied leaves out virtual columns: they are computed when they are read.
func (t *table) copied() []column {
	return slices.DeleteFunc(slices.Clone(t.columns), func(c column) bool { return c.virtual })
}

func (t *table) describe() connect.Table {
	out := connect.Table{Schema: t.schema, Name: t.name, Keys: t.keys, Rows: t.rows}
	for _, c := range t.copied() {
		one, _ := c.describe() // usable refuses the types that cannot be read
		out.Columns = append(out.Columns, one)
	}
	return out
}

// usable explains why a table cannot be followed.
func (t *table) usable(s *source) error {
	bad := func(text string, args ...any) error {
		return connect.Fatal(fmt.Errorf("%s: %s", t, fmt.Sprintf(text, args...)))
	}
	if t.problem != "" {
		return bad("%s", t.problem)
	}
	if len(t.schema) > 30 || len(t.name) > 30 {
		return bad("LogMiner does not support names with more than 30 bytes")
	}
	if len(t.keys) == 0 {
		return bad("it has no primary key and no unique index whose columns are all NOT NULL. Without one, changed rows cannot be told apart. Add one, or remove the table from the connection")
	}
	for _, c := range t.copied() {
		if _, ok := c.describe(); !ok {
			return bad("the column %s has the type %s, which cannot be read from the log. Remove the table from the connection", c.name, c.kind)
		}
		if len(c.name) > 30 {
			return bad("LogMiner does not support the column %s, because its name has more than 30 bytes", c.name)
		}
	}
	for i, k := range t.keys {
		if _, ok := t.column(k).param(i + 1); !ok {
			return bad("the key column %s has the type %s, which cannot be used to find rows again", k, t.column(k).kind)
		}
	}
	if t.unlogged && !s.forced {
		return bad("it is set to NOLOGGING, so some changes would never be seen. Run: ALTER TABLE %s LOGGING (for a partitioned table also for its partitions)", t.quoted())
	}
	if !t.logged(s) {
		return bad("Oracle does not log the key of changed rows. Run: %s", t.logging())
	}
	return nil
}

// logged tells whether every change carries the key.
func (t *table) logged(s *source) bool {
	if s.allCols || t.allCols || t.primary && (s.allKeys || t.allKeys) {
		return true
	}
	for _, group := range t.groups {
		if !slices.ContainsFunc(t.keys, func(k string) bool { return !group[k] }) {
			return true
		}
	}
	return false
}

func (t *table) logging() string {
	if t.primary {
		return "ALTER TABLE " + t.quoted() + " ADD SUPPLEMENTAL LOG DATA (PRIMARY KEY) COLUMNS"
	}
	names := make([]string, len(t.keys))
	for i, k := range t.keys {
		names[i] = quote(k)
	}
	return "ALTER TABLE " + t.quoted() + " ADD SUPPLEMENTAL LOG GROUP DCRAFT_KEYS (" + strings.Join(names, ", ") + ") ALWAYS"
}

// tables describes one table, or with empty names all that the login may read and that are not
// Oracle's own.
func (s *source) tables(ctx context.Context, schema, name string) (map[string]*table, error) {
	filter := func(owner, table string) (string, []any) {
		if name == "" {
			return owner + " NOT IN (SELECT USERNAME FROM ALL_USERS WHERE ORACLE_MAINTAINED = 'Y')", nil
		}
		return owner + " = :1 AND " + table + " = :2", []any{schema, name}
	}
	out := map[string]*table{}
	each := func(query, owner, table, end string, do func(*sql.Rows) error) error {
		where, args := filter(owner, table)
		rows, err := s.data.QueryContext(ctx, query+" WHERE "+where+end, args...)
		if err != nil {
			return explain(err)
		}
		defer rows.Close()
		for rows.Next() {
			if err := do(rows); err != nil {
				return explain(err)
			}
		}
		return explain(rows.Err())
	}

	err := each(`SELECT o.OBJECT_ID, t.OWNER, t.TABLE_NAME, t.NUM_ROWS, NVL(t.TEMPORARY, 'N'), NVL(t.CLUSTER_NAME, '-'), NVL(t.NESTED, 'NO'), NVL(t.LOGGING, 'YES'), NVL(t.IOT_TYPE, '-'),
  NVL2(e.TABLE_NAME, 'Y', 'N')
FROM ALL_TABLES t JOIN ALL_OBJECTS o ON o.OWNER = t.OWNER AND o.OBJECT_NAME = t.TABLE_NAME AND o.OBJECT_TYPE = 'TABLE'
LEFT JOIN ALL_EXTERNAL_TABLES e ON e.OWNER = t.OWNER AND e.TABLE_NAME = t.TABLE_NAME`, "t.OWNER", "t.TABLE_NAME", " AND NVL(t.DROPPED, 'NO') = 'NO' AND t.TABLE_NAME NOT LIKE 'BIN$%'", func(rows *sql.Rows) error {
		t := &table{groups: map[string]map[string]bool{}}
		var n sql.NullInt64
		var temporary, cluster, nested, logging, iot, external string
		if err := rows.Scan(&t.id, &t.schema, &t.name, &n, &temporary, &cluster, &nested, &logging, &iot, &external); err != nil {
			return err
		}
		if n.Valid {
			t.rows = &n.Int64
		}
		t.unlogged = logging == "NO" && iot == "-"
		switch {
		case iot == "IOT_OVERFLOW" || iot == "IOT_MAPPING":
			return nil // a part of another table
		case temporary == "Y":
			t.problem = "it is a temporary table"
		case cluster != "-":
			t.problem = "it is in a cluster, which is not supported"
		case nested == "YES":
			t.problem = "it is a nested table, which is not supported"
		case external == "Y":
			t.problem = "it is an external table: Oracle does not record its changes"
		}
		out[tableKey(t.schema, t.name)] = t
		return nil
	})
	if err != nil {
		return nil, err
	}

	err = each(`SELECT c.OWNER, c.TABLE_NAME, c.COLUMN_NAME, c.DATA_TYPE, c.DATA_LENGTH, c.DATA_PRECISION, c.DATA_SCALE, c.NULLABLE, c.VIRTUAL_COLUMN, NVL(c.SEGMENT_COLUMN_ID, 0)
FROM ALL_TAB_COLS c`, "c.OWNER", "c.TABLE_NAME", " AND (c.HIDDEN_COLUMN = 'NO' OR c.USER_GENERATED = 'YES') ORDER BY c.OWNER, c.TABLE_NAME, c.INTERNAL_COLUMN_ID", func(rows *sql.Rows) error {
		var c column
		var owner, name, nullable, virtual string
		var kind sql.NullString
		var precision, scale sql.NullInt64
		if err := rows.Scan(&owner, &name, &c.name, &kind, &c.length, &precision, &scale, &nullable, &virtual, &c.at); err != nil {
			return err
		}
		t := out[tableKey(owner, name)]
		if t == nil {
			return nil
		}
		c.kind, c.nullable, c.virtual = kindOf(kind.String), nullable == "Y", virtual == "YES" && kindOf(kind.String) != "XMLTYPE" // XML is stored in a hidden column
		if precision.Valid {
			n := int(precision.Int64)
			c.precision = &n
		}
		if scale.Valid {
			n := int(scale.Int64)
			c.scale = &n
		}
		t.columns = append(t.columns, c)
		return nil
	})
	if err != nil {
		return nil, err
	}

	// The primary key comes first, then the other unique indexes by their names.
	type choice struct {
		primary bool
		columns []string
	}
	keys, order := map[string]map[string]*choice{}, map[string][]string{}
	err = each(`SELECT i.TABLE_OWNER, i.TABLE_NAME, i.OWNER || '.' || i.INDEX_NAME, c.COLUMN_NAME, NVL2(p.CONSTRAINT_NAME, 'Y', 'N')
FROM ALL_INDEXES i JOIN ALL_IND_COLUMNS c ON c.INDEX_OWNER = i.OWNER AND c.INDEX_NAME = i.INDEX_NAME
LEFT JOIN ALL_CONSTRAINTS p ON p.OWNER = i.TABLE_OWNER AND p.TABLE_NAME = i.TABLE_NAME AND p.CONSTRAINT_TYPE = 'P' AND p.STATUS = 'ENABLED' AND p.INDEX_NAME = i.INDEX_NAME`,
		"i.TABLE_OWNER", "i.TABLE_NAME", " AND i.UNIQUENESS = 'UNIQUE' AND i.STATUS <> 'UNUSABLE' ORDER BY NVL2(p.CONSTRAINT_NAME, 0, 1), i.OWNER, i.INDEX_NAME, c.COLUMN_POSITION", func(rows *sql.Rows) error {
			var owner, name, index, column, primary string
			if err := rows.Scan(&owner, &name, &index, &column, &primary); err != nil {
				return err
			}
			k := tableKey(owner, name)
			if keys[k] == nil {
				keys[k] = map[string]*choice{}
			}
			if keys[k][index] == nil {
				keys[k][index], order[k] = &choice{primary: primary == "Y"}, append(order[k], index)
			}
			keys[k][index].columns = append(keys[k][index].columns, column)
			return nil
		})
	if err != nil {
		return nil, err
	}
	// A primary key can also use an index that is not unique, so its own columns count.
	pk := map[string][]string{}
	err = each(`SELECT c.OWNER, c.TABLE_NAME, c.COLUMN_NAME FROM ALL_CONSTRAINTS p JOIN ALL_CONS_COLUMNS c ON c.OWNER = p.OWNER AND c.CONSTRAINT_NAME = p.CONSTRAINT_NAME`,
		"p.OWNER", "p.TABLE_NAME", " AND p.CONSTRAINT_TYPE = 'P' AND p.STATUS = 'ENABLED' ORDER BY c.OWNER, c.TABLE_NAME, c.POSITION", func(rows *sql.Rows) error {
			var owner, name, column string
			err := rows.Scan(&owner, &name, &column)
			pk[tableKey(owner, name)] = append(pk[tableKey(owner, name)], column)
			return err
		})
	if err != nil {
		return nil, err
	}
	for k, t := range out {
		if t.primary = len(pk[k]) > 0; t.primary {
			t.keys = pk[k]
		}
		for _, index := range order[k] {
			ok := t.keys == nil
			for _, name := range keys[k][index].columns {
				c := t.column(name)
				ok = ok && c != nil && !c.nullable && !c.virtual
			}
			if ok {
				t.keys = keys[k][index].columns
			}
		}
		if slices.ContainsFunc(t.keys, func(name string) bool { c := t.column(name); return c == nil || c.virtual }) {
			t.keys, t.problem = nil, "its primary key has a virtual column, which is not supported"
		}
	}
	return out, s.logGroups(out, each)
}

type eachRow func(query, owner, table, end string, do func(*sql.Rows) error) error

// logGroups finds what the log says about each table.
func (s *source) logGroups(out map[string]*table, each eachRow) error {
	err := each(`SELECT g.OWNER, g.TABLE_NAME, NVL(g.LOG_GROUP_NAME, '-'), g.LOG_GROUP_TYPE, NVL(c.COLUMN_NAME, '-'), NVL(g.ALWAYS, '-')
FROM ALL_LOG_GROUPS g LEFT JOIN ALL_LOG_GROUP_COLUMNS c ON c.OWNER = g.OWNER AND c.LOG_GROUP_NAME = g.LOG_GROUP_NAME AND c.TABLE_NAME = g.TABLE_NAME AND NVL(c.LOGGING_PROPERTY, 'LOG') = 'LOG'`,
		"g.OWNER", "g.TABLE_NAME", "", func(rows *sql.Rows) error {
			var owner, name, group, kind, column, always string
			if err := rows.Scan(&owner, &name, &group, &kind, &column, &always); err != nil {
				return err
			}
			t := out[tableKey(owner, name)]
			switch {
			case t == nil:
			case kind == "ALL COLUMN LOGGING":
				t.allCols = true
			case kind == "PRIMARY KEY LOGGING":
				t.allKeys = true
			case kind == "USER LOG GROUP" && always == "ALWAYS":
				if t.groups[group] == nil {
					t.groups[group] = map[string]bool{}
				}
				t.groups[group][column] = true
			}
			return nil
		})
	if err != nil {
		return err
	}
	mark := func(do func(*table)) func(*sql.Rows) error {
		return func(rows *sql.Rows) error {
			var owner, name string
			err := rows.Scan(&owner, &name)
			if t := out[tableKey(owner, name)]; t != nil {
				do(t)
			}
			return err
		}
	}
	err = each("SELECT DISTINCT p.TABLE_OWNER, p.TABLE_NAME FROM ALL_TAB_PARTITIONS p", "p.TABLE_OWNER", "p.TABLE_NAME", " AND p.LOGGING = 'NO'", mark(func(t *table) { t.unlogged = true }))
	if err != nil {
		return err
	}
	return each("SELECT DISTINCT c.OWNER, c.TABLE_NAME FROM ALL_CONSTRAINTS c", "c.OWNER", "c.TABLE_NAME", " AND c.CONSTRAINT_TYPE = 'R' AND c.DELETE_RULE = 'CASCADE'", mark(func(t *table) { t.cascades = true }))
}

func tableKey(schema, name string) string { return schema + "\x1f" + name }

// look is what tells that a table has changed.
type look struct {
	id      int64
	changed string
	fresh   bool // it changed a moment ago, and might again within the same second
}

// glance returns a look at every table of these schemas.
func (s *source) glance(ctx context.Context, schemas []string) (map[string]look, error) {
	out := map[string]look{}
	for _, schema := range schemas {
		rows, err := s.data.QueryContext(ctx, `SELECT OBJECT_NAME, OBJECT_ID, TO_CHAR(LAST_DDL_TIME, 'YYYY-MM-DD HH24:MI:SS'), CASE WHEN LAST_DDL_TIME > SYSDATE - 5 / 86400 THEN 1 ELSE 0 END
FROM ALL_OBJECTS WHERE OWNER = :1 AND OBJECT_TYPE = 'TABLE'`, schema)
		if err != nil {
			return nil, explain(err)
		}
		for rows.Next() {
			var name string
			var l look
			var fresh int
			if err := rows.Scan(&name, &l.id, &l.changed, &fresh); err != nil {
				rows.Close()
				return nil, explain(err)
			}
			l.fresh = fresh == 1
			out[tableKey(schema, name)] = l
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, explain(err)
		}
	}
	return out, nil
}

// Discover lists the tables that can be copied.
func (s *source) Discover(ctx context.Context) ([]connect.Table, error) {
	found, err := s.tables(ctx, "", "")
	if err != nil {
		return nil, err
	}
	var out []connect.Table
	for _, t := range found {
		if t.problem == "" && len(t.keys) > 0 {
			out = append(out, t.describe()) // Read explains what is still missing, such as logging
		}
	}
	slices.SortFunc(out, func(a, b connect.Table) int {
		return strings.Compare(tableKey(a.Schema, a.Name), tableKey(b.Schema, b.Name))
	})
	return out, nil
}
