package vectors

import (
	"context"
	"errors"
	"testing"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors/storetest"
)

// A store that ignores the filter, or answers with an error, must not show anything.
func TestAStoreThatForgetsTheRights(t *testing.T) {
	ctx, m, e := context.Background(), newMemory(), storetest.NewEmbeds(t)
	s := storetest.Settings(e, connect.Settings{"rights": "column", "rights_column": "owner"})
	open := func(context.Context, connect.Settings, Config) (Store, error) { return m, nil }
	d := openWith(t, m, s)
	files := storetest.Files()
	if err := d.Apply(ctx, files, []connect.Row{storetest.File(1, storetest.Paragraph("aaaa"), "user:ann@example.com", 1),
		storetest.File(2, storetest.Paragraph("bbbb"), "user:bob@example.com", 1)}); err != nil {
		t.Fatal(err)
	}
	for _, p := range m.pieces[storetest.Schema+".files"] {
		m.hits = append(m.hits, Hit{Doc: p.Doc, No: p.No, Text: p.Text, Access: p.Access})
	}
	r, err := Read(ctx, open, s, storetest.Schema, "files", false)
	if err != nil {
		t.Fatal(err)
	}
	ask := Ask{Question: "x", Limit: 10, Principals: []Principal{{Own: []string{"user:ann@example.com"}}}}
	found, err := r.Search(ctx, ask)
	if err != nil || len(found.Hits) != 1 || found.Held != 1 {
		t.Fatalf("%+v %v", found, err)
	}
	// The bare address in a column without types.
	ask.Principals = []Principal{{Email: "ann@example.com"}}
	if found, _ = r.Search(ctx, ask); len(found.Hits) != 0 {
		t.Fatal("a bare address matched an entry with a type")
	}
	ask.Principals = []Principal{{Own: []string{"user:ann@example.com"}}}
	for _, call := range []string{"Find", "Records"} {
		m.fail = func(c string) error {
			if c == call {
				return errors.New("away")
			}
			return nil
		}
		if found, err := r.Search(ctx, ask); err == nil || len(found.Hits) != 0 {
			t.Fatalf("%s failed, and %d hits were shown", call, len(found.Hits))
		}
	}
}

func TestMergeCountsBothLists(t *testing.T) {
	a, b, c := Hit{Doc: "a"}, Hit{Doc: "b"}, Hit{Doc: "c"}
	got := merge([]Hit{a, b}, []Hit{b, c})
	if len(got) != 3 || got[0].Doc != "b" {
		t.Fatalf("%+v", got)
	}
}

func TestTheSecondCopyGetsNoKeyOfTheFirst(t *testing.T) {
	s := second(connect.Settings{"change_model": true, "embed_url": "https://one", "embed_api_key": "secret", "next_embed_url": "https://two",
		"password": "store", "index": "i"})
	if s.Str("embed_url") != "https://two" || s["embed_api_key"] != nil || s.Str("password") != "store" || s.Str("index") != "i" || s["next_embed_url"] != nil {
		t.Fatalf("%v", s)
	}
}
