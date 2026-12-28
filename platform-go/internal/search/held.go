package search

import (
	"context"
	"net/http"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors"
)

const mostHeld = 16 << 20 // one row with the text of a file

// Held is a row that the writer held back, as the steps of its connection left it.
type Held struct {
	Settings connect.Settings `json:"settings"` // only those that name the columns
	Schema   string           `json:"schema"`
	Table    string           `json:"table"`
	Keys     []string         `json:"keys"`
	Columns  []connect.Column `json:"columns"`
	Row      map[string]any   `json:"row"`
}

// held shows a person the places why a document was held back. Nothing of it is kept.
func held(_ context.Context, in Held) (*vectors.Judgement, error) {
	values := make([]any, len(in.Columns))
	for i, c := range in.Columns {
		values[i] = in.Row[c.Name]
	}
	out, err := vectors.Judge(in.Settings, &connect.Target{Schema: in.Schema, Name: in.Table, Keys: in.Keys, Columns: in.Columns}, values)
	if err != nil {
		return nil, fault(http.StatusUnprocessableEntity, "%s", err)
	}
	return out, nil
}
