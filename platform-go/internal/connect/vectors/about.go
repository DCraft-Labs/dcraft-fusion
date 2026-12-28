package vectors

import (
	"context"
	"encoding/json"

	"dcraft/platform/internal/connect"
)

// About is what the writer notes about a table, for the search: it runs somewhere else and has
// only the settings and the store.
type About struct {
	Schema  string           `json:"schema"`
	Table   string           `json:"table"`
	Keys    []string         `json:"keys"`
	Text    []string         `json:"text"`    // the columns that the text is made of
	Columns []connect.Column `json:"columns"` // kept next to each piece
}

var aboutID = id("note", "table")

func isNote(id string) bool { return id == noteID || id == aboutID || id == placesID }

func (d *Dest) describe(ctx context.Context, tb *table) error {
	a := About{Schema: tb.t.Schema, Table: tb.t.Name, Keys: tb.keys, Text: []string{}, Columns: tb.place.Columns}
	for _, i := range tb.text {
		a.Text = append(a.Text, tb.t.Columns[i].Name)
	}
	raw, _ := json.Marshal(a)
	recs, err := d.store.Records(ctx, tb.place, []string{aboutID})
	if err != nil || len(recs) == 1 && recs[0].Body == string(raw) {
		return err
	}
	return d.store.PutRecords(ctx, tb.place, []Record{{ID: aboutID, Body: string(raw)}})
}
