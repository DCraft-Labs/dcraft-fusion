package kinesis

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/feedtest"
	_ "dcraft/platform/internal/connect/localtest"
)

func init() { lookEvery, idle, pace = 300*time.Millisecond, 50*time.Millisecond, 5*time.Millisecond }

func values(rows map[string]string) string {
	var all []string
	for _, row := range rows {
		_, v, _ := strings.Cut(row, `"n":`)
		v, _, _ = strings.Cut(v, ",")
		all = append(all, strings.TrimSuffix(v, "}"))
	}
	slices.Sort(all)
	return strings.Join(all, " ")
}

func open1(t *testing.T, set map[string]any) connect.Source {
	t.Helper()
	s, err := open(context.Background(), set)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestLoadRestartAndCrash(t *testing.T) {
	f := newFake(t)
	f.create("clicks", 2)
	for i := range 10 {
		f.put("clicks", i%2, "u", fmt.Sprintf(`{"n":%d}`, i))
	}
	run := feedtest.New(t, "kinesis", tableSchema, f.settings(), "clicks")
	run.Start()
	run.Wait("the first load", func() bool { return run.Loads() == 1 })
	if rows := run.Rows("clicks"); len(rows) != 10 || values(rows) != "0 1 2 3 4 5 6 7 8 9" {
		t.Fatal(rows)
	}
	time.Sleep(1200 * time.Millisecond) // the positions are saved
	run.Stop()
	f.put("clicks", 0, "u", `{"n":10,"note":"a new column"}`)
	run.Start()
	run.Wait("the new record", func() bool { return len(run.Rows("clicks")) == 11 })
	if n := run.Events("clicks"); n != 11 {
		t.Fatalf("%d records were sent: the saved positions were not used", n)
	}
	run.Crash() // what this run sent is read again, and gives the same rows
	f.put("clicks", 1, "u", `{"n":11}`)
	run.Start()
	run.Wait("after the crash", func() bool { return len(run.Rows("clicks")) == 12 })
	if e := run.Errors(); e != "" {
		t.Fatal(e)
	}
}

// A key whose records moved to other shards keeps its order: parents are read first.
func TestSplitAndMergeKeepTheOrder(t *testing.T) {
	f := newFake(t)
	f.create("moves", 1)
	for i := range 40 {
		f.put("moves", 0, "k", fmt.Sprintf(`{"n":%d}`, i))
	}
	a, b := f.split("moves", 0)
	f.put("moves", a, "k", `{"n":100}`)
	f.put("moves", b, "other", `{"n":7}`)
	set := f.settings()
	set["rows"] = "one row per partition key"
	run := feedtest.New(t, "kinesis", tableSchema, set, "moves")
	run.Start()
	run.Wait("the first load", func() bool { return run.Loads() == 1 })
	if got := run.Rows("moves")[`{"_key":"k"}`]; got != `{"_key":"k","n":100}` {
		t.Fatal(got)
	}
	if len(f.opened) != 3 || f.opened[0] != "moves/shardId-000000000000" {
		t.Fatal(f.opened)
	}
	c := f.merge("moves", a, b) // while the source runs
	f.put("moves", c, "k", `{"n":200}`)
	run.Wait("the merged shard", func() bool { return strings.Contains(run.Rows("moves")[`{"_key":"k"}`], "200") })
	if e := run.Errors(); e != "" {
		t.Fatal(e)
	}
}

func TestBusyAndExpiredIterators(t *testing.T) {
	f := newFake(t)
	f.create("busy", 3)
	for i := range 30 {
		f.put("busy", i%3, "u", fmt.Sprintf(`{"n":%d}`, i))
	}
	f.inject("GetRecords", "ProvisionedThroughputExceededException", "ExpiredIteratorException", "InternalFailure")
	f.inject("ListShards", "LimitExceededException")
	f.inject("GetShardIterator", "ThrottlingException")
	run := feedtest.New(t, "kinesis", tableSchema, f.settings(), "busy")
	run.Start()
	run.Wait("all records", func() bool { return run.Loads() == 1 })
	if rows := run.Rows("busy"); len(rows) != 30 || run.Events("busy") != 30 || run.Errors() != "" {
		t.Fatal(len(rows), run.Events("busy"), run.Errors())
	}
}

func aggregated(keys []string, data ...string) string {
	var body []byte
	for _, k := range keys {
		body = protowire.AppendString(protowire.AppendTag(body, 1, protowire.BytesType), k)
	}
	for i, d := range data {
		var one []byte
		one = protowire.AppendVarint(protowire.AppendTag(one, 1, protowire.VarintType), uint64(i%len(keys)))
		one = protowire.AppendString(protowire.AppendTag(one, 3, protowire.BytesType), d)
		body = protowire.AppendBytes(protowire.AppendTag(body, 3, protowire.BytesType), one)
	}
	sum := md5.Sum(body)
	return string(packed) + string(body) + string(sum[:])
}

func TestPackedGzippedAndUnreadableRecords(t *testing.T) {
	var zipped bytes.Buffer
	z := gzip.NewWriter(&zipped)
	_, _ = z.Write([]byte(`{"n":3}`))
	_ = z.Close()
	f := newFake(t)
	f.create("mixed", 1)
	f.put("mixed", 0, "x", aggregated([]string{"a", "b"}, `{"n":1}`, `{"n":2}`))
	f.put("mixed", 0, "x", zipped.String())
	f.put("mixed", 0, "x", "secretvalue")
	f.put("mixed", 0, "x", `{"n":5}`)
	run := feedtest.New(t, "kinesis", tableSchema, f.settings(), "mixed")
	run.Start()
	run.Wait("an error", func() bool { return run.Errors() != "" })
	name := "mixed/shardId-000000000000/1003"
	if e := run.Errors(); !strings.Contains(e, name) || strings.Contains(e, "secretvalue") {
		t.Fatal(e)
	}
	if rows := run.Rows("mixed"); values(rows) != "1 2 3" || rows[`{"_sequence":"1001.1","_shard":"shardId-000000000000","_stream":"mixed"}`] == "" {
		t.Fatal(rows)
	}
	run.Stop()
	run.Set("leave_out", name)
	run.Start()
	run.Wait("what follows", func() bool { return values(run.Rows("mixed")) == "1 2 3 5" })
}

func TestStopsWhenRecordsMayBeGone(t *testing.T) {
	for _, how := range []string{"stopped longer than the retention", "further behind than the retention", "made again"} {
		t.Run(how, func(t *testing.T) {
			f := newFake(t)
			f.create("short", 1)
			f.put("short", 0, "u", `{"n":1}`)
			run := feedtest.New(t, "kinesis", tableSchema, f.settings(), "short")
			run.Start()
			run.Wait("the first load", func() bool { return run.Loads() == 1 })
			want := "Records may have left the stream"
			switch how {
			case "stopped longer than the retention":
				time.Sleep(1200 * time.Millisecond)
				run.Stop()
				f.set(func() { f.streams["short"].retention = 0 })
				time.Sleep(100 * time.Millisecond)
				run.Start()
			case "further behind than the retention":
				f.set(func() { f.behind = (25 * time.Hour).Milliseconds() })
				f.put("short", 0, "u", `{"n":2}`)
			case "made again":
				run.Stop()
				f.create("short", 1)
				run.Start()
				want = "deleted and created again"
			}
			run.Wait("an error", func() bool { return strings.Contains(run.Errors(), want) })
		})
	}
}

func TestOnlyNewRecords(t *testing.T) {
	f := newFake(t)
	f.create("new", 1)
	f.put("new", 0, "u", `{"n":1}`)
	time.Sleep(20 * time.Millisecond)
	set := f.settings()
	set["start"] = "only new records"
	run := feedtest.New(t, "kinesis", tableSchema, set, "new")
	run.Start()
	run.Wait("the first load", func() bool { return run.Loads() == 1 })
	f.put("new", 0, "u", `{"n":2}`)
	run.Wait("the new record", func() bool { return values(run.Rows("new")) == "2" })
}

func TestCheckAndDiscover(t *testing.T) {
	f := newFake(t)
	for _, name := range []string{"orders-eu", "orders-us", "other"} {
		f.create(name, 3)
	}
	f.put("orders-eu", 1, "o1", `{"id":1,"total":2.5}`)
	set := f.settings()
	set["streams"], set["rows"] = "orders-*", "one row per partition key"
	s := open1(t, set)
	if err := s.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	tables, err := s.Discover(context.Background())
	if err != nil || len(tables) != 1 || tables[0].Name != "orders-eu" || fmt.Sprint(tables[0].Keys) != "[_key]" || len(tables[0].Columns) != 3 {
		t.Fatal(tables, err)
	}
	f.inject("GetShardIterator", "AccessDeniedException")
	if err := s.Check(context.Background()); err == nil || !strings.Contains(err.Error(), "kinesis:DescribeStreamSummary") {
		t.Fatal(err)
	}
	set["streams"] = "missing"
	if err := open1(t, set).Check(context.Background()); err == nil || !strings.Contains(err.Error(), "there is no stream missing") {
		t.Fatal(err)
	}
	set["secret_access_key"], set["access_key_id"] = "example-secret", "AKIDOTHER"
	if err := open1(t, set).Check(context.Background()); err == nil || !strings.Contains(err.Error(), "access key") || strings.Contains(err.Error(), "example-secret") {
		t.Fatal(err)
	}
}
