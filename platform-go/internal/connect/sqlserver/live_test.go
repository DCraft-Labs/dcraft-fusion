package sqlserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	_ "dcraft/platform/internal/connect/localtest"
	"dcraft/platform/internal/connect/sqlserver/copytest"
)

// These tests need a SQL Server with SQL Server Agent, a database with CDC enabled and a db_owner:
// CONNECT_TEST_SQLSERVER=<JSON file with the settings> CONNECT_TEST_REDIS=redis://localhost:6379/9
// "reader" in the file names a login with the same password and only the rights from the needs text.

type lab struct {
	*testing.T
	s  *source
	db *sql.DB
}

func newLab(t *testing.T) (*lab, map[string]any) {
	settings := copytest.Settings(t, "CONNECT_TEST_SQLSERVER")
	src, err := open(context.Background(), connect.Settings(settings))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { src.Close() })
	reader := maps.Clone(settings)
	reader["owner"] = settings["username"]
	if name, ok := settings["reader"]; ok {
		reader["username"] = name
	}
	return &lab{T: t, s: src.(*source), db: src.(*source).db}, reader
}

func (l *lab) do(statements ...string) {
	l.Helper()
	for _, q := range statements {
		if _, err := l.db.Exec(q); err != nil {
			l.Fatalf("%s: %v", q, err)
		}
	}
}

func (l *lab) fresh(name, columns string) {
	l.Helper()
	l.db.Exec("EXEC sys.sp_cdc_disable_table @source_schema=N'dbo', @source_name=N'" + name + "', @capture_instance=N'all'")
	l.do("DROP TABLE IF EXISTS dbo."+name, "CREATE TABLE dbo."+name+"("+columns+")")
	l.capture(name, "dbo_"+name)
}

func (l *lab) capture(name, instance string) {
	l.Helper()
	l.do("EXEC sys.sp_cdc_enable_table @source_schema=N'dbo', @source_name=N'" + name + "', @role_name=NULL, @supports_net_changes=0, @capture_instance=N'" + instance + "'")
}

// rows reads the table straight from the source, with the same conversions.
func (l *lab) rows(name string) func() map[string]any {
	return func() map[string]any {
		all, err := l.s.tables(context.Background(), 0)
		if err != nil {
			l.Fatal(err)
		}
		out := map[string]any{}
		for _, t := range all {
			if t.name != name {
				continue
			}
			cols, _ := t.copied(&t.instances[0])
			query, _ := pageQuery(t, cols, nil)
			rows, err := l.db.Query(strings.Replace(query, "TOP (5000) ", "", 1))
			if err != nil {
				l.Fatal(err)
			}
			defer rows.Close()
			scan, err := newScanner(rows, cols, 0)
			if err != nil {
				l.Fatal(err)
			}
			for rows.Next() {
				row, _, err := scan.next()
				if err != nil {
					l.Fatal(err)
				}
				key := map[string]any{}
				for _, k := range t.keys {
					key[k] = row[k]
				}
				raw, _ := json.Marshal(key)
				out[string(raw)] = row
			}
		}
		return out
	}
}

func TestLiveTypes(t *testing.T) {
	l, settings := newLab(t)
	l.fresh("types", `k1 decimal(38,10) NOT NULL, k2 nvarchar(20) NOT NULL, k3 datetime NOT NULL, k4 varbinary(8) NOT NULL,
b bit, ti tinyint, si smallint, i int, bi bigint, n numeric(38,0), m money, sm smallmoney, f float, r real, d date, t time(7), dt datetime, sd smalldatetime,
d2 datetime2(7), o datetimeoffset(7), c char(5), v varchar(max), nv nvarchar(max), tx text, x xml, u uniqueidentifier, bn binary(4), vb varbinary(max), im image,
h hierarchyid, g geography, sv sql_variant, rv rowversion, calc AS (i * 2), CONSTRAINT types_pk PRIMARY KEY (k1, k2, k3, k4)`)
	full := `INSERT dbo.types(k1,k2,k3,k4,b,ti,si,i,bi,n,m,sm,f,r,d,t,dt,sd,d2,o,c,v,nv,tx,x,u,bn,vb,im,h,g,sv) VALUES
(%s, N'%s', '2026-12-24T10:15:30.%s', 0x00FF, 1, 255, -32768, 2147483647, 9223372036854775807, 99999999999999999999999999999999999999, -922337203685477.5808, 0.0001, 0.1, 0.1,
'0001-01-01', '23:59:59.1234567', '2026-12-24T10:15:30.997', '2026-12-24T10:15:00', '9999-12-31T23:59:59.9999999', '2026-12-24T10:15:30.1234567+05:30', 'ab', 'x', N'日本語 😀',
'text', '<a>1</a>', '6F9619FF-8B86-D011-B42D-00C04FC964FF', 0x01020304, 0xDEADBEEF, 0x00, '/1/2/', geography::STGeomFromText('POINT(1 2 3)', 4326), %s)`
	l.do(fmt.Sprintf(full, "1234567890123456789012345678.0123456789", "é", "003", "CONVERT(float, 0.1)"),
		fmt.Sprintf(full, "1234567890123456789012345678.0123456789", "é", "007", "CONVERT(datetime2, '2026-12-24T10:15:30.1234567')"),
		fmt.Sprintf(full, "-0.0000000001", "Z", "997", "0xAB"),
		"INSERT dbo.types(k1,k2,k3,k4) VALUES (5, N'', '1753-01-01', 0x)")
	c := &copytest.Copy{T: t, Kind: "sqlserver", Settings: settings, Tables: []string{"dbo.types"}}
	c.Start()
	c.Expect("dbo.types", 40*time.Second, l.rows("types"))
	l.do(fmt.Sprintf(full, "7", "new", "120", "CONVERT(money, 1.2345)"), "UPDATE dbo.types SET i = 3 WHERE k1 = 5", "UPDATE dbo.types SET k2 = N'ü' WHERE k1 < 0", "UPDATE dbo.types SET sv = CONVERT(datetimeoffset, '2026-12-24T10:15:30+05:30') WHERE k1 = 5")
	c.Expect("dbo.types", 40*time.Second, l.rows("types"))
	for _, row := range c.Rows("dbo.types") {
		if one := row.(map[string]any); one["k2"] == "new" {
			for col, want := range map[string]string{"k1": "7.0000000000", "n": strings.Repeat("9", 38), "m": "-922337203685477.5808", "d2": "9999-12-31T23:59:59.9999999", "o": "2026-12-24T04:45:30.1234567Z",
				"bi": "9223372036854775807", "sv": "1.2345", "h": "/1/2/", "u": "6F9619FF-8B86-D011-B42D-00C04FC964FF", "vb": "3q2+7w==", "nv": "日本語 😀", "t": "23:59:59.1234567", "dt": "2026-12-24T10:15:30.997"} {
				if got := fmt.Sprint(one[col]); got != want {
					t.Errorf("%s is %s, not %s", col, got, want)
				}
			}
		}
	}
}

// The first load runs while rows change, keys move, and the source is stopped again and again.
func TestLiveChanges(t *testing.T) {
	l, settings := newLab(t)
	l.fresh("heap", "id int NOT NULL PRIMARY KEY NONCLUSTERED, v varchar(40), big nvarchar(max)")
	l.fresh("pair", "a int NOT NULL, b varchar(20) COLLATE Latin1_General_CI_AS NOT NULL, v int, PRIMARY KEY (a, b)")
	l.do("INSERT dbo.heap SELECT TOP (20000) ROW_NUMBER() OVER (ORDER BY (SELECT 1)) * 10, 'first', REPLICATE(N'x', 50) FROM sys.all_columns a CROSS JOIN sys.all_columns b",
		"INSERT dbo.pair SELECT id / 1000, CONVERT(varchar(20), id), 0 FROM dbo.heap")
	c := &copytest.Copy{T: t, Kind: "sqlserver", Settings: settings, Tables: []string{"dbo.heap", "dbo.pair"}}
	c.Start()
	for i := range 120 {
		id := rand.IntN(200) * 1000
		switch rand.IntN(7) {
		case 0:
			l.do("UPDATE dbo.heap SET id = id + 10 WHERE id > 190000") // moves keys over each other
		case 1:
			l.do(fmt.Sprintf("DELETE dbo.heap WHERE id BETWEEN %d AND %d", id, id+50))
		case 2:
			l.do(fmt.Sprintf("BEGIN TRAN; UPDATE dbo.heap SET v = 'a' WHERE id = %d; DELETE dbo.heap WHERE id = %d; INSERT dbo.heap VALUES (%d, 'again', NULL); COMMIT", id, id, id))
		case 3:
			l.do(fmt.Sprintf("BEGIN TRAN; UPDATE dbo.heap SET v = 'never' WHERE id > %d; ROLLBACK", id))
		case 4:
			l.do(fmt.Sprintf("UPDATE dbo.pair SET b = LOWER(b) + 'x', v = v + 1 WHERE a = %d", rand.IntN(200)))
		case 5:
			l.do(fmt.Sprintf("UPDATE dbo.pair SET a = a + 1000, v = %d WHERE a = %d", i, rand.IntN(200)))
		case 6:
			l.do(fmt.Sprintf("UPDATE dbo.heap SET big = REPLICATE(CONVERT(nvarchar(max), N'é'), 9000) WHERE id = %d", id))
		}
		if i%30 == 29 {
			c.Stop()
			l.do(fmt.Sprintf("DELETE dbo.heap WHERE id %% 700 = %d", i%7*100))
			c.Resume()
		}
	}
	c.Expect("dbo.heap", time.Minute, l.rows("heap"))
	c.Expect("dbo.pair", time.Minute, l.rows("pair"))
}

func TestLiveNewColumn(t *testing.T) {
	l, settings := newLab(t)
	l.fresh("grow", "id int NOT NULL PRIMARY KEY, v varchar(20), w int")
	l.do("INSERT dbo.grow VALUES (1,'a',1),(2,'b',2),(3,'c',3)")
	c := &copytest.Copy{T: t, Kind: "sqlserver", Settings: settings, Tables: []string{"dbo.grow"}}
	c.Start()
	c.Expect("dbo.grow", 40*time.Second, l.rows("grow"))
	l.do("ALTER TABLE dbo.grow ADD extra int NOT NULL DEFAULT 7", "UPDATE dbo.grow SET v = 'between' WHERE id = 1", "DELETE dbo.grow WHERE id = 3")
	l.capture("grow", "dbo_grow_2")
	l.do("UPDATE dbo.grow SET extra = 8 WHERE id = 2")
	c.Expect("dbo.grow", 40*time.Second, l.rows("grow"))
	l.do("EXEC sys.sp_cdc_disable_table @source_schema=N'dbo', @source_name=N'grow', @capture_instance=N'dbo_grow'",
		"ALTER TABLE dbo.grow ALTER COLUMN w decimal(12,3)", "UPDATE dbo.grow SET w = 1.125 WHERE id = 1", "ALTER TABLE dbo.grow DROP COLUMN v")
	c.Expect("dbo.grow", 40*time.Second, l.rows("grow"))
}

func waitStatus(t *testing.T, c *copytest.Copy, words string) {
	t.Helper()
	for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(300 * time.Millisecond) {
		if strings.Contains(strings.Join(c.Status(), "\n"), words) {
			return
		}
	}
	t.Fatalf("nobody was told about %q: %v", words, c.Status())
}

func TestLiveLostChanges(t *testing.T) {
	l, settings := newLab(t)
	l.fresh("gone", "id int NOT NULL PRIMARY KEY, v int")
	l.do("INSERT dbo.gone VALUES (1,1),(2,2)")
	c := &copytest.Copy{T: t, Kind: "sqlserver", Settings: settings, Tables: []string{"dbo.gone"}}
	c.Start()
	c.Expect("dbo.gone", 40*time.Second, l.rows("gone"))
	c.Stop()
	l.do("DELETE dbo.gone WHERE id = 1", "WAITFOR DELAY '00:00:07'", "UPDATE dbo.gone SET v = 3 WHERE id = 2", "WAITFOR DELAY '00:00:07'")
	l.do("DECLARE @to binary(10) = sys.fn_cdc_get_max_lsn(); EXEC sys.sp_cdc_cleanup_change_table @capture_instance = N'dbo_gone', @low_water_mark = @to")
	c.Resume()
	waitStatus(t, c, "Load this source again")
	c.Reload("now")
	c.Stop()
	c.Resume()
	l.do("INSERT dbo.gone VALUES (9, 9)")
	time.Sleep(12 * time.Second)
	if rows := c.Rows("dbo.gone"); len(rows) < 2 {
		t.Fatalf("the reload did not run: %v", rows)
	}
}

func TestLiveCheck(t *testing.T) {
	l, settings := newLab(t)
	if settings["reader"] == nil {
		t.Skip("the file names no reader")
	}
	l.fresh("checked", "id int NOT NULL PRIMARY KEY")
	name := fmt.Sprint(settings["reader"])
	check := func(want string) {
		t.Helper()
		src, err := open(context.Background(), settings)
		if err != nil {
			t.Fatal(err)
		}
		defer src.Close()
		if err = src.Check(context.Background()); want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("got %v, not %q", err, want)
		}
	}
	check("")
	l.do("REVOKE SELECT ON SCHEMA::cdc TO [" + name + "]")
	check("GRANT SELECT ON SCHEMA::cdc TO [" + name + "]")
	l.do("GRANT SELECT ON SCHEMA::cdc TO [" + name + "]")
	check("")
	l.do("DENY SELECT ON SCHEMA::dbo TO [" + name + "]")
	check("no table is captured yet, or this login may not see any")
	l.do("REVOKE SELECT ON SCHEMA::dbo TO ["+name+"]", "GRANT SELECT ON SCHEMA::dbo TO ["+name+"]")
	check("")
	settings["password"] = "wrong"
	if _, err := open(context.Background(), settings); err == nil || !strings.Contains(err.Error(), "refused the login") {
		t.Errorf("a wrong password gives %v", err)
	}
}

// People are warned before changes are deleted that were not read, so the reader tells how long they are kept.
func TestLiveKept(t *testing.T) {
	l, settings := newLab(t)
	l.fresh("kept", "id int NOT NULL PRIMARY KEY")
	l.do("INSERT dbo.kept VALUES (1)", "EXEC sys.sp_cdc_change_job @job_type = N'cleanup', @retention = 1440")
	for user, want := range map[any]any{settings["owner"]: 86400.0, settings["username"]: nil} {
		mine := maps.Clone(settings)
		if mine["username"] = user; user == nil {
			continue
		}
		c := &copytest.Copy{T: t, Kind: "sqlserver", Settings: mine, Tables: []string{"dbo.kept"}}
		c.Start()
		told := c.Log(60 * time.Second)
		c.Stop()
		if told["kept_seconds"] != want || want == nil && !strings.Contains(fmt.Sprint(told["note"]), "GRANT SELECT ON dbo.cdc_jobs") {
			t.Errorf("%v is told %v", user, told)
		}
		if age := time.Since(time.UnixMilli(int64(told["read_until_ms"].(float64)))); age < -time.Minute || age > time.Hour {
			t.Errorf("read until %v ago", age)
		}
	}
}
