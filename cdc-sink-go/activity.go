package main

// Activity history for the dashboard: per-minute insert/update/delete counts for the connection and for each table,
// and the last commits. Recording costs O(tables in the batch) on the commit path (the per-op pass over the events
// runs in the prepare workers); the payload is built and published by the 5s stats goroutine.

import (
	"cmp"
	"slices"
	"time"
)

const (
	activityMinutes         = 60
	activityCommits         = 50
	activityTablesPerCommit = 100 // bounds the payload for batches that touch very many tables
	isoMinute               = "2006-01-02T15:04:00Z"
	isoMillis               = "2006-01-02T15:04:05.000Z"
)

type opCounts struct {
	Inserts int64 `json:"inserts"`
	Updates int64 `json:"updates"`
	Deletes int64 `json:"deletes"`
}

func (c opCounts) total() int64 { return c.Inserts + c.Updates + c.Deletes }

func (c *opCounts) add(o opCounts) {
	c.Inserts += o.Inserts
	c.Updates += o.Updates
	c.Deletes += o.Deletes
}

// countOps splits a table batch by CDC operation. Snapshot rows count as inserts.
func countOps(evs []Event) (c opCounts) {
	for i := range evs {
		switch {
		case evs[i].Snap:
			c.Inserts++
		case evs[i].Op == 'U':
			c.Updates++
		case evs[i].Op == 'D':
			c.Deletes++
		default:
			c.Inserts++
		}
	}
	return c
}

// hourRing holds one bucket per minute of the last hour. min is the unix minute a slot belongs to.
type hourRing struct {
	min [activityMinutes]int64
	n   [activityMinutes]opCounts
}

func (r *hourRing) add(min int64, c opCounts) {
	i := min % activityMinutes
	if r.min[i] != min {
		r.min[i], r.n[i] = min, opCounts{}
	}
	r.n[i].add(c)
}

func (r *hourRing) at(min int64) opCounts {
	if i := min % activityMinutes; r.min[i] == min {
		return r.n[i]
	}
	return opCounts{}
}

func (r *hourRing) sum(cur int64) (c opCounts) {
	for i := range r.min {
		if r.min[i] > 0 && cur-r.min[i] < activityMinutes {
			c.add(r.n[i])
		}
	}
	return c
}

type tableActivity struct {
	source, dest string // set once at creation
	lastCommit   time.Time
	ring         hourRing
}

type tableRows struct {
	t    *tableActivity
	rows int64
}

type commitRecord struct {
	seq    int64
	at     time.Time
	dur    time.Duration
	ops    opCounts
	tables []tableRows // immutable once recorded
}

type ActivityMinute struct {
	T string `json:"t"`
	opCounts
}

type ActivityTable struct {
	Table            string `json:"table"`
	DestinationTable string `json:"destination_table"`
	LastCommitAt     string `json:"last_commit_at"`
	Inserts1h        int64  `json:"inserts_1h"`
	Updates1h        int64  `json:"updates_1h"`
	Deletes1h        int64  `json:"deletes_1h"`
}

type ActivityCommitTable struct {
	Table            string `json:"table"`
	DestinationTable string `json:"destination_table"`
	Rows             int64  `json:"rows"`
}

type ActivityCommit struct {
	Seq        int64  `json:"seq"`
	At         string `json:"at"`
	DurationMs int64  `json:"duration_ms"`
	opCounts
	Tables      []ActivityCommitTable `json:"tables"`
	TablesTotal int                   `json:"tables_total,omitempty"` // set only when Tables was cut
}

// ActivityPayload is published every 5s to Redis key "fusion:sink:activity:{conn_id}".
type ActivityPayload struct {
	UpdatedAt string           `json:"updated_at"`
	Minutes   []ActivityMinute `json:"minutes"`
	Tables    []ActivityTable  `json:"tables"`
	Commits   []ActivityCommit `json:"commits"`
}

// sourceName is "source_schema.source_table". CDC tasks carry no source table name, so the destination table's name
// stands in (the control plane maps it back through the stream configuration).
func sourceName(dest string, tb *TableBatch) string {
	if tb.SourceSchema == "" {
		return dest
	}
	name := tb.SourceTable
	if name == "" {
		name = tb.Table
	}
	return tb.SourceSchema + "." + name // concatenation copies: nothing keeps the task payload alive
}

// Activity builds the payload. Minutes start when this sink began serving the connection: earlier ones are unknown,
// not zero.
func (s *ConnStats) Activity(now time.Time) ActivityPayload {
	now = now.UTC()
	cur := now.Unix() / 60
	out := ActivityPayload{UpdatedAt: now.Format(time.RFC3339), Tables: []ActivityTable{}, Commits: []ActivityCommit{}}
	var commits []commitRecord

	s.mu.Lock()
	for m := max(s.startMin, cur-activityMinutes+1); m <= cur; m++ {
		out.Minutes = append(out.Minutes, ActivityMinute{T: time.Unix(m*60, 0).UTC().Format(isoMinute), opCounts: s.ring.at(m)})
	}
	for _, t := range s.tables {
		c := t.ring.sum(cur)
		out.Tables = append(out.Tables, ActivityTable{Table: t.source, DestinationTable: t.dest,
			LastCommitAt: t.lastCommit.Format(time.RFC3339), Inserts1h: c.Inserts, Updates1h: c.Updates, Deletes1h: c.Deletes})
	}
	for i := 1; i <= min(s.recorded, activityCommits); i++ {
		commits = append(commits, s.recent[(s.recorded-i)%activityCommits])
	}
	s.mu.Unlock()

	slices.SortFunc(out.Tables, func(a, b ActivityTable) int { return cmp.Compare(a.DestinationTable, b.DestinationTable) })
	for _, c := range commits { // newest first
		rows := slices.Clone(c.tables)
		slices.SortFunc(rows, func(a, b tableRows) int {
			return cmp.Or(cmp.Compare(b.rows, a.rows), cmp.Compare(a.t.dest, b.t.dest))
		})
		ac := ActivityCommit{Seq: c.seq, At: c.at.Format(isoMillis), DurationMs: c.dur.Milliseconds(), opCounts: c.ops}
		if len(rows) > activityTablesPerCommit {
			ac.TablesTotal = len(rows)
			rows = rows[:activityTablesPerCommit]
		}
		ac.Tables = make([]ActivityCommitTable, len(rows))
		for i, r := range rows {
			ac.Tables[i] = ActivityCommitTable{Table: r.t.source, DestinationTable: r.t.dest, Rows: r.rows}
		}
		out.Commits = append(out.Commits, ac)
	}
	return out
}
