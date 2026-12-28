package cost

import (
	"context"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sync/atomic"
	"time"

	"dcraft/platform/internal/cp"
)

const (
	refreshPartitions = time.Minute
	retryPartitions   = 5 * time.Second
	// A row can become visible a little after its measured_at, so each refresh looks back.
	lookBack = 5 * time.Minute
)

// partitionStore keeps the partition sizes of the customer's tables. They are too large for
// the policy bundle, which is rebuilt every few seconds, so they are fetched apart from it:
// everything at the start, then once a minute what was measured since. Until both have
// arrived for a new measurement, measured_at differs and the estimate is "low".
type partitionStore struct {
	tables atomic.Pointer[partitionSizes] // replaced, never changed
	newest time.Time
}

type partitionSizes map[string]*tablePartitions

type tablePartitions struct {
	measuredAt time.Time
	complete   bool // false when only the largest partitions are listed
	columns    []string
	list       []partition
}

// partition holds one value per column, "" where it is not known.
type partition struct {
	values []string
	bytes  int64
}

// partitionRow is one table as the control plane sends it. Values maps the source column
// (created_at, not day(created_at)) to 2026, 2026-12, 2026-12-01 or 2026-12-01-05.
type partitionRow struct {
	TableRef   string    `json:"table_ref"`
	MeasuredAt time.Time `json:"measured_at"`
	Partitions []struct {
		Values map[string]string `json:"values"`
		Bytes  int64             `json:"bytes"`
	} `json:"partitions"`
	Complete bool `json:"partitions_complete"`
}

func newPartitionStore() *partitionStore {
	s := &partitionStore{}
	s.tables.Store(&partitionSizes{})
	return s
}

func (s *partitionStore) keep(ctx context.Context, client *cp.Client, bankID *string) {
	failing := false
	for {
		err := s.refresh(ctx, client, bankID)
		if ctx.Err() != nil {
			return
		}
		if (err != nil) != failing {
			failing = err != nil
			slog.Warn("reading partition sizes", "working", !failing, "err", err)
		}
		wait := refreshPartitions
		if failing {
			wait = retryPartitions
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// refresh reads page by page, oldest measurement first. After an error it keeps the pages it
// has, and the next refresh goes on from there.
func (s *partitionStore) refresh(ctx context.Context, client *cp.Client, bankID *string) error {
	tables, changed := maps.Clone(*s.tables.Load()), false
	defer func() {
		if changed {
			s.tables.Store(&tables)
		}
	}()
	query := url.Values{}
	if bankID != nil {
		query.Set("bank_id", *bankID)
	}
	if !s.newest.IsZero() {
		query.Set("since", s.newest.Add(-lookBack).Format(time.RFC3339Nano))
	}
	for {
		var page struct {
			Tables []partitionRow `json:"tables"`
			Next   *struct {
				Since time.Time `json:"since"`
				After string    `json:"after"`
			} `json:"next"`
		}
		if _, err := client.Do(ctx, http.MethodGet, "/cost/partitions?"+query.Encode(), nil, nil, &page); err != nil {
			return err
		}
		for _, row := range page.Tables {
			if old := tables[row.TableRef]; old == nil || !old.measuredAt.Equal(row.MeasuredAt) {
				tables[row.TableRef], changed = row.compact(), true
			}
			if row.MeasuredAt.After(s.newest) {
				s.newest = row.MeasuredAt
			}
		}
		if page.Next == nil {
			return nil
		}
		query.Set("since", page.Next.Since.Format(time.RFC3339Nano))
		query.Set("after", page.Next.After)
	}
}

// compact stores the column names once per table: a customer can have a million partitions.
func (r partitionRow) compact() *tablePartitions {
	names := map[string]bool{}
	for _, p := range r.Partitions {
		for c := range p.Values {
			names[c] = true
		}
	}
	out := &tablePartitions{measuredAt: r.MeasuredAt, complete: r.Complete,
		columns: slices.Sorted(maps.Keys(names)), list: make([]partition, len(r.Partitions))}
	for i, p := range r.Partitions {
		values := make([]string, len(out.columns))
		for j, c := range out.columns {
			values[j] = p.Values[c]
		}
		out.list[i] = partition{values, p.Bytes}
	}
	return out
}

// value gives a partition's value of a column. ok is false when it is not known.
func (t *tablePartitions) value(p partition, column string) (v string, ok bool) {
	if i := slices.Index(t.columns, column); i >= 0 {
		v = p.values[i]
	}
	return v, v != ""
}
