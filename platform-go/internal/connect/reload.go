package connect

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/contract"
)

// A reload must leave a copy equal to its source, so rows that no longer exist there have to go.
// Between the table's snapshot_begin with "reload": true and snapshot_complete every living row is
// written again, by the load or by a live change. A row that neither of them wrote is gone at the
// source, and is removed at the end. cdc-sink-go/reload.go does the same for Iceberg.
//
// The rule is to keep too much rather than remove too much:
//   - The mark does not move while a reload is unfinished, also when its beginning is sent again.
//     Only a new load, which sends every row again, moves it.
//   - Nothing is removed without snapshot_complete, and only from tables whose reload is complete.
//   - Nothing is removed from a table that missed rows (dead letters, lost messages) or that is
//     filled from more than one table. People are told instead.
//
// The state is in Redis, next to the guard, and changes in the same transaction as the guard.
//
//	fusion:connect:guard:<conn>:reloads   hash: destination table to reloading, as JSON

// Reloader is a destination that can remove the rows a reload did not bring. All methods can be
// called again with the same arguments after a failure.
type Reloader interface {
	// StartReload is called before the first row of a reload is written. The table was filled
	// before, but may be gone. Of the target only the names and the keys are set. id is new for
	// every reload. What it returns is Target.Mark until the end; "" says that there is nothing
	// to remove.
	StartReload(ctx context.Context, t *Target, id string) (mark string, err error)
	// EndReload removes every row that no Apply with this mark wrote, and returns how many. With
	// remove false it only forgets the mark. A mark that it does not know any more is finished:
	// then it must remove nothing.
	EndReload(ctx context.Context, t *Target, mark string, remove bool) (int64, error)
}

// reloading is the reload of one table at the destination.
type reloading struct {
	Schema string   `json:"schema"`
	Table  string   `json:"table"`
	Source string   `json:"source"` // guardName of the table it comes from
	Keys   []string `json:"keys"`
	Mark   string   `json:"mark"`
	// At is the place of its beginning in the stream. After a kill older messages can come once
	// more: their rows do not belong to this reload, and their end does not end it.
	At string `json:"at"`
	// Keep says why nothing may be removed.
	Keep    string `json:"keep,omitempty"`
	Ended   bool   `json:"ended,omitempty"` // only the report is missing
	Removed int64  `json:"removed,omitempty"`
}

func (r *reloading) target(known map[string]*table) *Target {
	if t := known[r.Schema+"."+r.Table]; t != nil {
		return t.out
	}
	return &Target{Schema: r.Schema, Name: r.Table, Keys: r.Keys}
}

func (g *guard) reloads() string { return g.base + ":reloads" }

func (d *delivery) loadReloads(ctx context.Context) error {
	d.reloads = map[string]*reloading{}
	saved, err := d.w.Redis.HGetAll(ctx, d.guard.reloads()).Result()
	if err != nil {
		return fmt.Errorf("Redis: %w", err)
	}
	for name, raw := range saved {
		r := &reloading{}
		if err := json.Unmarshal([]byte(raw), r); err != nil {
			return Fatal(fmt.Errorf("the state of the reload of %s cannot be read: %w", name, err))
		}
		d.reloads[name] = r
	}
	return nil
}

// begin handles snapshot_begin: the guard starts to note changed keys, and a reload is marked.
func (d *delivery) begin(ctx context.Context, at string, m contract.Message) error {
	name, load := guardName(m), loadOf(m)
	fresh, err := d.guard.isNew(ctx, name, load)
	if err != nil {
		return err
	}
	ref := strings.ToLower(m.DestSchema + "." + m.DestTable)
	old := d.reloads[ref]
	var next *reloading
	switch {
	case !m.Reload:
	case old != nil && old.Source != name:
		next = old
		next.Keep = "more than one table is copied into it"
	case fresh:
		if next, err = d.startReload(ctx, at, m); err != nil {
			return err
		}
	case old == nil:
		// Rows of this load were written without a mark, by an older version of this service.
		next = &reloading{Schema: m.DestSchema, Table: m.DestTable, Source: name, Keys: m.PrimaryKeys, At: at,
			Keep: "this reload began before the version that can remove them was installed"}
	}
	err = d.guard.begin(ctx, name, load, fresh, func(p redis.Pipeliner) {
		if next != nil {
			p.HSet(ctx, d.guard.reloads(), ref, string(marshal(next)))
		}
	})
	if err == nil && next != nil {
		d.reloads[ref] = next
	}
	return err
}

func (d *delivery) startReload(ctx context.Context, at string, m contract.Message) (*reloading, error) {
	r := &reloading{Schema: m.DestSchema, Table: m.DestTable, Source: guardName(m), Keys: m.PrimaryKeys, At: at}
	to, ok := d.dest.(Reloader)
	if !ok {
		r.Keep = "this destination cannot tell them apart"
		return r, nil
	}
	var err error
	r.Mark, err = to.StartReload(ctx, &Target{Schema: r.Schema, Name: r.Table, Keys: r.Keys}, strconv.FormatInt(time.Now().UnixNano(), 36))
	if isFatal(err) { // the rows can still be written
		r.Mark, r.Keep, err = "", err.Error(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("preparing the reload of %s.%s: %w", r.Schema, r.Table, err)
	}
	return r, nil
}

// markOf is Target.Mark for the rows of a message.
func (d *delivery) markOf(e entry) string {
	if r := d.reloads[strings.ToLower(e.msg.DestSchema+"."+e.msg.DestTable)]; r != nil && !r.Ended && !earlier(e.id, r.At) {
		return r.Mark
	}
	return ""
}

// keepRows notes that a table missed rows, so that its reload removes nothing. "" is every table.
// It is stored before what was missed is acknowledged.
func (d *delivery) keepRows(ctx context.Context, ref, why string) error {
	for name, r := range d.reloads {
		if ref != "" && name != ref || r.Ended || r.Keep != "" {
			continue
		}
		r.Keep = why
		if err := d.w.Redis.HSet(ctx, d.guard.reloads(), name, string(marshal(r))).Err(); err != nil {
			return fmt.Errorf("Redis: %w", err)
		}
	}
	return nil
}

const (
	switchedOff  = "the table was switched off before its reload had finished"
	lostMessages = "messages were lost before they were written"
)

// copied is a table of the connection, as the control plane knows it now.
type copied struct {
	SourceSchema string `json:"source_schema"`
	SourceTable  string `json:"source_table"`
	DestSchema   string `json:"dest_schema"`
	DestTable    string `json:"dest_table"`
	Enabled      bool   `json:"enabled"`
	Shared       bool   `json:"shared"` // something else is copied into the same table
}

// end handles snapshot_complete.
func (d *delivery) end(ctx context.Context, at string, m contract.Message) error {
	for _, r := range d.reloads {
		if earlier(at, r.At) { // the end of a load before this one
			return nil
		}
	}
	if len(d.reloads) == 0 {
		return d.guard.end(ctx)
	}
	var now struct {
		Tables []copied `json:"tables"`
	}
	if _, err := d.w.CP.Do(ctx, http.MethodGet, "/connect/connections/"+d.conn+"/tables", nil, nil, &now); err != nil {
		return fmt.Errorf("asking which rows of the reload may be removed: %w", err)
	}
	var report []map[string]any
	for _, name := range slices.Sorted(maps.Keys(d.reloads)) {
		r := d.reloads[name]
		if !r.Ended {
			if r.Keep == "" {
				r.Keep = whyKeep(r, m, now.Tables)
			}
			if r.Mark != "" {
				n, err := d.dest.(Reloader).EndReload(ctx, r.target(d.targets), r.Mark, r.Keep == "")
				if isFatal(err) {
					r.Keep, err = err.Error(), nil
				}
				if err != nil {
					return fmt.Errorf("removing the old rows of %s: %w", name, err)
				}
				r.Removed = n
			}
			r.Ended = true
			if r.Keep != lostMessages && r.Keep != switchedOff { // every row it still has was brought
				if err := d.allArrived(ctx, name, r.At); err != nil {
					return err
				}
			}
			if err := d.w.Redis.HSet(ctx, d.guard.reloads(), name, string(marshal(r))).Err(); err != nil {
				return fmt.Errorf("Redis: %w", err)
			}
		}
		slog.Info("a reload is finished", "connection", d.conn, "table", name, "removed", r.Removed, "kept", r.Keep)
		report = append(report, map[string]any{"table_ref": name, "removed": r.Removed, "kept_because": cut(r.Keep, 1000)})
	}
	if _, err := d.w.CP.Do(ctx, http.MethodPost, "/connect/connections/"+d.conn+"/reloaded", nil, map[string]any{"tables": report}, nil); err != nil {
		return fmt.Errorf("reporting the end of the reload: %w", err)
	}
	if err := d.guard.end(ctx); err != nil {
		return err
	}
	clear(d.reloads)
	return nil
}

// whyKeep says why rows of a table must stay, or "".
func whyKeep(r *reloading, m contract.Message, now []copied) string {
	_, schemaTable, _ := strings.Cut(r.Source, "\x1f")
	_, source, _ := strings.Cut(schemaTable, "\x1f")
	if m.Loaded != nil && !slices.ContainsFunc(m.Loaded, func(t contract.LoadedTable) bool { return tableKey(t.Schema, t.Table) == source }) {
		return switchedOff
	}
	at := slices.IndexFunc(now, func(c copied) bool { return tableKey(c.SourceSchema, c.SourceTable) == source })
	switch {
	case at < 0 || !now[at].Enabled:
		return switchedOff
	case now[at].Shared:
		return "something else is copied into it too"
	}
	return ""
}
