package searchtest

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors"
	"dcraft/platform/internal/connect/vectors/storetest"
)

// Forms is the test of finding a word by another form of it, for stores that can search for words.
// The embeddings of the test mean nothing, so what comes first was found by its words.
func Forms(t *testing.T, e *storetest.Embeds, own connect.Settings, open vectors.Opener, visible func()) {
	if visible == nil {
		visible = func() {}
	}
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Minute)
	defer stop()
	r := &run{t: t, ctx: ctx, open: open, visible: visible}
	defer func() { _ = r.d.Close() }()
	s := storetest.Settings(e, own)
	maps.Copy(s, connect.Settings{"rights_table": "seals", "rights_documents_table": "letters", "filter_columns": "", "piece_size": "300", "word_forms": "german and english"})
	letters, seals := in(storetest.Files()), in(storetest.Rights())
	letters.Name, seals.Name = "letters", "seals"
	r.writer(s)
	texts := []string{"Die Rechnungen des Kunden wurden gestern gesendet.", "The supplier invoiced us twice in October.",
		"In den Häusern ist es warm.", "Vertrag AB-1234 endet im März.", "The parties are negotiating again."}
	var docs, rights []connect.Row
	for i, text := range texts {
		docs, rights = append(docs, storetest.File(int64(i+1), text, "x", 10)), append(rights, storetest.Right(int64(i+1), "a", "user", "ann@example.com", 10))
	}
	for i := int64(100); i < 160; i++ { // better answers than Ann's, which she may not see
		docs, rights = append(docs, storetest.File(i, fmt.Sprintf("Rechnung Rechnung Rechnung %d", i), "x", 10)), append(rights, storetest.Right(i, "a", "user", "bob@example.com", 10))
	}
	r.apply(seals, rights...)
	r.apply(letters, docs...)
	check := func(from *vectors.Reader, what string) {
		t.Helper()
		for question, want := range map[string]int{"Rechnung": 0, "Wo ist die Rechnung?": 0, "invoices": 1, "what did the supplier invoice": 1,
			"Haus": 2, "ab-1234": 3, "Verträge": 3, "negotiation negotiates": 4} {
			r.visible()
			found, err := from.Search(ctx, vectors.Ask{Question: question, Principals: mail("ann@example.com"), Limit: 1})
			r.must(question, err)
			if !found.Words || len(found.Hits) != 1 || found.Hits[0].Text != texts[want] {
				t.Errorf("%s: %q found %+v, not %q", what, question, found, texts[want])
			}
		}
	}
	check(r.reader("letters", false), "both languages")

	// Other forms or pieces need another copy: what is stored was made with the old ones.
	for key, value := range map[string]string{"word_forms": "english", "piece_size": "700"} {
		other := maps.Clone(s)
		other[key] = value
		d, err := vectors.New(ctx, other, open)
		r.must("open", err)
		if err := d.Prepare(ctx, letters); err == nil || !strings.Contains(err.Error(), "word forms or another size") {
			t.Fatalf("another %s in the same place: %v", key, err)
		}
		_ = d.Close()
	}
	delete(s, "word_forms")
	s["copy"] = "w1"
	two := maps.Clone(s)
	maps.Copy(two, connect.Settings{"change_model": true, "next_copy": "w2", "next_embed_url": s["embed_url"], "next_embed_model": s["embed_model"],
		"next_embed_dimensions": s["embed_dimensions"], "next_piece_size": "300", "next_piece_overlap": "0", "next_word_forms": "german and english", "next_metric": s["metric"]})
	r.writer(two)
	r.apply(seals, rights...)
	r.apply(letters, docs...)
	check(r.reader("letters", true), "the second copy")
	found, err := r.reader("letters", false).Search(ctx, vectors.Ask{Question: "ab-1234", Principals: mail("ann@example.com"), Limit: 1})
	r.must("the first copy", err)
	if found.Words && (len(found.Hits) != 1 || found.Hits[0].Text != texts[3]) {
		t.Errorf("words as they are written: %+v", found)
	}
}
