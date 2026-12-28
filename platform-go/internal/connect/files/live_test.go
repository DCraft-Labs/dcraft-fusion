package files

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/feedtest"
	_ "dcraft/platform/internal/connect/localtest"
)

// TestLiveS3 needs a throwaway MinIO: LIVE_S3 is its address, LIVE_S3_USER and LIVE_S3_PASSWORD
// an administrator, LIVE_S3_LISTER a user (same password) that may list but not read.
func TestLiveS3(t *testing.T) {
	end := os.Getenv("LIVE_S3")
	if end == "" {
		t.Skip("LIVE_S3 is not set")
	}
	ctx := context.Background()
	bucket := fmt.Sprintf("live-%d", time.Now().UnixNano())
	set := map[string]any{"endpoint": end, "bucket": bucket, "sign_in": "access key", "access_key_id": os.Getenv("LIVE_S3_USER"),
		"secret_access_key": os.Getenv("LIVE_S3_PASSWORD"), "tables": "t = in/**/*.csv\nbig = big/*.json.gz", "every_seconds": 10}
	st, err := openS3(ctx, set)
	if err != nil {
		t.Fatal(err)
	}
	cl := st.(*s3Store).cl
	if _, err := cl.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatal(err)
	}
	put := func(name, text string) {
		t.Helper()
		if _, err := cl.PutObject(ctx, &s3.PutObjectInput{Bucket: &bucket, Key: &name, Body: strings.NewReader(text)}); err != nil {
			t.Fatal(err)
		}
	}
	const files, lines = 1200, 60_000 // more files than one page of a listing holds
	for i := range files {
		put(fmt.Sprintf("in/%02d/ä b+%d.csv", i%50, i), fmt.Sprintf("id,name\n%d,x\n", i))
	}
	var packed bytes.Buffer
	z := gzip.NewWriter(&packed)
	for i := range lines {
		fmt.Fprintf(z, "{\"id\":%d,\"text\":\"%x\"}\n", i, i*7919)
	}
	_ = z.Close()
	put("big/a.json.gz", packed.String())

	// What a person is told.
	for _, c := range []struct {
		change map[string]any
		want   string
	}{
		{nil, ""},
		{map[string]any{"access_key_id": os.Getenv("LIVE_S3_LISTER")}, "s3:GetObject"},
		{map[string]any{"access_key_id": "nobody"}, "does not know this access key"},
		{map[string]any{"secret_access_key": "wrong-secret"}, "the secret access key is wrong"},
		{map[string]any{"bucket": "not-there"}, "does not exist"},
	} {
		with := maps.Clone(set)
		maps.Copy(with, c.change)
		src, err := opener(openS3)(ctx, with)
		if err == nil {
			err = src.Check(ctx)
		}
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%v: got %v, want %q", c.change["bucket"], err, c.want)
		}
	}

	// A file that is replaced while it is read is not mixed with the new one.
	put("big/b.json.gz", "old")
	var old object
	if err := st.list(ctx, "big/b", func(o object) error { old = o; return nil }); err != nil {
		t.Fatal(err)
	}
	put("big/b.json.gz", "new")
	if _, err := io.ReadAll(&steady{ctx: ctx, st: st, o: old}); !errors.Is(err, errChanged) {
		t.Errorf("a replaced file: %v", err)
	}
	name := "big/b.json.gz"
	if _, err := cl.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &bucket, Key: &name}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.open(ctx, old, 0, 1); !errors.Is(err, errChanged) {
		t.Errorf("a removed file: %v", err)
	}

	src, err := opener(openS3)(ctx, connect.Settings(set))
	if err != nil {
		t.Fatal(err)
	}
	tables, err := src.Discover(ctx)
	if err != nil || len(tables) != 2 || len(tables[0].Columns) != 4 {
		t.Fatal(tables, err)
	}

	run := feedtest.New(t, "files_s3", tableSchema, set, "t", "big")
	begin := time.Now()
	run.Start()
	run.Wait("the first load", func() bool { return run.Loads() >= 2 })
	t.Logf("%d files and %d lines loaded in %s", files+1, lines, time.Since(begin).Round(time.Millisecond))
	if a, b := len(run.Rows("t")), len(run.Rows("big")); a != files || b != lines {
		t.Fatalf("%d and %d rows", a, b)
	}
	run.Stop()
	before := run.Events("t")
	put("in/00/ä b+0.csv", "id,name\n0,changed\n1,more\n")
	put("in/late.csv", "id,name\n5,late\n")
	run.Start()
	run.Wait("the changes", func() bool { return len(run.Rows("t")) == files+2 })
	if n := run.Events("t") - before; n != 3 {
		t.Errorf("%d changes after the restart, want 3", n)
	}
	put("in/00/ä b+0.csv", "id,name\n0,short\n")
	run.Wait("the deleted row", func() bool { return len(run.Rows("t")) == files+1 })
	if e := run.Errors(); e != "" {
		t.Error(e)
	}
}

// TestLiveMainframe needs LIVE_S3 as above, or any other S3 service on this machine.
func TestLiveMainframe(t *testing.T) {
	end := os.Getenv("LIVE_S3")
	if end == "" {
		t.Skip("LIVE_S3 is not set")
	}
	ctx := context.Background()
	bucket := fmt.Sprintf("mainframe-%d", time.Now().UnixNano())
	set := maps.Clone(mainframeSet)
	maps.Copy(set, map[string]any{"endpoint": end, "bucket": bucket, "sign_in": "access key", "access_key_id": os.Getenv("LIVE_S3_USER"),
		"secret_access_key": os.Getenv("LIVE_S3_PASSWORD"), "every_seconds": 10})
	st, err := openS3(ctx, set)
	if err != nil {
		t.Fatal(err)
	}
	cl := st.(*s3Store).cl
	if _, err := cl.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatal(err)
	}
	const records = 200_000
	var text strings.Builder
	for i := range records {
		text.WriteString(order(i, i))
	}
	name := "in/PROD.ORDERS.D241226"
	if _, err := cl.PutObject(ctx, &s3.PutObjectInput{Bucket: &bucket, Key: &name, Body: strings.NewReader(text.String())}); err != nil {
		t.Fatal(err)
	}
	src, err := opener(openS3)(ctx, connect.Settings(set))
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Check(ctx); err != nil {
		t.Fatal(err)
	}
	tables, err := src.Discover(ctx)
	if err != nil || len(tables) != 1 || len(tables[0].Columns) != 3 || tables[0].Columns[2].Type != connect.Decimal {
		t.Fatal(tables, err)
	}
	run := feedtest.New(t, "files_s3", tableSchema, set, "orders")
	begin := time.Now()
	run.Start()
	run.Wait("the load", func() bool { return run.Loads() == 1 })
	t.Logf("%d records loaded in %s", records, time.Since(begin).Round(time.Millisecond))
	if rows := run.Rows("orders"); len(rows) != records || !strings.Contains(rows[`{"order_no":123456}`], `"1234.56"`) {
		t.Fatal(len(rows), rows[`{"order_no":123456}`])
	}
}
