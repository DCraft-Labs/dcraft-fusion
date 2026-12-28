package outside

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/oracle"
	"dcraft/platform/internal/connect/sqlserver"
	"dcraft/platform/internal/proof"
	"dcraft/platform/internal/worker"
)

const patience = 10 * time.Minute // for one erasure or one look at a database

func openDatabase(ctx context.Context, p *place) (system, error) {
	var tunnel io.Closer
	var db *sql.DB
	var err error
	clean := func(err error) error { return err }
	switch p.Kind {
	case "sqlserver":
		db, tunnel, err = sqlserver.Database(ctx, p.Settings)
	case "oracle":
		db, tunnel, err = oracle.Database(ctx, p.Settings)
	case "postgres", "mysql", "mongodb":
		login := &proof.Login{}
		if err := json.Unmarshal(p.Login, login); err != nil {
			return nil, worker.Permanent(errors.New("the login of the place cannot be read"))
		}
		clean = login.Clean
		host, port := login.Address()
		dial := connect.Dial
		opened, err := connect.OpenTunnel(ctx, p.Settings, host, port)
		if err != nil {
			return nil, err
		}
		if tunnel = opened; opened != nil {
			dial = opened.DialContext
		}
		if p.Kind == "mongodb" {
			return openMongo(p, login, dial, tunnel)
		}
		if p.Kind == "mysql" {
			db, err = login.MySQL(dial)
		} else {
			db, err = login.Postgres(dial)
		}
		if err != nil {
			return nil, errors.Join(err, tunnel.Close())
		}
	default:
		return nil, worker.Permanent(fmt.Errorf("nobody can be erased in a source of the type %s. Choose a signed task for its owner instead", p.Kind))
	}
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &sqlSystem{db: db, tunnel: tunnel, place: p, d: dialects[p.Kind], clean: clean}
	return s, nil
}

// dialect is what differs between the SQL databases.
type dialect struct {
	quote   func(string) string
	arg     func(int) string
	text    string // a column as the text people are compared by; %s is the column
	schema  string // the schema of a table that was given without one, as SQL
	prepare []string
	columns string // (schema, table) -> name, type
	refs    string // foreign keys that point to (schema, table) -> name, child schema, child table, child column, parent column, action; in the order of their columns
	rights  string // (schema, table) -> 1 when this account may select and delete
	warn    []warning
	join    bool // the rows to delete are named with JOIN, because a subquery cannot read the table that is changed
	from    bool // DELETE x FROM t AS x instead of DELETE FROM t x
}

// warning is a question about a table. A row in the answer means: stop, or say the text.
type warning struct {
	query string // (schema, table) -> one text for %s
	text  string
	stop  bool
	needs string // why the answer cannot be missing; empty: an error is ignored
}

func ident(open, close string) func(string) string {
	return func(name string) string { return open + strings.ReplaceAll(name, close, close+close) + close }
}

func numbered(prefix string) func(int) string {
	return func(n int) string { return fmt.Sprintf("%s%d", prefix, n) }
}

var dialects = map[string]*dialect{
	"postgres": {
		quote: ident(`"`, `"`), arg: numbered("$"), schema: "current_schema()",
		text:    `lower(btrim(%s::text)) COLLATE "C"`,
		prepare: []string{"SET LOCAL lock_timeout = '10s'", "SET LOCAL statement_timeout = '10min'"},
		columns: `SELECT a.attname, format_type(a.atttypid, a.atttypmod) FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = $2 AND a.attnum > 0 AND NOT a.attisdropped`,
		refs: `SELECT k.conname, n.nspname, c.relname, ca.attname, pa.attname, k.confdeltype::text FROM pg_constraint k
			JOIN pg_class c ON c.oid = k.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace
			JOIN pg_class p ON p.oid = k.confrelid JOIN pg_namespace pn ON pn.oid = p.relnamespace
			CROSS JOIN LATERAL unnest(k.conkey, k.confkey) WITH ORDINALITY AS u(child, parent, at)
			JOIN pg_attribute ca ON ca.attrelid = k.conrelid AND ca.attnum = u.child
			JOIN pg_attribute pa ON pa.attrelid = k.confrelid AND pa.attnum = u.parent
			WHERE k.contype = 'f' AND k.conparentid = 0 AND pn.nspname = $1 AND p.relname = $2 ORDER BY k.oid, u.at`,
		rights: `SELECT 1 WHERE has_table_privilege(format('%I.%I', $1::text, $2::text), 'SELECT') AND has_table_privilege(format('%I.%I', $1::text, $2::text), 'DELETE')`,
		warn: []warning{
			{`SELECT 'x' WHERE row_security_active(format('%I.%I', $1::text, $2::text))`, "This account does not see every row of %[1]s, because row level security applies to it. Give it BYPASSRLS", true,
				"it cannot be told whether row level security hides rows"},
			{`SELECT DISTINCT t.tgname FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace
				WHERE NOT t.tgisinternal AND t.tgtype & 8 = 8 AND n.nspname = $1 AND c.relname = $2`, "%[1]s has the trigger %[2]s, which runs when rows are deleted. Check that it does not copy them to another place", false, ""},
		},
	},
	"mysql": {
		quote: ident("`", "`"), arg: func(int) string { return "?" }, schema: "DATABASE()", join: true,
		text:    "LOWER(TRIM(CONVERT(%s USING utf8mb4))) COLLATE utf8mb4_bin",
		prepare: []string{"SET innodb_lock_wait_timeout = 10"},
		columns: `SELECT COLUMN_NAME, COLUMN_TYPE FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?`,
		refs: `SELECT k.CONSTRAINT_NAME, k.TABLE_SCHEMA, k.TABLE_NAME, k.COLUMN_NAME, k.REFERENCED_COLUMN_NAME, r.DELETE_RULE
			FROM information_schema.KEY_COLUMN_USAGE k JOIN information_schema.REFERENTIAL_CONSTRAINTS r
			ON r.CONSTRAINT_SCHEMA = k.CONSTRAINT_SCHEMA AND r.CONSTRAINT_NAME = k.CONSTRAINT_NAME AND r.TABLE_NAME = k.TABLE_NAME
			WHERE k.REFERENCED_TABLE_SCHEMA = ? AND k.REFERENCED_TABLE_NAME = ? ORDER BY k.TABLE_SCHEMA, k.TABLE_NAME, k.CONSTRAINT_NAME, k.ORDINAL_POSITION`,
		// The account has to see all tables of the database. Otherwise MySQL silently hides the foreign keys of the others.
		rights: `SELECT 1 FROM (SELECT ? AS s, ? AS t) w WHERE (EXISTS (SELECT 1 FROM information_schema.USER_PRIVILEGES WHERE PRIVILEGE_TYPE = 'SELECT')
			OR EXISTS (SELECT 1 FROM information_schema.SCHEMA_PRIVILEGES p WHERE p.PRIVILEGE_TYPE = 'SELECT' AND w.s LIKE p.TABLE_SCHEMA))
			AND (EXISTS (SELECT 1 FROM information_schema.USER_PRIVILEGES WHERE PRIVILEGE_TYPE = 'DELETE')
			OR EXISTS (SELECT 1 FROM information_schema.SCHEMA_PRIVILEGES p WHERE p.PRIVILEGE_TYPE = 'DELETE' AND w.s LIKE p.TABLE_SCHEMA)
			OR EXISTS (SELECT 1 FROM information_schema.TABLE_PRIVILEGES p WHERE p.PRIVILEGE_TYPE = 'DELETE' AND p.TABLE_SCHEMA = w.s AND p.TABLE_NAME = w.t))`,
		warn: []warning{
			{`SELECT 'x' FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND TABLE_TYPE = 'SYSTEM VERSIONED'`, "%[1]s keeps old versions of its rows (system versioning), " +
				"so a deleted row stays in its history. Remove it there yourself (DELETE HISTORY)", true, "it cannot be told whether the table keeps old versions"},
			{`SELECT 'x' FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND ENGINE <> 'InnoDB' AND TABLE_TYPE = 'BASE TABLE'`,
				"%[1]s is not an InnoDB table, so it has no foreign keys and a deletion that stops half way cannot be taken back", false, ""},
			{`SELECT TRIGGER_NAME FROM information_schema.TRIGGERS WHERE EVENT_OBJECT_SCHEMA = ? AND EVENT_OBJECT_TABLE = ? AND EVENT_MANIPULATION = 'DELETE'`,
				"%[1]s has the trigger %[2]s, which runs when rows are deleted. Check that it does not copy them to another place", false, ""},
		},
	},
	"sqlserver": {
		quote: ident("[", "]"), arg: numbered("@p"), schema: "SCHEMA_NAME()", from: true,
		text:    "LOWER(LTRIM(RTRIM(CONVERT(nvarchar(4000), %s)))) COLLATE Latin1_General_100_BIN2",
		prepare: []string{"SET LOCK_TIMEOUT 10000", "SET XACT_ABORT ON"},
		columns: `SELECT c.name, TYPE_NAME(c.system_type_id) FROM sys.columns c WHERE c.object_id = OBJECT_ID(QUOTENAME(@p1) + '.' + QUOTENAME(@p2))`,
		refs: `SELECT k.name, SCHEMA_NAME(c.schema_id), c.name, cc.name, pc.name, k.delete_referential_action_desc FROM sys.foreign_keys k
			JOIN sys.tables c ON c.object_id = k.parent_object_id JOIN sys.foreign_key_columns u ON u.constraint_object_id = k.object_id
			JOIN sys.columns cc ON cc.object_id = u.parent_object_id AND cc.column_id = u.parent_column_id
			JOIN sys.columns pc ON pc.object_id = u.referenced_object_id AND pc.column_id = u.referenced_column_id
			WHERE k.referenced_object_id = OBJECT_ID(QUOTENAME(@p1) + '.' + QUOTENAME(@p2)) ORDER BY k.object_id, u.constraint_column_id`,
		// Without VIEW DEFINITION SQL Server silently hides the foreign keys of tables this account may not read.
		rights: `SELECT 1 WHERE HAS_PERMS_BY_NAME(QUOTENAME(@p1) + '.' + QUOTENAME(@p2), 'OBJECT', 'SELECT') = 1 AND HAS_PERMS_BY_NAME(QUOTENAME(@p1) + '.' + QUOTENAME(@p2), 'OBJECT', 'DELETE') = 1
			AND HAS_PERMS_BY_NAME(DB_NAME(), 'DATABASE', 'VIEW DEFINITION') = 1`,
		warn: []warning{
			{`SELECT OBJECT_NAME(history_table_id) FROM sys.tables WHERE temporal_type = 2 AND object_id = OBJECT_ID(QUOTENAME(@p1) + '.' + QUOTENAME(@p2))`,
				"%[1]s keeps old versions of its rows in %[2]s (system versioning), so a deleted row stays there. Remove it there yourself", true, "it cannot be told whether the table keeps old versions"},
			{`SELECT TOP 1 'x' FROM sys.security_predicates p JOIN sys.security_policies s ON s.object_id = p.object_id AND s.is_enabled = 1
				WHERE p.target_object_id = OBJECT_ID(QUOTENAME(@p1) + '.' + QUOTENAME(@p2))`,
				"A security policy filters the rows of %[1]s, so this account may not see all of them. Take it out of the policy, or choose a signed task for the owner", true,
				"it cannot be told whether a security policy hides rows"},
			{`SELECT t.name FROM sys.triggers t JOIN sys.trigger_events e ON e.object_id = t.object_id AND e.type_desc = 'DELETE' WHERE t.is_disabled = 0 AND t.parent_id = OBJECT_ID(QUOTENAME(@p1) + '.' + QUOTENAME(@p2))`,
				"%[1]s has the trigger %[2]s, which runs when rows are deleted. Check that it does not copy them to another place", false, ""},
		},
	},
	"oracle": {
		quote: ident(`"`, `"`), arg: numbered(":"), schema: "SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA')",
		text:    "LOWER(TRIM(TO_CHAR(%s)))",
		columns: `SELECT COLUMN_NAME, DATA_TYPE FROM ALL_TAB_COLUMNS WHERE OWNER = :1 AND TABLE_NAME = :2`,
		// ALL_CONSTRAINTS would hide the foreign keys of tables this account may not read.
		refs: `SELECT k.CONSTRAINT_NAME, k.OWNER, k.TABLE_NAME, cc.COLUMN_NAME, pc.COLUMN_NAME, k.DELETE_RULE FROM SYS.DBA_CONSTRAINTS k
			JOIN SYS.DBA_CONSTRAINTS p ON p.OWNER = k.R_OWNER AND p.CONSTRAINT_NAME = k.R_CONSTRAINT_NAME
			JOIN SYS.DBA_CONS_COLUMNS cc ON cc.OWNER = k.OWNER AND cc.CONSTRAINT_NAME = k.CONSTRAINT_NAME
			JOIN SYS.DBA_CONS_COLUMNS pc ON pc.OWNER = p.OWNER AND pc.CONSTRAINT_NAME = p.CONSTRAINT_NAME AND pc.POSITION = cc.POSITION
			WHERE k.CONSTRAINT_TYPE = 'R' AND k.STATUS = 'ENABLED' AND p.OWNER = :1 AND p.TABLE_NAME = :2 ORDER BY k.OWNER, k.CONSTRAINT_NAME, cc.POSITION`,
		warn: []warning{
			{`SELECT POLICY_NAME FROM SYS.DBA_POLICIES WHERE OBJECT_OWNER = :1 AND OBJECT_NAME = :2 AND ENABLE = 'YES' AND ROWNUM = 1`,
				"The policy %[2]s filters the rows of %[1]s, so this account may not see all of them. Drop the policy for this account, or choose a signed task for the owner", true,
				"grant SELECT on SYS.DBA_POLICIES, otherwise it cannot be told whether a policy hides rows"},
			{`SELECT TRIGGER_NAME FROM SYS.DBA_TRIGGERS WHERE TABLE_OWNER = :1 AND TABLE_NAME = :2 AND STATUS = 'ENABLED' AND TRIGGERING_EVENT LIKE '%DELETE%'`,
				"%[1]s has the trigger %[2]s, which runs when rows are deleted. Check that it does not copy them to another place", false, ""},
		},
	},
}
