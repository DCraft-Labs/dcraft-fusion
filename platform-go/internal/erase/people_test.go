package erase

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"

	"dcraft/platform/internal/lake/laketest"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

func several(texts ...string) *people {
	key := []byte(strings.Repeat("k", 32))
	all := []one{{requestID: "known", value: Normalize(texts[0]), hash: Hash(key, texts[0])}}
	for _, v := range texts[1:] {
		all = append(all, one{requestID: "again", hash: Hash(key, v)})
	}
	return newPeople(key, "mail", all)
}

func column1(t *testing.T, typ arrow.DataType, raw string) arrow.Array {
	a, _, err := array.FromJSON(memory.DefaultAllocator, typ, strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestSeveralPeopleByValueAndByHash(t *testing.T) {
	for _, c := range []struct {
		typ  arrow.DataType
		raw  string
		who  *people
		want []int
	}{
		{arrow.BinaryTypes.String, `[" ADA@x.io", "bob@X.io", null, "cy", "other"]`, several("ada@x.io", "bob@x.io", "cy"), []int{0, 1, -1, 2, -1}},
		{arrow.PrimitiveTypes.Int64, `[7, 8, 9]`, several("7", "9"), []int{0, -1, 1}},
		{arrow.PrimitiveTypes.Float64, `[7, 8.5, 9]`, several("7", "9", "8.5"), []int{0, 2, 1}},
		{arrow.BinaryTypes.Binary, `["YWRh", "Ym9i"]`, several("ada", "bob"), []int{0, 1}},
		{&arrow.DictionaryType{IndexType: arrow.PrimitiveTypes.Int8, ValueType: arrow.BinaryTypes.String}, `["x", "bob", "bob"]`, several("ada", "bob"), []int{-1, 1, 1}},
	} {
		a := column1(t, c.typ, c.raw)
		hit, err := matcher(a, c.who)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]int, a.Len())
		for i := range got {
			got[i] = hit(i)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.typ, got, c.want)
		}
	}
}

// The table the writers are tested with too: what is kept out is also erased, and the other way round.
func TestSpellings(t *testing.T) {
	raw, err := os.ReadFile("../person/testdata/spellings.json")
	if err != nil {
		t.Fatal(err)
	}
	var all []struct {
		Why, Type, Person string
		Value             json.RawMessage
		Same              bool
	}
	if err := json.Unmarshal(raw, &all); err != nil || len(all) == 0 {
		t.Fatal(err)
	}
	types := map[string]arrow.DataType{"string": arrow.BinaryTypes.String, "binary": arrow.BinaryTypes.Binary, "long": arrow.PrimitiveTypes.Int64,
		"double": arrow.PrimitiveTypes.Float64, "decimal": &arrow.Decimal128Type{Precision: 38, Scale: 2}}
	for _, c := range all {
		typ := types[c.Type]
		if len(c.Value) > 36 && c.Type == "decimal" { // 38 digits are the limit
			typ = &arrow.Decimal256Type{Precision: 60, Scale: 2}
		}
		who := []*people{several(c.Person), newPeople(testKey, "mail", []one{{requestID: "again", hash: Hash(testKey, c.Person)}})}
		for i, p := range who {
			hit, err := matcher(column1(t, typ, "["+string(c.Value)+"]"), p)
			if err != nil {
				t.Fatal(c.Why, err)
			}
			if (hit(0) == 0) != c.Same {
				t.Errorf("%s (by hash: %v): want %v", c.Why, i == 1, c.Same)
			}
		}
	}
	if _, err := matcher(column1(t, types["double"], "[7]"), several("7.0")); err == nil || !strings.Contains(err.Error(), "plain number") {
		t.Fatal("7 would be erased, but could not be kept out", err)
	}
}

var testKey = []byte(strings.Repeat("k", 32))

func TestRowsOfEachRequest(t *testing.T) {
	who := several("ada@x.io", "bob@x.io", "cy@x.io")
	col := column1(t, arrow.BinaryTypes.String, `["ada@x.io", "z", "bob@x.io", "cy@x.io", "ada@x.io", "y"]`)
	rec := array.NewRecordBatch(arrow.NewSchema([]arrow.Field{{Name: "mail", Type: col.DataType(), Nullable: true}}, nil), []arrow.Array{col}, 6)
	removed := map[int]int64{}
	var left []string
	cut(rec, col, who, removed, func(part arrow.RecordBatch, err error) bool {
		for i := range int(part.NumRows()) {
			left = append(left, part.Column(0).ValueStr(i))
		}
		return err == nil
	})
	if got := who.requests(removed); got["known"] != 2 || got["again"] != 2 || !slices.Equal(left, []string{"z", "y"}) {
		t.Fatalf("%v, left %v", got, left)
	}
	// Bob was found by the hash. From now on errors and file names must not name them.
	if err := who.hide(errors.New("bad row Bob@X.io of ADA@x.io")); err.Error() != "bad row [person] of [person]" {
		t.Fatal(err)
	}
	if !who.in("p=bob@x.io") || who.in("p=z") {
		t.Fatal("names with people in them are not recognised")
	}
}

// Two requests share one rewrite, and somebody who was erased before a restore is known only by the hash.
func TestSeveralPeopleInOneRewrite(t *testing.T) {
	ctx := context.Background()
	key := []byte(strings.Repeat("k", 32))
	for _, version := range []int{2, 3} {
		w, r := laketest.New(t, version), rand.New(rand.NewPCG(3, uint64(version)))
		for range 4 {
			if err := w.Batch(r, 200, 300); err != nil {
				t.Fatal(err)
			}
		}
		ids := slices.Sorted(maps.Keys(w.Model))[:3]
		who := []one{{requestID: "a", value: ids[0]}, {requestID: "b", value: ids[1]}, {requestID: "c", hash: Hash(key, ids[2])}, {requestID: "d", value: "nobody"}}
		for _, id := range ids {
			delete(w.Model, id)
		}
		job := newTaskFor(t, w, func() {}, who...)
		out, err := job.erase(ctx, job)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := laketest.Contents(t, w.Table(t)); !maps.Equal(got, w.Model) {
			t.Fatalf("format %d: %d rows, want %d, or other values", version, len(got), len(w.Model))
		}
		if n := out.(*outcome).Requests; n["a"] != 1 || n["b"] != 1 || n["c"] != 1 || n["d"] != 0 || out.(*outcome).RowsRemoved != 3 {
			t.Fatalf("rows of each request: %v", n)
		}
		again := newTaskFor(t, w, func() {}, who...)
		found, err := again.verify(ctx, again)
		if err != nil || found.(*check).Found != 0 {
			t.Fatalf("%+v, %v", found, err)
		}
	}
}

// A hold on one of the people arrives before the commit: the job stops and starts again without them.
func TestTheJobStopsWhenThePeopleChange(t *testing.T) {
	w, r := laketest.New(t, 3), rand.New(rand.NewPCG(3, 4))
	if err := w.Batch(r, 200, 300); err != nil {
		t.Fatal(err)
	}
	before := len(w.Model)
	job := newTaskFor(t, w, func() {}, one{requestID: "a", value: testPerson})
	job.who = newPeople(job.who.key, "id", append(job.who.all, one{requestID: "b", value: "18", hash: "x"}))
	if _, err := job.erase(context.Background(), job); err == nil || !strings.Contains(err.Error(), "same people") {
		t.Fatalf("got %v", err)
	}
	if got, _ := laketest.Contents(t, w.Table(t)); len(got) != before {
		t.Fatal("rows were removed")
	}
}
