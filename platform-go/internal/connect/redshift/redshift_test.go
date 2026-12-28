package redshift

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"gocloud.dev/blob"
	"gocloud.dev/blob/fileblob"

	"dcraft/platform/internal/connect"
	_ "dcraft/platform/internal/connect/localtest"
	"dcraft/platform/internal/connect/pausetest"
	"dcraft/platform/internal/connect/staged"
	"dcraft/platform/internal/connect/warehouse/trial"
)

// The parts that the test below cannot run on PostgreSQL. They follow
// https://docs.aws.amazon.com/redshift/latest/dg/r_COPY.html, r_MERGE.html and r_LOCK.html.
func TestStatements(t *testing.T) {
	h := dialect{role: "arn:aws:iam::123456789012:role/copy", region: "eu-central-1"}
	target := &connect.Target{Schema: "DW", Name: "Orders", Keys: []string{"Id"}, Columns: []connect.Column{{Name: "Id", Type: connect.Long}, {Name: "doc", Type: connect.Struct}}}
	before, from, _ := h.Load(target, "s3://b/f/batch-1.json.gz")
	got := append(append([]string{h.Lock(target)}, before...), h.Merge(target, `"dw"."orders"`, from)...)
	want := []string{
		`LOCK TABLE "dw"."orders__cdc_lock"`,
		`CREATE TEMP TABLE cdc_connect_batch (d VARCHAR(4), k0 VARCHAR(65535), c0 VARCHAR(65535), c1 SUPER)`,
		`COPY cdc_connect_batch FROM 's3://b/f/batch-1.json.gz' IAM_ROLE 'arn:aws:iam::123456789012:role/copy' REGION 'eu-central-1' FORMAT AS JSON 'auto' GZIP COMPUPDATE OFF STATUPDATE OFF`,
		`DELETE FROM "dw"."orders" USING cdc_connect_batch WHERE cdc_connect_batch.d IS NOT NULL AND "orders"."id" = CAST(cdc_connect_batch.k0 AS BIGINT)`,
		`MERGE INTO "dw"."orders" USING (SELECT CAST(k0 AS BIGINT) AS k0, CAST(c0 AS BIGINT) AS c0, c1 AS c1, d IS NOT NULL AS gone FROM cdc_connect_batch WHERE d IS NULL) AS cdc_new ON "orders"."id" = cdc_new.k0` +
			` WHEN MATCHED THEN UPDATE SET "doc" = cdc_new.c1 WHEN NOT MATCHED THEN INSERT ("id", "doc") VALUES (cdc_new.c0, cdc_new.c1)`,
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got  %s\nwant %s", got[i], want[i])
		}
	}
	if s := (dialect{region: "eu-central-1"}).copy("s3://b/x"); !strings.Contains(s, " IAM_ROLE default ") {
		t.Error(s)
	}
	target.Columns[1].Name = "OID"
	if h.Usable(target) == nil {
		t.Error("a system column was accepted")
	}
}

func TestSettings(t *testing.T) {
	good := connect.Settings{"host": "x.abc.eu-central-1.redshift.amazonaws.com", "database": "dev", "username": "u", "password": "canary-1", "bucket": "b", "region": "eu-central-1",
		"access_key_id": "k", "secret_access_key": "canary-2"}
	d, err := open(context.Background(), good)
	if err != nil {
		t.Fatal(err)
	}
	_ = d.Close()
	for key, value := range map[string]any{"region": "us-east-1", "copy_role": "arn:aws:iam::1:role/x' x", "bucket": "b'c", "folder": "a/../b", "port": 70000, "secret_access_key": "", "host": ""} {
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

func TestErrors(t *testing.T) {
	for text, bad := range map[string]bool{"Load into table 'cdc_connect_batch' failed.  Check 'stl_load_errors' system table for details.": true,
		"S3ServiceException:Access Denied,Status 403": false, "User arn:aws:redshift:x is not authorized to assume IAM Role y": false} {
		if why, row := (dialect{}).Batch(&pgconn.PgError{Code: "XX000", Message: text}); why == "" || row != bad {
			t.Errorf("%s: %q %v", text, why, row)
		}
	}
}

// onPostgres is the dialect with a COPY that PostgreSQL knows. It reads the same file.
type onPostgres struct{ dialect }

func (h onPostgres) Load(t *connect.Target, address string) ([]string, string, []string) {
	before, from, after := h.dialect.Load(t, address)
	file := address[strings.LastIndex(address, "/")+1:]
	before[1] = "CREATE TEMP TABLE raw_batch (line text) ON COMMIT DROP; COPY raw_batch FROM PROGRAM 'gunzip -c /batches/" + file + "' (FORMAT csv, DELIMITER E'\\x01', QUOTE E'\\x02');" +
		"INSERT INTO " + from + " SELECT r.* FROM raw_batch, json_populate_record(NULL::" + from + ", line::json) r"
	return before, from, after
}

// Text calls json_text, because JSON_SERIALIZE of PostgreSQL is another function.
func (h onPostgres) Text(c connect.StoredColumn) string {
	return strings.ReplaceAll(h.dialect.Text(c), "JSON_SERIALIZE(", "json_text(")
}

// What PostgreSQL lacks of Redshift.
const lacking = `
DROP SCHEMA IF EXISTS cdc_trial CASCADE; DROP SCHEMA IF EXISTS cdc_pause CASCADE;
DO $$ BEGIN CREATE DOMAIN super AS jsonb; CREATE DOMAIN varbyte AS bytea; EXCEPTION WHEN duplicate_object THEN NULL; END $$;
CREATE OR REPLACE FUNCTION sha2(text, int) RETURNS text LANGUAGE sql AS $$ SELECT encode(sha256(convert_to($1, 'UTF8')), 'hex') $$;
CREATE OR REPLACE FUNCTION to_varbyte(text, text) RETURNS varbyte LANGUAGE sql AS $$ SELECT decode($1, $2)::varbyte $$;
CREATE OR REPLACE FUNCTION from_varbyte(varbyte, text) RETURNS text LANGUAGE sql AS $$ SELECT encode($1, $2) $$;
CREATE OR REPLACE FUNCTION json_text(super) RETURNS text LANGUAGE sql AS $$ SELECT coalesce($1::text, 'null') $$;
CREATE OR REPLACE VIEW svv_columns AS SELECT table_schema::text, table_name::text, column_name::text, coalesce(domain_name, data_type)::text AS data_type, numeric_precision, numeric_scale, ordinal_position FROM information_schema.columns`

// Needs a PostgreSQL 15 or newer that sees the folder CONNECT_TEST_BATCHES as /batches, and may be used by nobody else:
// CONNECT_TEST_REDSHIFT_PG=5439 (port on this computer, user postgres, password postgres). It shows that the
// statements do what they should; that Redshift takes them shows only a real one.
func server(t *testing.T) func() *staged.Destination {
	port, folder := connect.Settings{"port": os.Getenv("CONNECT_TEST_REDSHIFT_PG")}.Int("port", 0), os.Getenv("CONNECT_TEST_BATCHES")
	if port == 0 {
		t.Skip("CONNECT_TEST_REDSHIFT_PG is not set")
	}
	return func() *staged.Destination {
		files := &staged.Bucket{Name: "b", Open: func() (*blob.Bucket, error) {
			return fileblob.OpenBucket(folder, &fileblob.Options{Metadata: fileblob.MetadataDontWrite, NoTempDir: true})
		}}
		return build(staged.Login{Host: "127.0.0.1", Port: port, Database: "postgres", User: "postgres", Password: "postgres", Plain: true}, files, onPostgres{dialect{region: "eu-central-1"}})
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
		for i, c := range target.Columns {
			at := slices.IndexFunc(have.Columns, func(h connect.StoredColumn) bool { return h.Name == d.Named(c.Name) })
			if row[c.Name] = "NULL"; v[at] != nil {
				row[target.Columns[i].Name] = string(v[at])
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
	if err := d.Query(context.Background(), lacking, func([][]byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestOnPostgres(t *testing.T) {
	open := server(t)
	d, before := open(), files(t)
	defer d.Close()
	clean(t, d)
	trial.Run(t, func() connect.Destination { return open() }, "cdc_trial", "Or`ders", func(t *testing.T, target *connect.Target) map[string]map[string]string { return rows(t, d, target) },
		map[string]string{"Part `x": "a'\\b", "ok": "true", "small": "-7", "f": "1.5", "d": "0.1", "price": "-19.90", "big": "1234567890123456789012345678.0123456789",
			"day": "2026-12-24", "at": "2026-12-24T10:15:30.123456", "atz": "2026-12-24T10:15:30.123456Z", "clock": "10:15:30.5", "mail": "one", "raw": "AP8K",
			"doc": `{"a": {"b": [1, "ü\n"]}}`, "list": "[1, 2]", connect.Misfits: "NULL"})

	// What does not fit goes beside the row, and is not cut.
	ctx, target := context.Background(), trial.Target("cdc_trial", "long")
	if err := d.Prepare(ctx, target); err != nil {
		t.Fatal(err)
	}
	long := trial.Row(1, strings.Repeat("ü", 40_000))
	nul := trial.Row(2, "a\x00b")
	if err := d.Apply(ctx, target, []connect.Row{long, nul}); err == nil {
		t.Error("a text of 80,000 bytes was taken")
	} else if strings.Contains(err.Error(), "üü") {
		t.Error("the error holds the value")
	}
	if err := d.Apply(ctx, target, []connect.Row{nul}); err != nil {
		t.Error(err)
	} else if r := rows(t, d, target)["2"]; r["mail"] != "NULL" || !strings.Contains(r[connect.Misfits], "mail") {
		t.Errorf("there is %v", r)
	}
	if n := files(t); n != before {
		t.Errorf("%d files are left in the bucket", n-before)
	}
}

func TestPause(t *testing.T) {
	open := server(t)
	connect.RegisterDestination("redshift_pg", func(context.Context, connect.Settings) (connect.Destination, error) { return open(), nil })
	d := open()
	defer d.Close()
	if os.Getenv("PAUSETEST_PLANE") == "" { // not in the writer
		clean(t, d)
	}
	pausetest.Run(t, "redshift_pg", connect.Settings{}, func(t *testing.T, target *connect.Target) map[string]map[string]string { return rows(t, d, target) })
}
