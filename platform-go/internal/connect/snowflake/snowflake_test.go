package snowflake

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	sf "github.com/snowflakedb/gosnowflake/v2"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse/trial"
)

// fake is a session that writes down what it is asked.
type fake struct {
	log  []string
	file string
	fail map[string]error // by the first word of a statement
	have map[string]bool  // tables that are there, with the column ID
}

type list [][]driver.Value

func (l *list) Columns() []string { return []string{"a", "b", "c", "d"} }
func (l *list) Close() error      { return nil }
func (l *list) Next(to []driver.Value) error {
	if len(*l) == 0 {
		return io.EOF
	}
	copy(to, (*l)[0])
	*l = (*l)[1:]
	return nil
}

func (f *fake) QueryContext(_ context.Context, s string, args []driver.NamedValue) (driver.Rows, error) {
	out := &list{}
	if name := args[1].Value.(string); f.have[name] {
		*out = append(*out, []driver.Value{"ID", "NUMBER", int64(19), int64(0)})
	}
	return out, f.did("SELECT")
}

func (f *fake) Connect(context.Context) (driver.Conn, error) { return f, nil }
func (f *fake) Driver() driver.Driver                        { return nil }
func (f *fake) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("not used") }
func (f *fake) Close() error                                 { return nil }
func (f *fake) Begin() (driver.Tx, error)                    { return f, f.did("BEGIN") }
func (f *fake) Commit() error                                { return f.did("COMMIT") }
func (f *fake) Rollback() error                              { return f.did("ROLLBACK") }
func (f *fake) did(s string) error {
	f.log = append(f.log, s)
	return f.fail[strings.Fields(s)[0]]
}
func (f *fake) ExecContext(_ context.Context, s string, _ []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(3), f.did(s)
}
func (f *fake) UploadStream(_ context.Context, stage, name string, src io.Reader) error {
	b, err := io.ReadAll(src)
	f.file = string(b)
	return errors.Join(err, f.did("UPLOAD "+stage+" "+name))
}

func session(f *fake) *destination {
	return &destination{db: sql.OpenDB(f), database: "DB", noting: map[string]bool{}}
}

func words(log []string) string {
	var out []string
	for _, l := range log {
		out = append(out, strings.Fields(l)[0])
	}
	return strings.Join(out, " ")
}

func small() *connect.Target {
	return &connect.Target{Schema: "dw", Name: "orders", Keys: []string{"id"}, Columns: []connect.Column{{Name: "id", Type: connect.Long},
		{Name: `it"em`, Type: connect.Decimal}, {Name: connect.Misfits, Type: connect.String}}}
}

func TestBatchIsOneTransaction(t *testing.T) {
	f := &fake{}
	d := session(f)
	rows := []connect.Row{{Key: []any{int64(9007199254740993)}, Values: []any{int64(9007199254740993), "0.10", nil}}, {Key: []any{int64(2)}, Delete: true}}
	if err := d.Apply(context.Background(), small(), rows); err != nil {
		t.Fatal(err)
	}
	if got := words(f.log); got != "CREATE UPLOAD BEGIN MERGE COMMIT REMOVE" {
		t.Fatalf("got %s", got)
	}
	want := `MERGE INTO "DB"."DW"."ORDERS" t USING (SELECT TO_NUMBER($1:k0::VARCHAR, 19, 0) AS k0, TO_NUMBER($1:c0::VARCHAR, 19, 0) AS c0, TO_NUMBER($1:c1::VARCHAR, 38, 9) AS c1, ` +
		`$1:c2::VARCHAR AS c2, $1:d::VARCHAR IS NOT NULL AS d FROM @"DB"."DW"."CDC_CONNECT_STAGE"/batch-1.json.gz) s ON t."ID" = s.k0 ` +
		`WHEN MATCHED AND s.d THEN DELETE WHEN MATCHED THEN UPDATE SET t."IT""EM" = s.c1, t."_CDC_MISFITS" = s.c2 ` +
		`WHEN NOT MATCHED AND NOT s.d THEN INSERT ("ID", "IT""EM", "_CDC_MISFITS") VALUES (s.c0, s.c1, s.c2)`
	if f.log[3] != want {
		t.Errorf("got  %s\nwant %s", f.log[3], want)
	}
	if want := `{"c0":"9007199254740993","c1":"0.10","k0":"9007199254740993"}` + "\n" + `{"d":"true","k0":"2"}` + "\n"; f.file != want {
		t.Errorf("the file is %s", f.file)
	}
}

func TestFailureRollsBack(t *testing.T) {
	bad := &sf.SnowflakeError{Number: 100038, SQLState: "22018", Message: "Numeric value 'secret' is not recognized", QueryID: "q1"}
	f := &fake{fail: map[string]error{"MERGE": bad}}
	err := session(f).Apply(context.Background(), small(), []connect.Row{{Key: []any{int64(2)}, Delete: true}})
	if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "q1") {
		t.Fatalf("got %v", err)
	}
	if got := words(f.log); got != "CREATE UPLOAD BEGIN MERGE ROLLBACK REMOVE" {
		t.Fatalf("got %s", got)
	}
	f = &fake{fail: map[string]error{"COMMIT": errors.New("lost")}}
	if session(f).Truncate(context.Background(), small()) == nil {
		t.Fatal("a lost commit is not an error")
	}
	n, err := session(&fake{}).Erase(context.Background(), small(), "ID", []string{"7"})
	if err != nil || n != 3 {
		t.Fatal(n, err)
	}
}

func TestEveryTypeInTheFile(t *testing.T) {
	file, err := lines(trial.Target("s", "t"), []connect.Row{trial.Row(1, "a<b")})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	in := bufio.NewReader(strings.NewReader(string(file)))
	if err := json.NewDecoder(in).Decode(&got); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"k0": "1", "k1": `a'\b`, "c2": "true", "c3": "-7", "c4": "1.5", "c5": "0.1", "c6": "-19.90", "c8": "2026-12-24", "c9": "2026-12-24T10:15:30.123456",
		"c10": "2026-12-24T10:15:30.123456+00:00", "c11": "10:15:30.500000", "c12": "a<b", "c13": "AP8K", "c14": `{"a":{"b":[1,"ü\n"]}}`, "c15": "[1,2]"} {
		if got[k] != want {
			t.Errorf("%s is %q, wanted %q", k, got[k], want)
		}
	}
	if _, there := got["c16"]; there || len(got) != 18 {
		t.Errorf("NULL must be left out: %v", got)
	}
}

func testKey(t *testing.T) string {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func TestSettings(t *testing.T) {
	good := connect.Settings{"account": "MyOrg-Acc.snowflakecomputing.com", "username": "u", "private_key": testKey(t), "warehouse": "w", "database": "d"}
	d, err := open(context.Background(), good)
	if err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	for key, value := range map[string]any{"account": "a/b", "private_key": "-----BEGIN ENCRYPTED PRIVATE KEY-----\nAAAA\n-----END ENCRYPTED PRIVATE KEY-----", "retention_days": 100, "warehouse": ""} {
		s := connect.Settings{}
		for k, v := range good {
			s[k] = v
		}
		if s[key] = value; true {
			if _, err := open(context.Background(), s); err == nil {
				t.Errorf("a wrong %s was accepted", key)
			}
		}
	}
	target := small()
	target.Columns = append(target.Columns, connect.Column{Name: "ID", Type: connect.Long})
	if session(&fake{}).usable(target) == nil {
		t.Error("two columns with the same name in capitals were accepted")
	}
}

// Needs a Snowflake account. The schema CDC_TRIAL is made and dropped in the database.
// CONNECT_TEST_SNOWFLAKE is a file with the settings as JSON.
func TestOnServer(t *testing.T) {
	path := os.Getenv("CONNECT_TEST_SNOWFLAKE")
	if path == "" {
		t.Skip("CONNECT_TEST_SNOWFLAKE is not set")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var s connect.Settings
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal("the settings are not JSON")
	}
	ctx := context.Background()
	again := func() connect.Destination {
		d, err := open(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	d := again().(*destination)
	defer d.Close()
	drop := func() {
		if err := d.exec(ctx, "DROP SCHEMA IF EXISTS "+d.schema(trial.Target("cdc_trial", "x"))); err != nil {
			t.Fatal(err)
		}
	}
	drop()
	defer drop()
	trial.Run(t, again, "cdc_trial", `or"ders`, func(t *testing.T, target *connect.Target) map[string]map[string]string {
		var cols []string
		for _, c := range target.Columns {
			cols = append(cols, "NVL(TO_VARCHAR("+quote(d.name(c.Name))+"), 'NULL')")
		}
		rows, err := d.conn.QueryContext(ctx, "SELECT TO_JSON(ARRAY_CONSTRUCT("+strings.Join(cols, ", ")+")) FROM "+d.table(target))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]map[string]string{}
		for rows.Next() {
			var text string
			var line []string
			if err := errors.Join(rows.Scan(&text), json.Unmarshal([]byte(text), &line)); err != nil {
				t.Fatal(err)
			}
			out[line[0]] = map[string]string{}
			for i, c := range target.Columns {
				out[line[0]][c.Name] = line[i]
			}
		}
		return out
	}, map[string]string{"Part `x": `a'\b`, "ok": "true", "small": "-7", "f": "1.5", "d": "0.1", "price": "-19.90", "big": "1234567890123456789012345678.0123456789",
		"day": "2026-12-24", "at": "2026-12-24 10:15:30.123", "mail": "one", "raw": "00FF0A", "list": "[1,2]", connect.Misfits: "NULL"})
}
