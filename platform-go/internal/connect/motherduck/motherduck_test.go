package motherduck

import (
	"context"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"gocloud.dev/blob"
	"gocloud.dev/blob/fileblob"

	"dcraft/platform/internal/connect"
	_ "dcraft/platform/internal/connect/localtest"
	"dcraft/platform/internal/connect/pausetest"
	"dcraft/platform/internal/connect/staged"
	"dcraft/platform/internal/connect/warehouse/trial"
)

func TestSettings(t *testing.T) {
	good := connect.Settings{"region": "eu-central-1", "database": "dw", "token": "canary-1", "bucket": "b", "access_key_id": "k", "secret_access_key": "canary-2"}
	d, err := open(context.Background(), good)
	if err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	for key, value := range map[string]any{"region": "evil.example.com/", "bucket": "b'c", "token": "", "database": "md:dw", "sign_in": "x"} {
		bad := connect.Settings{}
		for k, v := range good {
			bad[k] = v
		}
		bad[key] = value
		if _, err := open(context.Background(), bad); err == nil || strings.Contains(err.Error(), "canary") {
			t.Errorf("%s = %v: %v", key, value, err)
		}
	}
}

// Needs testdata/endpoint.py with DuckDB 1.4 or newer, which sees the folder CONNECT_TEST_BATCHES as /batches:
// CONNECT_TEST_MOTHERDUCK=5432 (port on this computer). It shows that DuckDB does what the statements should do.
// That MotherDuck's own endpoint takes them, and its sign-in, shows only a real account.
func server(t testing.TB) func() *staged.Destination {
	port, folder := connect.Settings{"port": os.Getenv("CONNECT_TEST_MOTHERDUCK")}.Int("port", 0), os.Getenv("CONNECT_TEST_BATCHES")
	if port == 0 {
		t.Skip("CONNECT_TEST_MOTHERDUCK is not set")
	}
	return func() *staged.Destination {
		files := &staged.Bucket{Name: "b", Open: func() (*blob.Bucket, error) {
			return fileblob.OpenBucket(folder, &fileblob.Options{Metadata: fileblob.MetadataDontWrite, NoTempDir: true})
		}}
		return staged.New(dialect{}, staged.Login{Host: "127.0.0.1", Port: port, Database: "dw", User: "postgres", Password: "x", Plain: true}, files, nil)
	}
}

func rows(t *testing.T, d *staged.Destination, target *connect.Target) map[string]map[string]string {
	ctx, out := context.Background(), map[string]map[string]string{}
	have, err := d.Stored(ctx, strings.ToUpper(target.Schema), target.Name)
	if err != nil {
		t.Fatal(err)
	}
	if have == nil {
		return out
	}
	id := slices.IndexFunc(have.Columns, func(c connect.StoredColumn) bool { return c.Name == "id" })
	err = d.ReadRows(ctx, connect.Reading{Table: have, Columns: have.Columns}, func(v [][]byte) error {
		if out[string(v[id])] != nil {
			t.Errorf("the key %s is there twice", v[id])
		}
		row := map[string]string{}
		for _, c := range target.Columns {
			at := slices.IndexFunc(have.Columns, func(h connect.StoredColumn) bool { return h.Name == d.Named(c.Name) })
			if row[c.Name] = "NULL"; v[at] != nil {
				row[c.Name] = string(v[at])
			}
		}
		out[string(v[id])] = row
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// files counts the batches in the bucket. TestPause kills writers, which leave some.
func files(t *testing.T) int {
	all, err := os.ReadDir(os.Getenv("CONNECT_TEST_BATCHES"))
	if err != nil {
		t.Fatal(err)
	}
	return len(all)
}

func clean(t *testing.T, d *staged.Destination) {
	for _, s := range []string{"cdc_trial", "cdc_pause"} {
		if err := d.Query(context.Background(), "DROP SCHEMA IF EXISTS "+s+" CASCADE", func([][]byte) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOnDuckDB(t *testing.T) {
	open := server(t)
	d, before := open(), files(t)
	defer d.Close()
	clean(t, d)
	trial.Run(t, func() connect.Destination { return open() }, "cdc_trial", "Or`ders", func(t *testing.T, target *connect.Target) map[string]map[string]string { return rows(t, d, target) },
		map[string]string{"Part `x": "a'\\b", "ok": "true", "small": "-7", "f": "1.5", "d": "0.1", "price": "-19.90", "big": "1234567890123456789012345678.0123456789",
			"day": "2026-12-24", "at": "2026-12-24T10:15:30.123456", "atz": "2026-12-24T10:15:30.123456Z", "clock": "10:15:30.5", "mail": "one", "raw": "AP8K",
			"doc": `{"a":{"b":[1,"ü\n"]}}`, "list": "[1,2]", connect.Misfits: "NULL"})

	// Two services that write the same new rows at the same time must not make them twice.
	ctx, target := context.Background(), trial.Target("cdc_trial", "twice")
	if err := d.Prepare(ctx, target); err != nil {
		t.Fatal(err)
	}
	for n := range 10 {
		var both sync.WaitGroup
		for range 2 {
			both.Go(func() {
				one := open()
				defer one.Close()
				for try := 0; ; try++ {
					err := one.Apply(ctx, target, []connect.Row{trial.Row(n, "x")})
					if err == nil {
						return
					}
					if try == 20 || !strings.Contains(err.Error(), "written again") {
						t.Error(err)
						return
					}
				}
			})
		}
		both.Wait()
	}
	if got := rows(t, d, target); len(got) != 10 {
		t.Errorf("there are %d rows", len(got))
	}
	if n := files(t); n != before {
		t.Errorf("%d files are left in the bucket", n-before)
	}
}

func TestPause(t *testing.T) {
	open := server(t)
	connect.RegisterDestination("motherduck_local", func(context.Context, connect.Settings) (connect.Destination, error) { return open(), nil })
	d := open()
	defer d.Close()
	if os.Getenv("PAUSETEST_PLANE") == "" { // not in the writer
		clean(t, d)
	}
	pausetest.Run(t, "motherduck_local", connect.Settings{}, func(t *testing.T, target *connect.Target) map[string]map[string]string { return rows(t, d, target) })
}
