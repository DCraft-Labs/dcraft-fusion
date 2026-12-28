package upkeep

import (
	"context"
	"fmt"
	"slices"

	"dcraft/platform/internal/lake"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
	"github.com/apache/iceberg-go/table/dv"
	"golang.org/x/sync/errgroup"
)

// current lists the files with current versions.
func (v *versions) current(ctx context.Context) ([]closing, error) {
	files, _, err := v.hist.Files(ctx)
	if err != nil {
		return nil, err
	}
	if len(files.Equality) > 0 {
		return nil, permanentf("something else wrote equality deletes to the history table")
	}
	var tasks []table.FileScanTask
	var out []closing
	for _, task := range files.Tasks() {
		if v.hist.HasCurrent(task.File) {
			tasks = append(tasks, task)
			out = append(out, closing{file: task.File, old: files.PerFile[task.File.FilePath()]})
		}
	}
	dead, err := deadRowsOf(ctx, v.hist, tasks)
	for i := range dead {
		out[i].dead = dead[i]
	}
	return out, err
}

// eachCurrent reads columns of the current versions, those without deletes.
func (v *versions) eachCurrent(ctx context.Context, files []closing, names []string, fn func(file int, cols []arrow.Array, i int, pos int64) error) error {
	names = append(slices.Clone(names), nowColumn)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(readersAtOnce)
	for n, f := range files {
		g.Go(func() error {
			return v.hist.Raw(gctx, f.file, names, func(rec arrow.RecordBatch, first int64) error {
				cols, err := lake.Columns(rec, names)
				if err != nil {
					return err
				}
				now, ok := cols[len(cols)-1].(*array.Boolean)
				if !ok {
					return fmt.Errorf("column %s was read as %s", nowColumn, cols[len(cols)-1].DataType())
				}
				for i := range int(rec.NumRows()) {
					pos := first + int64(i)
					if now.IsNull(i) || !now.Value(i) || f.dead != nil && f.dead.Contains(uint64(pos)) {
						continue
					}
					if err := fn(n, cols[:len(cols)-1], i, pos); err != nil {
						return err
					}
				}
				return nil
			})
		})
	}
	return g.Wait()
}

// keySet are the keys in some files.
type keySet struct {
	t      *lake.Table
	tasks  []table.FileScanTask
	dead   []*dv.RoaringPositionBitmap
	within func(order string) bool // nil: all rows
}

// closeAll ends all current versions, except those of rows in keep.
func (v *versions) closeAll(ctx context.Context, at int64, keep *keySet) (*pass, error) {
	files, err := v.current(ctx)
	if err != nil {
		return nil, err
	}
	stay := make([]*dv.RoaringPositionBitmap, len(files))
	if keep != nil && len(files) > 0 {
		if stay, err = v.among(ctx, files, keep); err != nil {
			return nil, err
		}
	}
	p := &pass{time: at}
	gone := make([]*dv.RoaringPositionBitmap, len(files))
	err = v.eachCurrent(ctx, files, nil, func(file int, _ []arrow.Array, _ int, pos int64) error {
		if stay[file] != nil && stay[file].Contains(uint64(pos)) {
			return nil
		}
		if gone[file] == nil {
			gone[file] = dv.NewRoaringPositionBitmap()
		}
		gone[file].Set(uint64(pos))
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i, rows := range gone {
		if rows != nil {
			c := files[i]
			c.rows, c.to = rows, func(int64) int64 { return at * 1000 }
			p.closed, p.ended = append(p.closed, c), p.ended+rows.Cardinality()
		}
	}
	p.added, err = v.write(ctx, nil, nil, p.closed)
	return p, err
}

// among finds the current versions whose key is in a set of any size.
func (v *versions) among(ctx context.Context, files []closing, set *keySet) ([]*dv.RoaringPositionBitmap, error) {
	var count int64
	for _, task := range set.tasks {
		count += task.File.Count()
	}
	seen, err := lake.NewSeen(len(files), count, lake.DefaultRoom)
	if err != nil {
		return nil, err
	}
	defer seen.Close()
	names := v.keys
	if set.within != nil {
		names = append(slices.Clone(names), orderColumn)
	}
	keysOf := func(ctx context.Context, t *lake.Table, df iceberg.DataFile, names []string, use func(cols []arrow.Array, i int, pos int64) bool, fn func([]lake.Key, int64) error) error {
		var buf []byte
		return t.Raw(ctx, df, names, func(rec arrow.RecordBatch, first int64) error {
			cols, err := lake.Columns(rec, names)
			if err != nil {
				return err
			}
			keys := make([]lake.Key, 0, rec.NumRows())
			for i := range int(rec.NumRows()) {
				if use(cols, i, first+int64(i)) {
					keys = append(keys, v.hash.Row(&buf, cols[:len(v.keys)], i))
				}
			}
			return fn(keys, first)
		})
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(readersAtOnce)
	for n, task := range set.tasks {
		g.Go(func() error {
			return keysOf(gctx, set.t, task.File, names, func(cols []arrow.Array, i int, pos int64) bool {
				if set.dead != nil && set.dead[n] != nil && set.dead[n].Contains(uint64(pos)) {
					return false
				}
				return set.within == nil || set.within(cols[len(cols)-1].ValueStr(i))
			}, func(keys []lake.Key, _ int64) error { return seen.Add(keys) })
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	g, gctx = errgroup.WithContext(ctx)
	g.SetLimit(readersAtOnce)
	for n, f := range files {
		g.Go(func() error {
			all := func([]arrow.Array, int, int64) bool { return true }
			return keysOf(gctx, v.hist, f.file, v.keys, all, func(keys []lake.Key, first int64) error { return seen.Look(n, keys, first) })
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return seen.Finish(ctx)
}
