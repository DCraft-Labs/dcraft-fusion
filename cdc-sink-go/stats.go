package main

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// SinkStatsPayload is published every 5s to Redis key "fusion:sink:stats:{conn_id}".
type SinkStatsPayload struct {
	EventsApplied  int64   `json:"events_applied"`
	EventsPerSec   float64 `json:"events_per_sec"`
	EventsLastHour int64   `json:"events_last_hour"`
	Commits        int64   `json:"commits"`
	LastCommitAt   string  `json:"last_commit_at,omitempty"`
	Errors         int64   `json:"errors"`
	LastError      string  `json:"last_error,omitempty"`
	LastErrorAt    string  `json:"last_error_at,omitempty"`
	DeadLetters    int64   `json:"dead_letters"` // messages set aside in fusion:sink:dead:{conn_id}
	Misfits        int64   `json:"misfits"`      // values kept in _cdc_misfits
	Epoch          uint64  `json:"epoch,omitempty"`
	SafePos        *Pos    `json:"safe_pos,omitempty"`    // every change up to here is in the lake
	PositionTS     int64   `json:"position_ts,omitempty"` // source time of the newest change, in milliseconds
	UpdatedAt      string  `json:"updated_at"`
}

type ConnStats struct {
	conn          string
	eventsApplied atomic.Int64
	commits       atomic.Int64
	errors        atomic.Int64
	lastCommitNs  atomic.Int64
	deadLetters   atomic.Int64
	misfits       atomic.Int64
	position      atomic.Pointer[Mark]

	errMu       sync.Mutex
	lastError   string
	lastErrorAt time.Time

	mu       sync.Mutex // guards everything below (see activity.go)
	startMin int64      // unix minute this sink began serving the connection
	ring     hourRing
	tables   map[string]*tableActivity // by destination "ns.name"
	recent   [activityCommits]commitRecord
	recorded int // commits ever put into recent
}

func newConnStats(conn string) *ConnStats {
	return &ConnStats{conn: conn, startMin: time.Now().Unix() / 60, tables: map[string]*tableActivity{}}
}

// RecordCommit accounts one committed batch. tables is keyed by destination "ns.name" with Counts already set;
// dur is how long the commit took. O(tables), no per-event work.
func (s *ConnStats) RecordCommit(tables map[string]*TableBatch, dur time.Duration) {
	now := time.Now().UTC()
	rec := commitRecord{seq: s.commits.Add(1), at: now, dur: dur, tables: make([]tableRows, 0, len(tables))}

	s.mu.Lock()
	for dest, tb := range tables {
		n := tb.Counts.total()
		if n == 0 {
			continue
		}
		t := s.tables[dest]
		if t == nil {
			t = &tableActivity{source: sourceName(dest, tb), dest: dest}
			s.tables[dest] = t
		}
		t.lastCommit = now
		t.ring.add(now.Unix()/60, tb.Counts)
		rec.ops.add(tb.Counts)
		rec.tables = append(rec.tables, tableRows{t: t, rows: n})
	}
	if events := rec.ops.total(); events > 0 { // a batch with no events (snapshot marker) is not a data commit
		s.ring.add(now.Unix()/60, rec.ops)
		s.recent[s.recorded%activityCommits] = rec
		s.recorded++
	}
	s.mu.Unlock()

	s.eventsApplied.Add(rec.ops.total())
	s.lastCommitNs.Store(now.UnixNano())
}

// RecordPosition notes how far the lake is. It moves with every batch, also for tables without changes.
func (s *ConnStats) RecordPosition(at Mark) {
	if at.Pos != (Pos{}) {
		s.position.Store(&at)
	}
}

func (s *ConnStats) eventsLastHour(now time.Time) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ring.sum(now.Unix() / 60).total()
}

func (s *ConnStats) RecordError(err error) {
	if err == nil {
		return
	}
	s.errors.Add(1)
	s.errMu.Lock()
	s.lastError = failureText(err) // people read it, and it may not hold values of rows
	s.lastErrorAt = time.Now().UTC()
	s.errMu.Unlock()
}

func (s *ConnStats) Snapshot(prevApplied int64, intervalSec float64) (SinkStatsPayload, int64) {
	cur := s.eventsApplied.Load()
	rate := 0.0
	if intervalSec > 0 && cur >= prevApplied {
		rate = float64(cur-prevApplied) / intervalSec
	}
	var lastCommit string
	if ns := s.lastCommitNs.Load(); ns > 0 {
		lastCommit = time.Unix(0, ns).UTC().Format(time.RFC3339)
	}
	s.errMu.Lock()
	le, leAt := s.lastError, ""
	if !s.lastErrorAt.IsZero() {
		leAt = s.lastErrorAt.Format(time.RFC3339)
	}
	s.errMu.Unlock()

	now := time.Now().UTC()
	out := SinkStatsPayload{
		EventsApplied:  cur,
		EventsPerSec:   rate,
		EventsLastHour: s.eventsLastHour(now),
		Commits:        s.commits.Load(),
		LastCommitAt:   lastCommit,
		Errors:         s.errors.Load(),
		LastError:      le,
		LastErrorAt:    leAt,
		DeadLetters:    s.deadLetters.Load(),
		Misfits:        s.misfits.Load(),
		UpdatedAt:      now.Format(time.RFC3339),
	}
	if at := s.position.Load(); at != nil {
		out.Epoch, out.SafePos, out.PositionTS = at.Epoch, &at.Pos, at.TS
	}
	return out, cur
}

func (s *ConnStats) StartPublisher(ctx context.Context, rdb *redis.Client) {
	key := "fusion:sink:stats:" + s.conn
	activityKey := "fusion:sink:activity:" + s.conn
	go func() {
		var prev int64
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				snap, cur := s.Snapshot(prev, 5.0)
				prev = cur
				if b, err := json.Marshal(snap); err == nil {
					_ = rdb.Set(ctx, key, b, 24*time.Hour).Err()
				}
				if b, err := json.Marshal(s.Activity(time.Now())); err == nil {
					_ = rdb.Set(ctx, activityKey, b, 24*time.Hour).Err()
				}
			}
		}
	}()
}
