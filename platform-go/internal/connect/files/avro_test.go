package files

import (
	"bytes"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/twmb/avro"
	"github.com/twmb/avro/ocf"

	"dcraft/platform/internal/connect/files/feedtest"
)

const orders = `{"type":"record","name":"Order","namespace":"shop","fields":[
 {"name":"id","type":"long"},
 {"name":"total","type":{"type":"bytes","logicalType":"decimal","precision":9,"scale":2}},
 {"name":"at","type":{"type":"long","logicalType":"timestamp-micros"}},
 {"name":"day","type":{"type":"int","logicalType":"date"}},
 {"name":"note","type":["null","string"],"default":null},
 {"name":"raw","type":"bytes"},
 {"name":"tags","type":{"type":"array","items":"string"}},
 {"name":"by","type":{"type":"record","name":"Person","fields":[{"name":"name","type":"string"}]}}]}`

func avroFile(t *testing.T, codec ocf.Codec, ids ...int) string {
	t.Helper()
	var out bytes.Buffer
	w, err := ocf.NewWriter(&out, avro.MustParse(orders), ocf.WithCodec(codec), ocf.WithBlockCount(2))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		row := map[string]any{"id": int64(id), "total": big.NewRat(1234, 100), "at": time.Date(2026, 3, 1, 10, 0, 0, 5000, time.UTC),
			"day": time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), "note": nil, "raw": []byte{1, 2}, "tags": []any{"a"}, "by": map[string]any{"name": "n"}}
		if id%2 == 0 {
			row["note"] = "even"
		}
		if err := w.Encode(row); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestAvro(t *testing.T) {
	b := newBucket("files_test_avro")
	now := time.Now()
	b.put("in/1.avro", avroFile(t, ocf.DeflateCodec(1), 1, 2, 3, 4, 5), now)
	b.put("in/2.avro", avroFile(t, ocf.SnappyCodec(), 6), now)
	run := feedtest.New(t, "files_test_avro", tableSchema, map[string]any{"tables": "t = in/*.avro"}, "t")
	run.Start()
	run.Wait("the first load", func() bool { return run.Loads() == 1 })
	rows := run.Rows("t")
	want := `{"_file":"in/1.avro","_row":2,"at":"2026-03-01T10:00:00.000005Z","by":{"name":"n"},"day":"2026-03-01","id":2,"note":"even","raw":"AQI=","tags":["a"],"total":"12.34"}`
	if len(rows) != 6 || rows[key("in/1.avro", 2)] != want {
		t.Fatal(len(rows), rows[key("in/1.avro", 2)])
	}
	whole := avroFile(t, ocf.SnappyCodec(), 7, 8, 9)
	b.put("in/3.avro", whole[:len(whole)-5], now) // cut off
	run.Wait("an error", func() bool { return run.Errors() != "" })
	if e := run.Errors(); !strings.Contains(e, "in/3.avro") || !strings.Contains(e, "not a whole Avro") {
		t.Fatal(e)
	}
}
