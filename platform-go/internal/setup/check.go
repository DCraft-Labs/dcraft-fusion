package setup

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Finding is something that a check of a changed table found on sample rows.
type Finding struct {
	Kind   string `json:"kind"`
	Text   string `json:"text"`
	Asks   bool   `json:"asks"`
	Column string `json:"column"`
	Rows   int    `json:"rows"`
}

// Check is the answer to a change of a table that is being copied.
type Check struct {
	ID       string    `json:"check_id"`
	Status   string    `json:"status"` // not_needed, passed, needs_person, confirmed or refused
	Table    string    `json:"table_ref"`
	Findings []Finding `json:"findings"`
	Rows     int       `json:"sample_rows"`
}

// Checked is a changed table of the files with what its check said.
type Checked struct {
	Connection string `json:"connection"`
	Source     string `json:"table"`
	*Check
	Error string `json:"error,omitempty"`
}

// Bad says whether the change cannot be saved. strict: also when a person has to say yes first.
func (c Checked) Bad(strict bool) bool {
	return c.Error != "" || c.Status == "refused" || strict && c.Status == "needs_person"
}

func (c Checked) verdict() string {
	switch {
	case c.Error != "":
		return "cannot be saved: " + c.Error
	case c.Status == "refused":
		return "cannot be saved"
	case c.Status == "needs_person":
		return "a person has to agree"
	case c.Status == "not_needed":
		return "no check needed"
	}
	return fmt.Sprintf("fine on %d sample rows", c.Rows)
}

func (c Checked) String() string {
	out := fmt.Sprintf("check %s, table %s: %s", c.Connection, c.Source, c.verdict())
	for _, f := range c.Findings {
		out += "\n    - " + f.Text
	}
	return out
}

var cell = strings.NewReplacer("|", "\\|", "\n", " ", "\r", " ", "<", "&lt;", "`", "'")

// Markdown is the result for a pull request. It names settings and counts rows; it holds no values of rows.
func Markdown(p *Plan, checks []Checked) string {
	var b strings.Builder
	b.WriteString("### DCraft: what this change does\n\n")
	if p.Empty() {
		b.WriteString("Nothing: the installation is like the files.\n")
	} else {
		b.WriteString("| | What | Fields |\n|---|---|---|\n")
		for _, c := range p.Changes {
			var fields []string
			for _, f := range c.Fields {
				fields = append(fields, f.Field)
			}
			if c.Note != "" {
				fields = append(fields, "**"+c.Note+"**")
			}
			fmt.Fprintf(&b, "| %s | %s %s | %s |\n", c.Action, c.Kind, cell.Replace(c.Name), cell.Replace(strings.Join(fields, ", ")))
		}
	}
	if len(checks) > 0 {
		b.WriteString("\n#### Changed tables, tried on sample rows\n\n| Connection | Table | Result | Found |\n|---|---|---|---|\n")
		for _, c := range checks {
			var found []string
			if c.Check != nil {
				for _, f := range c.Findings {
					found = append(found, f.Text)
				}
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", cell.Replace(c.Connection), cell.Replace(c.Source), cell.Replace(c.verdict()), cell.Replace(strings.Join(found, " ")))
		}
	}
	for _, n := range p.Notes {
		fmt.Fprintf(&b, "\nNote: %s\n", cell.Replace(n))
	}
	return b.String()
}

// Checks tries every changed or new table of connections that run already on sample rows. It saves
// nothing. A connection that has not started has no rows that a change could harm.
func Checks(ctx context.Context, c *Client, p *Plan, now *State) (out []Checked) {
	for _, change := range p.Changes {
		w, ok := change.wanted.(Connection)
		if !ok || change.Action != Modify {
			continue
		}
		was, id := change.was.(Connection), now.ids[kindConnection+"/"+w.Name]
		for _, pair := range pairTables(w.Tables, was.Tables) {
			if pair.want < 0 {
				continue
			}
			t, stream := w.Tables[pair.want], ""
			body := t.body()
			if pair.now >= 0 {
				if body = changedFields(t, was.Tables[pair.now]); len(body) == 0 {
					continue
				}
				stream = now.tables[fmt.Sprintf("%s/%d", id, pair.now)]
			}
			got, err := c.CheckTable(ctx, id, stream, body)
			one := Checked{Connection: w.Name, Source: t.Source(), Check: got}
			if err != nil {
				one.Error = err.Error()
			}
			out = append(out, one)
		}
	}
	return out
}

// saveTable adds a table, or changes it. A change of a connection whose rows are at the destination
// is tried on sample rows first, as the control plane demands.
func (a *Applier) saveTable(ctx context.Context, connection, stream string, body map[string]any) error {
	check, err := a.C.CheckTable(ctx, connection, stream, body)
	if err != nil {
		return err
	}
	switch check.Status {
	case "refused":
		return errors.New(texts(check.Findings))
	case "needs_person":
		if a.Agree == nil || !a.Agree(check.Table, check.Findings) {
			return fmt.Errorf("a person has to agree to this change of %s first: %s", check.Table, texts(check.Findings))
		}
		if err := a.C.Do(ctx, http.MethodPost, "/contracts/transform-checks/"+check.ID+"/confirm", nil, nil); err != nil {
			return err
		}
	}
	if stream == "" {
		return a.C.Do(ctx, http.MethodPost, "/connections/"+connection+"/streams", body, nil)
	}
	return a.C.Do(ctx, http.MethodPatch, "/connections/"+connection+"/streams/"+stream, body, nil)
}

func texts(found []Finding) string {
	var out []string
	for _, f := range found {
		out = append(out, f.Text)
	}
	return strings.Join(out, " ")
}

// CheckTable tries a change on sample rows. Nothing is saved except the check itself.
func (c *Client) CheckTable(ctx context.Context, connection, stream string, body map[string]any) (*Check, error) {
	ask := map[string]any{"connection_id": connection}
	for _, k := range []string{"primary_keys", "cursor_field", "selected_columns", "column_mapping", "transform_steps"} {
		if v, ok := body[k]; ok {
			ask[k] = v
		}
	}
	if stream != "" {
		ask["stream_id"] = stream
	} else {
		for _, k := range []string{"source_schema_name", "source_table_name", "destination_schema_name", "destination_table_name"} {
			if v, ok := body[k]; ok {
				ask[k] = v
			}
		}
	}
	var got Check
	return &got, c.Do(ctx, http.MethodPost, "/contracts/transform-checks", ask, &got)
}
