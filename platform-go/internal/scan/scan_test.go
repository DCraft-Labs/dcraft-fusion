package scan

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/api/option"

	"dcraft/platform/internal/upkeep"
)

const canary = "canary-value-55"

func text(t *testing.T, r *Report) string {
	t.Helper()
	var b bytes.Buffer
	if err := r.HTML(&b); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), canary) {
		t.Error("the page shows a value")
	}
	if strings.Contains(b.String(), "<script") || strings.Contains(b.String(), "src=") {
		t.Error("the page must load nothing")
	}
	return b.String()
}

func has(t *testing.T, page string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(page, w) {
			t.Errorf("the page does not say %q", w)
		}
	}
}

func TestHistoryFile(t *testing.T) {
	h := &History{Engine: "snowflake", Unit: "credits", Price: 2}
	err := h.HistoryFile(strings.NewReader("Time,User,Query,Bytes,Units,Failed\n" +
		"2026-12-01T10:30:00Z,a,select x from t where name = '" + canary + "',100,1,false\n" +
		"2026-12-01T10:00:00Z,a,select x from t where name = '" + canary + "',100,1,false\n" +
		"2026-12-01T10:40:00Z,b,select x from t where name = 'other',100,2,false\n" +
		"2026-12-01T13:00:00Z,a,select x from t where name = 'other',100,2,false\n" +
		"2026-12-01T14:00:00Z,b,select * from big,2000000000,4,FALSE\n" +
		"2026-12-01T15:00:00Z,b,select broken,0,,true\n"))
	if err != nil {
		t.Fatal(err)
	}
	page := text(t, h.Report("a file"))
	has(t, page, "1 query ran again within an hour", "1.00 credits (2.00 USD)", "1 query with SELECT * read more than 1 GB", "1 query failed", "The use of 1 query is not known", "select x from t where name = ?")
	if h.shapes["select x from t where name = ?"].n != 4 {
		t.Error("queries that differ in values must be one line")
	}
}

func TestHistoryFilesThatAreWrong(t *testing.T) {
	for _, in := range []string{"", "a,b\n1,2\n", "time,query\nyesterday," + canary + "\n", "time,query,bytes\n2026-12-01T10:00:00Z,q," + canary + "\n", "time,query\n2026-12-01T10:00:00Z,\"" + canary + "\n"} {
		if err := (&History{}).HistoryFile(strings.NewReader(in)); err == nil || strings.Contains(err.Error(), canary) {
			t.Errorf("wrong answer for a wrong file: %t", err == nil)
		}
	}
	empty := &History{Unit: "credits"}
	if err := empty.HistoryFile(strings.NewReader("time,query\n")); err != nil {
		t.Fatal(err)
	}
	has(t, text(t, empty.Report("f")), "There is no query in this time")
}

func TestLogOfPostgres(t *testing.T) {
	now, idle, safe := time.Now(), time.Now().Add(-72*time.Hour), int64(5<<30)
	w := &wal{version: 170002, level: "logical", max: 1 << 30, slotLimit: -1, size: 40 << 30, segments: 2560, archiveFailing: true, archiveFailed: 7, prepared: 2, longest: 3 * time.Hour,
		slots: []slot{{name: "old", kind: "logical", held: 30 << 30, idle: &idle}, {name: "gone", status: "lost"}, {name: "ok", active: true, safe: &safe}}}
	r := &Report{}
	w.judge(r, now)
	page := text(t, r)
	has(t, page, "Nobody has read from the slot old for 3 days, and it keeps 30.0 GB of log", "The slot gone has lost its place", "Slots may keep log without a limit", "failed 7 times", "2 prepared transactions wait", "open for 3 hours")
	r = &Report{}
	(&wal{version: 160000, size: -1, max: 1}).judge(r, now)
	if page = text(t, r); strings.Contains(page, ">fine<") {
		t.Error("what could not be seen is not fine")
	}
}

func TestCatalogFindings(t *testing.T) {
	r := &Report{}
	Iceberg{Type: "rest"}.judge(r, []measured{
		{"s.a", &upkeep.Health{Bytes: 100 << 20, DataFiles: 50, SmallFiles: 40, SmallBytes: 90 << 20, OldBytes: 300 << 20, OldFiles: 3, UnusedBytes: 7 << 20, UnusedFiles: 2, Versions: 900}},
		{"s.b", &upkeep.Health{NoFiles: "no rights"}}}, 5, [][]string{{"s.c", "broken"}})
	has(t, text(t, r), "40 of 50 files are small", "7.0 MB in 2 files are used by no version", "300.0 MB in 3 files are only there for old versions", "1 table with more than 500 versions: s.a",
		"could not be counted", "Only 3 of 5 tables", "no rights", "broken")
	r = &Report{}
	Iceberg{}.judge(r, nil, 1, [][]string{{"s.c", "broken"}})
	if strings.Contains(text(t, r), ">fine<") {
		t.Error("nothing was read, so nothing is fine")
	}
}

// A database/sql driver that answers like Snowflake. Its columns follow QUERY_HISTORY in Snowflake's documentation.
type fakeSnowflake struct{ asked []string }

func (f *fakeSnowflake) Connect(context.Context) (driver.Conn, error) { return f, nil }
func (f *fakeSnowflake) Driver() driver.Driver                        { return nil }
func (f *fakeSnowflake) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("not used") }
func (f *fakeSnowflake) Close() error                                 { return nil }
func (f *fakeSnowflake) Begin() (driver.Tx, error)                    { return nil, errors.New("a scan only reads") }
func (f *fakeSnowflake) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	f.asked = append(f.asked, q)
	if strings.Contains(q, "warehouse_metering_history") {
		return &rows{names: 1, left: [][]driver.Value{{12.5}}}, nil
	}
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	return &rows{names: 7, left: [][]driver.Value{{at, "ann", "select a from t where b = '" + canary + "'", 1.5, int64(10), 0.5, false}, {at.Add(time.Minute), "bob", "drop", 0.1, int64(0), nil, true}}}, nil
}

type rows struct {
	names int
	left  [][]driver.Value
}

func (r *rows) Columns() []string { return make([]string, r.names) }
func (r *rows) Close() error      { return nil }
func (r *rows) Next(into []driver.Value) error {
	if len(r.left) == 0 {
		return io.EOF
	}
	copy(into, r.left[0])
	r.left = r.left[1:]
	return nil
}

func TestSnowflake(t *testing.T) {
	fake, h := &fakeSnowflake{}, &History{Engine: "snowflake", Unit: "credits"}
	if err := readSnowflake(context.Background(), sql.OpenDB(fake), 7, h); err != nil {
		t.Fatal(err)
	}
	has(t, text(t, h.Report("x")), "12.50 credits went to warehouses that ran and did nothing", "1 query failed", "select a from t where b = ?")
	for _, q := range fake.asked {
		if !strings.HasPrefix(q, "SELECT") {
			t.Error("a scan only reads")
		}
	}
	if _, err := (Snowflake{Key: canary}).open(); err == nil || strings.Contains(err.Error(), canary) {
		t.Error("a wrong key must be refused without showing it")
	}
}

func TestBigQuery(t *testing.T) {
	var asked map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_ = json.NewDecoder(r.Body).Decode(&asked)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"kind":"bigquery#queryResponse","jobComplete":true,"totalRows":"2","jobReference":{"projectId":"p-1","jobId":"j","location":"eu"},
			"schema":{"fields":[{"name":"start_time","type":"TIMESTAMP"},{"name":"who","type":"STRING"},{"name":"text","type":"STRING"},{"name":"seconds","type":"FLOAT"},
			{"name":"bytes","type":"INTEGER"},{"name":"billed","type":"INTEGER"},{"name":"failed","type":"BOOLEAN"}]},
			"rows":[{"f":[{"v":"1764583200000000"},{"v":"ann@example.com"},{"v":"SELECT a FROM t WHERE b = '`+canary+`'"},{"v":"1.5"},{"v":"1099511627776"},{"v":"1099511627776"},{"v":"false"}]},
			{"f":[{"v":"1764583260000000"},{"v":null},{"v":"SELECT 1"},{"v":"1.5"},{"v":"0"},{"v":null},{"v":"true"}]}]}`)
	}))
	defer srv.Close()
	r, err := BigQuery{Project: "p-1", Region: "EU", options: []option.ClientOption{option.WithEndpoint(srv.URL), option.WithoutAuthentication()}}.Scan(context.Background(), 7, 6.25)
	if err != nil {
		t.Fatal(err)
	}
	has(t, text(t, r), "1.00 TB billed (6.25 USD)", "1 query failed", "The use of 1 query is not known")
	if q, _ := asked["query"].(string); !strings.Contains(q, "`region-eu`.INFORMATION_SCHEMA.JOBS_BY_PROJECT") {
		t.Error(q)
	}
	if _, err := (BigQuery{Project: "p", Region: "eu`.x"}).Scan(context.Background(), 1, 0); err == nil {
		t.Error("the region goes into the question, so its form must be checked")
	}
}
