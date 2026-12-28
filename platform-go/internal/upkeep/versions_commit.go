package upkeep

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"

	"dcraft/platform/internal/lake"
	"github.com/apache/iceberg-go"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
	"github.com/apache/iceberg-go/table/dv"
)

// commit brings one pass into the history table.
func (v *versions) commit(ctx context.Context, p *pass) error {
	store, err := v.hist.FS(ctx)
	if err != nil {
		return err
	}
	out := store.(iceio.WriteFileIO)
	var whole []iceberg.DataFile // files in which no version is current any more
	var part []resolved
	for _, c := range p.closed {
		rows := c.rows
		if c.dead != nil {
			rows = dv.NewRoaringPositionBitmap()
			rows.Or(c.rows)
			rows.Or(c.dead)
		}
		if rows.Cardinality() == c.file.Count() {
			whole = append(whole, c.file)
			for _, f := range c.old {
				if !lake.IsVector(f) { // vectors go with their file
					whole = append(whole, f)
				}
			}
			continue
		}
		r := resolved{target: c.file, rows: rows, old: c.old}
		if v.hist.Metadata().FormatVersion() < 3 {
			if r.add, err = writePositions(ctx, v.hist, out, c.file, rows); err != nil {
				return err
			}
		}
		part = append(part, r)
	}
	if v.hist.Metadata().FormatVersion() >= 3 {
		if err := writeVectors(ctx, v.hist, out, part); err != nil {
			return err
		}
	}
	start := v.hist.Properties()
	hist, err := v.hist.Commit(ctx, func(ctx context.Context, now *lake.Table, tx *table.Transaction) error {
		if now.Properties()[upToProperty] != start[upToProperty] || now.Properties()[seedProperty] != start[seedProperty] {
			return errors.New("another job works on the same history")
		}
		s, _, err := now.Files(ctx)
		if err != nil {
			return err
		}
		for _, c := range p.closed {
			if _, live := s.Data[c.file.FilePath()]; !live || !s.SameDeletes(c.file.FilePath(), c.old) {
				return errDeletesMoved
			}
		}
		props, stamp := iceberg.Properties{seedProperty: p.seed}, now.Stamp(v.job)
		if p.upTo != "" {
			props[upToProperty] = p.upTo
		}
		if p.time > 0 {
			props[timeProperty] = strconv.FormatInt(p.time, 10)
		}
		if p.last { // the history is as far as the changes are
			for k, value := range v.changes.Position() {
				props[k], stamp[k] = value, value
			}
		}
		if err := tx.SetProperties(props); err != nil {
			return err
		}
		delta, swap := tx.NewRowDelta(stamp), tx.NewRewrite(stamp)
		removed := 0
		delta.AddRows(p.added...)
		for _, f := range part {
			delta.AddDeletes(f.add)
			for _, old := range f.old {
				if lake.IsVector(old) {
					delta.RemoveDeletes(old)
				} else {
					swap.DeleteFile(old)
					removed++
				}
			}
		}
		for _, f := range whole {
			swap.DeleteFile(f)
			removed++
		}
		if len(p.added)+len(part) > 0 {
			if err := delta.Commit(ctx); err != nil {
				return err
			}
		}
		if removed > 0 {
			return swap.Commit(ctx)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("commit the history: %w", err)
	}
	v.hist = hist
	v.res.Changes += p.changes
	v.res.Versions += p.versions
	v.res.Closed += p.ended
	return nil
}

// begin brings in the rows that the table had when its history was switched on. An empty history gets them all. One that was
// kept before gets those that are different, and versions of rows that are gone end. Both can go on after an interruption.
func (v *versions) begin(ctx context.Context, m *mark, last bool) error {
	var files *lake.Files
	var old *lake.Table
	if m.ID != 0 {
		now, err := v.base(ctx)
		if err == nil {
			old, err = now.At(m.Snapshot)
		}
		if errors.Is(err, lake.ErrNoTable) {
			return errSeedGone
		}
		if err != nil {
			return err
		}
		if files, _, err = old.Files(ctx); errors.Is(err, fs.ErrNotExist) {
			return errSeedGone
		}
		if err != nil {
			return fmt.Errorf("read the table as it was when its history was switched on: %w", err)
		}
	} else {
		files = &lake.Files{}
	}
	done, fresh := 0, ""
	if at, rest, _ := strings.Cut(v.hist.Properties()[seedProperty], " "); at == m.at {
		if _, err := fmt.Sscan(rest, &done, &fresh); err != nil {
			return permanentf("the property %s of the history table cannot be read", seedProperty)
		}
	} else {
		current, err := v.current(ctx)
		if err != nil {
			return err
		}
		if fresh = "changed"; len(current) == 0 {
			fresh = "all"
		}
	}
	tasks := files.Tasks()
	for done < len(tasks) {
		some, rows := done, int64(0)
		for some < len(tasks) && (some == done || rows+tasks[some].File.Count() <= passRows) {
			rows += tasks[some].File.Count()
			some++
		}
		src := &source{t: old, tasks: tasks[done:some], seed: m}
		living, err := old.Rows(ctx, files, src.tasks, lake.DefaultRoom)
		if errors.Is(err, fs.ErrNotExist) {
			return errSeedGone
		}
		if err != nil {
			return err
		}
		src.dead = make([]*dv.RoaringPositionBitmap, len(src.tasks))
		for i, task := range src.tasks {
			if src.dead[i], err = living.Deleted(ctx, task); err != nil {
				return err
			}
		}
		var p *pass
		if fresh == "all" {
			p = &pass{versions: rows}
			for _, d := range src.dead {
				if d != nil {
					p.versions -= d.Cardinality()
				}
			}
			p.added, err = v.write(ctx, src, func(file int, pos int64) span {
				if d := src.dead[file]; d != nil && d.Contains(uint64(pos)) {
					return span{from: noVersion}
				}
				return span{m.At * 1000, open}
			}, nil)
		} else {
			p, err = v.follow(ctx, src)
		}
		if err != nil {
			return err
		}
		p.changes, p.time = 0, m.At
		p.seed = fmt.Sprintf("%s %d %s", m.at, some, fresh)
		if err := v.commit(ctx, p); err != nil {
			return err
		}
		done = some
	}
	p := &pass{time: m.At}
	if fresh != "all" {
		keep := &keySet{t: old, tasks: tasks}
		if len(tasks) == 0 {
			keep = nil
		} else {
			living, err := old.Rows(ctx, files, tasks, lake.DefaultRoom)
			if err != nil {
				return err
			}
			for _, task := range tasks {
				d, err := living.Deleted(ctx, task)
				if err != nil {
					return err
				}
				keep.dead = append(keep.dead, d)
			}
		}
		var err error
		if p, err = v.closeAll(ctx, m.At, keep); err != nil {
			return err
		}
	}
	p.upTo, p.last = m.at, last
	return v.commit(ctx, p)
}
