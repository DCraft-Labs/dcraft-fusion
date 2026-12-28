package connect

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
)

// ColumnIDs tells the numbers that the source gives the columns of a table. A column that only got
// another name is recognised by them. Call it before Schema.
func (f *Feed) ColumnIDs(ctx context.Context, schema, name string, ids map[string]int64) {
	if f.sample != nil || len(ids) == 0 {
		return
	}
	in := map[string]any{"tables": []any{map[string]any{"schema_name": schema, "table_name": name, "column_ids": ids}}}
	if _, err := f.cp.Do(ctx, http.MethodPost, "/sources/"+f.a.SourceID+"/table-columns", nil, in, nil); err != nil {
		// A renamed column then looks like a removed one and a new one, nothing worse.
		slog.Warn("the column numbers could not be reported", "source", f.a.SourceID, "table", name, "err", err)
	}
}

// held turns an answer 423 into the reason why the source has to wait: a person decides about the
// change of a table first. The assignment changes with the decision, so the source begins again then.
func held(code int, err error) error {
	if code != http.StatusLocked {
		return err
	}
	var answer struct {
		Detail string `json:"detail"`
	}
	text := err.Error()
	if at := strings.Index(text, "{"); at < 0 || json.Unmarshal([]byte(text[at:]), &answer) != nil || answer.Detail == "" {
		return Fatal(err)
	}
	return Fatal(errors.New(answer.Detail))
}
