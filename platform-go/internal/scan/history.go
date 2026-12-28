package scan

import (
	"cmp"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/cost"
)

// Query is one finished query of a warehouse.
type Query struct {
	At      time.Time
	User    string
	SQL     string
	Seconds float64
	Bytes   int64    // read
	Units   *float64 // credits of Snowflake, terabytes billed of BigQuery; nil: not known
	Failed  bool
}

// History adds up a query history. It keeps shapes of queries, not their text.
type History struct {
	Engine string
	Unit   string  // what Units are: credits or TB
	Price  float64 // of a unit in USD; 0: not given
	Idle   *float64

	n, failed, repeated, unknown, unread int
	units, failedUnits, repeatedUnits    float64
	stars                                int
	starBytes                            int64
	from, to                             time.Time
	last                                 map[string]time.Time
	shapes                               map[string]*shape
}

type shape struct {
	text  string
	n     int
	units float64
	known bool
	bytes int64
	users map[string]bool
}

const (
	repeatWithin = time.Hour
	mostShapes   = 100_000
	largeRead    = 1 << 30
)

// Add takes the queries in the order of their time.
func (h *History) Add(q Query) {
	if h.shapes == nil {
		h.shapes, h.last = map[string]*shape{}, map[string]time.Time{}
	}
	h.n++
	if h.from.IsZero() || q.At.Before(h.from) {
		h.from = q.At
	}
	if q.At.After(h.to) {
		h.to = q.At
	}
	units := 0.0
	if q.Units == nil {
		h.unknown++
	} else {
		units = *q.Units
		h.units += units
	}
	text, exact, all, ok := cost.Shown(h.Engine, q.SQL)
	switch {
	case !ok:
		h.unread++
		text = "(a query that could not be read)"
	case q.Failed: // counts once, as failed
	default:
		if before, seen := h.last[exact]; seen && q.At.Sub(before) <= repeatWithin && (strings.HasPrefix(text, "select") || strings.HasPrefix(text, "with")) && q.Bytes > 0 {
			h.repeated++
			h.repeatedUnits += units
		}
		if len(h.last) < mostShapes*10 {
			h.last[exact] = q.At
		}
		if all && q.Bytes > largeRead {
			h.stars++
			h.starBytes += q.Bytes
		}
	}
	if q.Failed {
		h.failed++
		h.failedUnits += units
	}
	s := h.shapes[text]
	if s == nil {
		if len(h.shapes) >= mostShapes {
			text = "(all other queries)"
		}
		if s = h.shapes[text]; s == nil {
			s = &shape{text: text, users: map[string]bool{}}
			h.shapes[text] = s
		}
	}
	s.n++
	s.units += units
	s.known = s.known || q.Units != nil
	s.bytes += q.Bytes
	if len(s.users) < 100 {
		s.users[q.User] = true
	}
}

func (h *History) money(units float64) string {
	out := fmt.Sprintf("%.2f %s", units, h.Unit)
	if h.Price > 0 {
		out += fmt.Sprintf(" (%.2f USD)", units*h.Price)
	}
	return out
}

// Report says where the money went for nothing.
func (h *History) Report(of string) *Report {
	r := &Report{Title: "Waste in the query history of a warehouse", Of: of, Taken: time.Now()}
	r.fact("Queries", "%d", h.n)
	if h.n == 0 {
		r.find(Unknown, "There is no query in this time.", "", "Look back further with --days, or check the rights of the login.")
		return r
	}
	r.fact("From", "%s", h.from.UTC().Format(time.DateOnly))
	r.fact("To", "%s", h.to.UTC().Format(time.DateOnly))
	used := h.unknown < h.n
	if used {
		r.fact("Used", "%s", h.money(h.units))
	}
	cause := func(n int, units float64, what, why, do string) {
		if n == 0 {
			return
		}
		level := Look
		if used && units > h.units/20 {
			level = Problem
		}
		if used {
			what += ", " + h.money(units)
		}
		r.find(level, what+".", why, do)
	}
	cause(h.failed, h.failedUnits, some(h.failed, "query", "queries")+" failed", "What they read until then is paid for, and gives nothing.", "Look at the ones that fail again and again.")
	cause(h.repeated, h.repeatedUnits, some(h.repeated, "query", "queries")+" ran again within an hour, letter for letter the same", "If a result up to an hour old is good enough, the second run is not needed.", "Keep the result, or refresh less often.")
	if h.stars > 0 {
		r.find(Look, fmt.Sprintf("%s with SELECT * read more than 1 GB each, together %s.", some(h.stars, "query", "queries"), size(h.starBytes)), "A warehouse reads only the columns that a query names.", "Name the columns that are needed.")
	}
	if h.Idle != nil && *h.Idle > 0 {
		level := Look
		if *h.Idle > h.units/5 {
			level = Problem
		}
		r.find(level, h.money(*h.Idle)+" went to warehouses that ran and did nothing.", "They wait for the next query and are paid for meanwhile.", "Let them stop after a shorter time (AUTO_SUSPEND).")
	}
	if h.unknown > 0 {
		r.find(Unknown, fmt.Sprintf("The use of %s is not known.", some(h.unknown, "query", "queries")), "The warehouse has not worked it out yet, or bills it another way. The sums leave it out.", "")
	}
	if h.unread > 0 {
		r.find(Unknown, some(h.unread, "query", "queries")+" could not be read.", "Only the parts about their text leave them out.", "")
	}
	if len(r.Findings) == 0 {
		r.find(Fine, "No failed or repeated queries.", "", "")
	}
	all := make([]*shape, 0, len(h.shapes))
	for _, s := range h.shapes {
		all = append(all, s)
	}
	slices.SortFunc(all, func(a, b *shape) int {
		return cmp.Or(cmp.Compare(b.units, a.units), cmp.Compare(b.bytes, a.bytes), cmp.Compare(b.n, a.n), cmp.Compare(a.text, b.text))
	})
	list := Table{Title: "The most expensive queries, without the values in them", Head: []string{"Query", "Runs", "People", "Read", "Used"}}
	for _, s := range all[:min(25, len(all))] {
		units, text := Unknown, s.text
		if s.known {
			units = h.money(s.units)
		}
		if len(text) > 400 {
			text = strings.ToValidUTF8(text[:400], "") + " …"
		}
		list.Rows = append(list.Rows, []string{text, fmt.Sprint(s.n), fmt.Sprint(len(s.users)), size(s.bytes), units})
	}
	r.Tables = append(r.Tables, list)
	r.Limits = append(r.Limits, "The groups can overlap: a repeated query can also be one with SELECT *. Do not add them up.")
	if h.Price == 0 && used {
		r.Limits = append(r.Limits, "Prices differ from contract to contract, so amounts in USD appear only when you give your price.")
	}
	return r
}

// HistoryFile reads a history that somebody exported as CSV. The first line names the columns:
// time and query are needed; user, seconds, bytes, units and failed are used when they are there.
func (h *History) HistoryFile(in io.Reader) error {
	c := csv.NewReader(in)
	c.ReuseRecord = true
	head, err := c.Read()
	if err != nil {
		return errors.New("the file has no first line with names of columns")
	}
	at := map[string]int{}
	for i, n := range head {
		at[strings.ToLower(strings.TrimSpace(strings.TrimPrefix(n, "\ufeff")))] = i
	}
	for _, need := range []string{"time", "query"} {
		if _, ok := at[need]; !ok {
			return fmt.Errorf("the first line of the file needs a column %q. It can also have user, seconds, bytes, units and failed", need)
		}
	}
	get := func(row []string, name string) string {
		if i, ok := at[name]; ok {
			return strings.TrimSpace(row[i])
		}
		return ""
	}
	var all []Query
	for {
		row, err := c.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		line, _ := c.FieldPos(0)
		if err != nil {
			return errors.New("the file is not valid CSV") // the error could repeat a query
		}
		q := Query{User: get(row, "user"), SQL: strings.Clone(get(row, "query"))}
		if q.At, err = when(get(row, "time")); err != nil {
			return fmt.Errorf("line %d: the time must look like 2026-12-26T10:00:00Z", line)
		}
		for name, into := range map[string]func(string) error{
			"seconds": func(s string) (err error) { q.Seconds, err = strconv.ParseFloat(s, 64); return },
			"bytes":   func(s string) (err error) { q.Bytes, err = strconv.ParseInt(s, 10, 64); return },
			"units": func(s string) error {
				v, err := strconv.ParseFloat(s, 64)
				q.Units = &v
				return err
			},
			"failed": func(s string) (err error) { q.Failed, err = strconv.ParseBool(strings.ToLower(s)); return },
		} {
			if s := get(row, name); s != "" {
				if err := into(s); err != nil {
					return fmt.Errorf("line %d: %s is not valid", line, name)
				}
			}
		}
		all = append(all, q)
	}
	slices.SortStableFunc(all, func(a, b Query) int { return a.At.Compare(b.At) })
	for _, q := range all {
		h.Add(q)
	}
	return nil
}

func when(s string) (time.Time, error) {
	for _, f := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05.999999999 -0700", "2006-01-02 15:04:05.999999 MST"} {
		if t, err := time.Parse(f, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, errors.New("not a time")
}
