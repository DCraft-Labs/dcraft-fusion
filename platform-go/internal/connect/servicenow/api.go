package servicenow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
)

// cell is a value as ServiceNow stores it (times are UTC, references are IDs) and as it shows it.
type cell struct{ Value, Display string }

func (c *cell) UnmarshalJSON(raw []byte) error {
	raw = bytes.TrimSpace(raw)
	switch {
	case string(raw) == "null":
		return nil
	case raw[0] == '{':
		var both struct {
			Value   *string `json:"value"`
			Display *string `json:"display_value"`
		}
		if err := json.Unmarshal(raw, &both); err != nil {
			return err
		}
		if both.Value != nil {
			c.Value = *both.Value
		}
		if both.Display != nil {
			c.Display = *both.Display
		}
		return nil
	case raw[0] == '"':
		if err := json.Unmarshal(raw, &c.Value); err != nil {
			return err
		}
	default:
		c.Value = string(raw)
	}
	c.Display = c.Value
	return nil
}

type record map[string]cell

func (r record) get(name string) string { return strings.TrimSpace(r[name].Value) }

func (r record) id() string { return r.get("sys_id") }

// list splits a list of IDs or names.
func (r record) list(name string) []string { return appkit.Words(r.get(name)) }

// ask is a question to one table.
type ask struct {
	table, query string
	fields       []string // empty means all
	need         []string // columns that every row must bring
	more         []string // columns that not every ServiceNow has
	display      bool     // also as ServiceNow shows the values
	size         int      // of a page
}

// errHeld means that ServiceNow holds something back from this login.
var errHeld = errors.New("give the login a role that may read the whole table")

var errBroken = errors.New("ServiceNow broke off an answer. It gives each question only a limited time")

// where joins conditions. ServiceNow leaves out a condition that it does not understand and
// answers the rest, so the answers are checked in rows.
func where(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), "^")
}

func in(column string, values []string) string { return column + "IN" + strings.Join(values, ",") }

// since asks for what changed after a moment, counted back from now: ServiceNow reads a clock time
// in the time zone of the login, and a wrong one would skip changes.
// https://www.servicenow.com/docs/r/platform-user-interface/r_OpAvailableFiltersQueries.html
func (g *source) since(column string, at time.Time) string {
	back := int(g.c.Time().Sub(at)/time.Minute) + 2
	return column + "RELATIVEGT@minute@ago@" + strconv.Itoa(max(back, 2))
}

func (g *source) call(ctx context.Context, a ask, after string, limit int, count bool) ([]record, http.Header, error) {
	q := url.Values{"sysparm_limit": {strconv.Itoa(limit)}, "sysparm_exclude_reference_link": {"true"}, "sysparm_suppress_pagination_header": {"true"},
		"sysparm_no_count": {strconv.FormatBool(!count)}}
	if len(a.fields) > 0 {
		q.Set("sysparm_fields", strings.Join(append([]string{"sys_id"}, a.fields...), ","))
	}
	if a.display && !count {
		q.Set("sysparm_display_value", "all")
	}
	seek := ""
	if after != "" {
		seek = "sys_id>" + after
	}
	q.Set("sysparm_query", where(a.query, seek, "ORDERBYsys_id"))
	var out struct {
		Result *[]record
		Error  json.RawMessage
	}
	res, err := g.c.JSON(ctx, http.MethodGet, g.base+"/api/now/table/"+url.PathEscape(a.table)+"?"+q.Encode(), nil, &out)
	if err != nil {
		if s := appkit.Status(err); s == http.StatusForbidden || s == http.StatusNotFound || s == http.StatusBadRequest {
			return nil, nil, fmt.Errorf("the table %s does not exist or this login may not read it: %w", a.table, err)
		}
		return nil, nil, fmt.Errorf("the table %s: %w", a.table, err)
	}
	// When its time is up, ServiceNow ends an answer that it had begun with an error inside.
	if len(out.Error) > 0 && string(out.Error) != "null" || out.Result == nil {
		return nil, nil, fmt.Errorf("the table %s: %w", a.table, errBroken)
	}
	return *out.Result, res.Header, nil
}

func (g *source) page(ctx context.Context, a ask, after string, limit int) ([]record, error) {
	list, _, err := g.call(ctx, a, after, limit, false)
	return list, err
}

// count says how many rows there are, those that this login may not read included.
func (g *source) count(ctx context.Context, a ask, after string) (int, error) {
	a.fields = []string{"sys_id"}
	_, h, err := g.call(ctx, a, after, 1, true)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(h.Get("X-Total-Count"))
	if err != nil {
		return 0, fmt.Errorf("ServiceNow did not say how many rows the table %s has", a.table)
	}
	return n, nil
}

func (a ask) hidden(n int) error {
	return connect.Fatal(fmt.Errorf("this login may not read every row of the table %s: ServiceNow holds back %d. Rights that are worked out from a part would be wrong, "+
		"so nothing is copied: %w", a.table, n, errHeld))
}

func (a ask) complete(list []record) error {
	for _, r := range list {
		if r.id() == "" {
			return connect.Fatal(fmt.Errorf("this login may not read the column sys_id of the table %s: %w", a.table, errHeld))
		}
		for _, f := range a.need {
			if _, ok := r[f]; !ok { // ServiceNow leaves out what the login may not read, without an error
				return connect.Fatal(fmt.Errorf("this login may not read the column %s of the table %s: %w", f, a.table, errHeld))
			}
		}
	}
	return nil
}

// rows hands over all rows after the given ID, page by page in the order of their IDs. Counting
// pages by offset would skip rows when others are deleted meanwhile.
//
// ServiceNow takes the limit first and removes the rows that the login may not read afterwards.
// So a full page hides nothing, and a short one is compared with the count, which knows no rights.
func (g *source) rows(ctx context.Context, a ask, after string, take func([]record) error) error {
	limit, before := a.size, map[string]bool{}
	if limit == 0 {
		limit = 2000
	}
	for {
		list, err := g.page(ctx, a, after, limit)
		for n := 0; err == nil && len(list) < limit; n++ {
			var total int
			if total, err = g.count(ctx, a, after); err != nil || total <= len(list) {
				break
			}
			if n == 3 { // not only rows that were added in between
				return a.hidden(total - len(list))
			}
			list, err = g.page(ctx, a, after, limit)
		}
		if err != nil {
			// Too slow or too large: smaller pages may work.
			if limit > 1 && ctx.Err() == nil && (errors.Is(err, errBroken) || errors.Is(err, appkit.ErrTooLarge) || appkit.Status(err) >= 500) {
				limit = max(1, limit/4)
				continue
			}
			return err
		}
		if err := a.complete(list); err != nil {
			return err
		}
		now := make(map[string]bool, len(list))
		for _, r := range list {
			if before[r.id()] || now[r.id()] || r.id() == after {
				return fmt.Errorf("ServiceNow gave the same rows of the table %s twice", a.table)
			}
			now[r.id()] = true
		}
		if len(list) > 0 {
			after, before = list[len(list)-1].id(), now
			if err := take(list); err != nil {
				return err
			}
		}
		if len(list) < limit {
			return nil
		}
	}
}

// probe makes sure that columns with conditions can be read. ServiceNow can also show a column that
// the login may not read as empty, and an empty condition would open an article to more people. A
// condition of the question knows no rights, so rows that are not empty must not look empty.
func (g *source) probe(ctx context.Context, table string, columns []string) error {
	for _, c := range columns {
		a := ask{table: table, query: c + "ISNOTEMPTY", fields: []string{c}, size: 20}
		list, err := g.page(ctx, a, "", a.size)
		if err != nil {
			return err
		}
		for _, r := range list {
			if r.get(c) == "" {
				return connect.Fatal(fmt.Errorf("this login may not read the column %s of the table %s: %w", c, table, errHeld))
			}
		}
	}
	return nil
}

// byID hands over the rows with these IDs that exist. Fewer than asked for means that they are
// gone: rows that are only hidden from this login are an error.
func (g *source) byID(ctx context.Context, a ask, ids []string, take func([]record) error) error {
	query := a.query
	for part := range slices.Chunk(ids, 50) { // an address must not get too long
		a.query, a.size = where(query, in("sys_id", part)), 51 // never full
		if err := g.rows(ctx, a, "", take); err != nil {
			return err
		}
	}
	return nil
}

// mirror keeps a copy of a table in memory. For a large one only the changes are read. ServiceNow
// has no reliable list of deletes, but a delete shows in the number of rows.
type mirror[T any] struct {
	ask
	take func(record) (T, bool) // what to keep of a row, and whether the row matters
	all  string                 // the condition for the changes, where rows can stop to matter
	rows map[string]T
	from time.Time // on the clock of ServiceNow: everything before is known
	full time.Time
}

const overlap = 10 * time.Minute // a change can become visible later than its time says

func (m *mirror[T]) refresh(ctx context.Context, g *source) error {
	if m.size == 0 {
		m.size = 5000
	}
	if m.rows == nil || len(m.rows) < m.size || time.Since(m.full) > time.Hour {
		return m.load(ctx, g)
	}
	for range 2 { // a row can be added between the two questions
		start, a := g.c.Time(), m.ask
		a.query = where(m.all, g.since("sys_updated_on", m.from.Add(-overlap)))
		if err := g.rows(ctx, a, "", func(list []record) error { m.put(m.rows, list); return nil }); err != nil {
			return err
		}
		m.from = start
		total, err := g.count(ctx, m.ask, "")
		if err != nil {
			return err
		}
		if total == len(m.rows) {
			return nil
		}
		if total < len(m.rows) {
			break
		}
	}
	return m.load(ctx, g)
}

func (m *mirror[T]) load(ctx context.Context, g *source) error {
	start, fresh := g.c.Time(), map[string]T{}
	if err := g.rows(ctx, m.ask, "", func(list []record) error { m.put(fresh, list); return nil }); err != nil {
		return err
	}
	m.rows, m.from, m.full = fresh, start, time.Now()
	return nil
}

func (m *mirror[T]) put(into map[string]T, list []record) {
	for _, r := range list {
		if v, ok := m.take(r); ok {
			into[r.id()] = v
		} else {
			delete(into, r.id())
		}
	}
}
