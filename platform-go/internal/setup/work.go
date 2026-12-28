package setup

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Listed is a connection as a list shows it.
type Listed struct{ ID, Name, Status string }

func (c *Client) Connections(ctx context.Context) ([]Listed, error) {
	rows, err := pages[connectionRow](ctx, c, "/connections", "connections")
	if err != nil {
		return nil, err
	}
	out := make([]Listed, len(rows))
	for i, r := range rows {
		out[i] = Listed{r.ID, r.Name, r.Status}
	}
	slices.SortFunc(out, func(a, b Listed) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// Named finds a connection by its name.
func Named(list []Listed, name string) (Listed, error) {
	var found []Listed
	for _, one := range list {
		if one.Name == name {
			found = append(found, one)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return Listed{}, fmt.Errorf("there is no connection %q", name)
	}
	return Listed{}, fmt.Errorf("two connections have the name %q. Sign in as a user of one customer", name)
}

// Stats is how a connection does. What nobody reported is nil, not zero.
type Stats struct {
	Status     string     `json:"status"`
	Tables     int        `json:"total_streams"`
	Lag        *float64   `json:"lag_seconds"`
	Waiting    *int       `json:"lag_events"`
	Errors     *int       `json:"sink_errors"`
	LastError  string     `json:"sink_last_error"`
	LastCommit *time.Time `json:"last_commit_at"`
	LoadFailed bool       `json:"initial_load_failed"`
}

func (s *Stats) Problem() string {
	switch {
	case s.LoadFailed:
		return "the first load failed"
	case s.LastError != "":
		return s.LastError
	case s.Status == "error" || s.Status == "failed":
		return "it stopped with an error"
	}
	return ""
}

func (c *Client) Stats(ctx context.Context, id string) (*Stats, error) {
	var s Stats
	return &s, c.Do(ctx, http.MethodGet, "/connections/"+id+"/stats", nil, &s)
}

// Types lists what can be connected: type, source or destination, name.
func (c *Client) Types(ctx context.Context) ([][]string, error) {
	forms, err := c.connectors(ctx)
	if err != nil {
		return nil, err
	}
	var out [][]string
	for _, f := range forms {
		out = append(out, []string{f.Type, f.Category, f.Name})
	}
	for _, kind := range []string{kindSource, kindDestination} {
		list, err := pages[map[string]any](ctx, c, "/connector-definitions?category="+kind, "connectors")
		if err != nil {
			return nil, err
		}
		for _, d := range list {
			name := strings.ToLower(str(d["connector_type"]))
			if forms[kind+"/"+name] == nil {
				out = append(out, []string{name, kind, str(d["connector_name"])})
			}
		}
	}
	slices.SortFunc(out, func(a, b []string) int { return strings.Compare(a[1]+a[0], b[1]+b[0]) })
	return out, nil
}

// Reload copies tables of a connection again, or the part between two keys.
func (c *Client) Reload(ctx context.Context, id string, tables []string, from, to string) error {
	var ids []string
	known := map[string][]string{}
	for page := 1; ; page++ {
		var part []streamRow
		if err := c.Do(ctx, http.MethodGet, fmt.Sprintf("/connections/%s/streams?page=%d&page_size=%d", id, page, pageSize), nil, &part); err != nil {
			return err
		}
		for _, t := range part {
			known[t.Table] = append(known[t.Table], t.ID)
			if t.Schema != "" {
				known[t.Schema+"."+t.Table] = append(known[t.Schema+"."+t.Table], t.ID)
			}
		}
		if len(part) < pageSize {
			break
		}
	}
	for _, t := range tables {
		switch len(known[t]) {
		case 1:
			ids = append(ids, known[t][0])
		case 0:
			return fmt.Errorf("the connection does not copy a table %q", t)
		default:
			return fmt.Errorf("the connection copies more than one table %q. Write its schema too", t)
		}
	}
	return c.Do(ctx, http.MethodPost, "/capture/connections/"+id+"/reload", map[string]any{"stream_ids": ids, "key_from": key(from), "key_to": key(to)}, nil)
}

// key sends a whole number as a number, as the source has it.
func key(text string) any {
	if text == "" {
		return nil
	}
	var n int64
	if _, err := fmt.Sscanf(text, "%d", &n); err == nil && fmt.Sprint(n) == text {
		return n
	}
	return text
}

// Run is one comparison of a table with its copy.
type Run struct {
	ID         string `json:"proof_run_id"`
	Connection string `json:"connection_name"`
	Table      string `json:"table_ref"`
	Verdict    string `json:"verdict"`
	Status     string `json:"status"`
	Reason     string `json:"reason"`
	Started    string `json:"started_at"`
}

// Result is the verdict, or how far the comparison is.
func (r Run) Result() string {
	if r.Verdict != "" {
		return r.Verdict
	}
	return r.Status
}

func (c *Client) Runs(ctx context.Context) ([]Run, error) {
	var out []Run
	err := c.Do(ctx, http.MethodGet, "/proofs/runs", nil, &out)
	return out, err
}

func (c *Client) Run(ctx context.Context, id string) (*Run, error) {
	var out Run
	return &out, c.Do(ctx, http.MethodGet, "/proofs/runs/"+id, nil, &out)
}

func (c *Client) Compare(ctx context.Context, id, table string, repair bool) (*Run, error) {
	var out Run
	return &out, c.Do(ctx, http.MethodPost, "/proofs/runs", map[string]any{"connection_id": id, "table_ref": strings.ToLower(table), "repair": repair}, &out)
}
