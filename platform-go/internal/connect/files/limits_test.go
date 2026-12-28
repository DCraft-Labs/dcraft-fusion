package files

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"

	"dcraft/platform/internal/connect"
)

// readAll reads a file as a source does, and measures how much memory was in use at most.
func readAll(t *testing.T, name string, data []byte) (rows int, peak uint64, err error) {
	t.Helper()
	b := &bucket{files: map[string]object{}, data: map[string][]byte{}}
	b.put(name, string(data), time.Unix(1, 0))
	o, err := parse(connect.Settings{"tables": "t = *"})
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	base, most, over := m.HeapAlloc, atomic.Uint64{}, make(chan struct{})
	go func() {
		for {
			select {
			case <-over:
				return
			case <-time.After(5 * time.Millisecond):
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				most.Store(max(most.Load(), m.HeapAlloc))
			}
		}
	}()
	defer func() { close(over); peak = max(most.Load(), base) - base }()
	c, err := (&source{o: o, st: b}).openRows(context.Background(), &tab{}, b.files[name])
	if err != nil {
		return 0, 0, err
	}
	defer c.close()
	for {
		if _, _, err := c.next(); err == io.EOF {
			return rows, 0, nil
		} else if err != nil {
			return rows, 0, err
		}
		rows++
	}
}

func packed(write func(io.Writer)) []byte {
	var out bytes.Buffer
	z, _ := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	write(z)
	_ = z.Close()
	return out.Bytes()
}

func repeat(w io.Writer, what string, times int) {
	block := strings.Repeat(what, 1<<12)
	for range times >> 12 {
		_, _ = io.WriteString(w, block)
	}
}

func TestOneFileCannotTakeTheMemory(t *testing.T) {
	for _, c := range []struct {
		name, says string
		data       []byte
	}{
		{"quote.csv.gz", "longer than 32 MB", packed(func(w io.Writer) { _, _ = io.WriteString(w, "a,b\n1,\""); repeat(w, "xxxxxxxx", 24<<20) })},
		{"columns.csv.gz", "more than 10000 columns", packed(func(w io.Writer) { repeat(w, ",", 1<<17) })},
		{"values.jsonl.gz", "more than 1000000 values", packed(func(w io.Writer) {
			_, _ = io.WriteString(w, `{"a":[0`)
			repeat(w, ",0", 12<<20)
			_, _ = io.WriteString(w, "]}\n")
		})},
		{"repeated.parquet", "more than 256 MB", repeatedText(t, 500<<10, 1000)},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, peak, err := readAll(t, c.name, c.data)
			if err == nil || !strings.Contains(err.Error(), c.says) || !connect.IsFatal(err) {
				t.Errorf("not refused as %q: %v", c.says, err)
			}
			if peak > 600<<20 {
				t.Errorf("%d MB were in use for a file of %d KB", peak>>20, len(c.data)>>10)
			}
		})
	}
}

// repeatedText is a small file: Parquet stores a text that repeats once.
func repeatedText(t *testing.T, size, rows int) []byte {
	b := array.NewStringBuilder(memory.DefaultAllocator)
	text := strings.Repeat("x", size)
	n := min(rows, 100)
	for range n {
		b.Append(text)
	}
	schema := arrow.NewSchema([]arrow.Field{{Name: "a", Type: arrow.BinaryTypes.String}}, nil)
	rec := array.NewRecordBatch(schema, []arrow.Array{b.NewArray()}, int64(n))
	var out bytes.Buffer
	w, err := pqarrow.NewFileWriter(schema, &out, parquet.NewWriterProperties(parquet.WithDictionaryDefault(true), parquet.WithDictionaryPageSizeLimit(int64(2*size))), pqarrow.DefaultWriterProps())
	if err != nil {
		t.Fatal(err)
	}
	for range rows / n {
		if err := w.WriteBuffered(rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestLargeRowsStillWork(t *testing.T) {
	for name, data := range map[string][]byte{
		"a.csv":      []byte("a,b\n1,\"" + strings.Repeat("x,\n", 8<<20) + "\"\n2,y\n"),
		"b.jsonl":    []byte(`{"a":"` + strings.Repeat("x,[{", 7<<20) + "\"}\n{\"a\":\"y\"}\n"),
		"c.parquet":  repeatedText(t, 100<<10, 1000),
		"wide.csv":   []byte(wide(5000)),
		"d.jsonl.gz": packed(func(w io.Writer) { repeat(w, "{\"a\":1}\n", 1<<18) }),
	} {
		rows, _, err := readAll(t, name, data)
		want := map[string]int{"a.csv": 2, "b.jsonl": 2, "c.parquet": 1000, "wide.csv": 1, "d.jsonl.gz": 1 << 18}[name]
		if err != nil || rows != want {
			t.Errorf("%s: %d rows instead of %d: %v", name, rows, want, err)
		}
	}
}

func wide(n int) string {
	var names, values strings.Builder
	for i := range n {
		if i > 0 {
			names.WriteString(",")
			values.WriteString(",")
		}
		names.WriteString("c" + strconv.Itoa(i))
		values.WriteString("1")
	}
	return names.String() + "\n" + values.String() + "\n"
}

func TestTheRoomForLargeRowsIsShared(t *testing.T) {
	was := waitForRoom
	defer func() { waitForRoom = was }()
	waitForRoom = 100 * time.Millisecond
	if !largeRows.Take("", largeRows.Each) { // this customer's other files
		t.Fatal("something was not given back before")
	}
	large, small := []byte(`{"a":"`+strings.Repeat("x", 2<<20)+"\"}\n"), []byte("{\"a\":1}\n")
	if _, _, err := readAll(t, "a.jsonl", large); err != errNoRoom || connect.IsFatal(err) {
		t.Errorf("a large row without room: %v", err)
	}
	if _, _, err := readAll(t, "a.csv", []byte("a\n\""+strings.Repeat("x", 2<<20)+"\"\n")); err != errNoRoom {
		t.Errorf("a large CSV row without room: %v", err)
	}
	if rows, _, err := readAll(t, "b.jsonl", small); err != nil || rows != 1 {
		t.Errorf("ordinary rows need no room: %v", err)
	}
	if !largeRows.Take("somebody else", rowTakes) {
		t.Error("another customer has no room")
	}
	largeRows.Give("somebody else", rowTakes)
	largeRows.Give("", largeRows.Each)
	for name, data := range map[string][]byte{"a.jsonl": large, "c.parquet": repeatedText(t, 100<<10, 1000), "d.parquet": repeatedText(t, 500<<10, 1000)} {
		_, _, _ = readAll(t, name, data)
		if used, by := largeRows.Used(); used != 0 || by != 0 {
			t.Errorf("%s did not give back %d bytes", name, used)
		}
	}
}
