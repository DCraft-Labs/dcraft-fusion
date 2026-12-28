package upkeep

import (
	"bytes"
	"cmp"
	"context"
	"math"
	"math/bits"
	"slices"
	"sync"

	"dcraft/platform/internal/lake"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
	"github.com/apache/iceberg-go/table/dv"
	"golang.org/x/sync/errgroup"
)

const (
	open      = math.MaxInt64 // valid_to of a current version
	noVersion = math.MinInt64 // valid_from of a change that makes no version
)

// source is where new versions come from: changes, or the rows that a table had when its history began.
type source struct {
	t           *lake.Table
	tasks       []table.FileScanTask
	dead        []*dv.RoaringPositionBitmap // by task
	after, upTo string                      // changes after the one place, up to the other
	seed        *mark
}

// change is one row of a source.
type change struct {
	key   lake.Key
	order [16]byte
	at    int64 // microseconds, as in the tables
	like  uint64
	file  int32
	pos   int32
	op    byte
}

// version is a current version in the history.
type version struct {
	from int64
	like uint64
	file int32 // -1: the row has none
	pos  int32
}

// span says when a row of a source was valid.
type span struct{ from, to int64 }

// pass is what one commit does.
type pass struct {
	upTo   string // "" when the place stays
	time   int64  // of the newest change, milliseconds
	seed   string // progress of the beginning
	last   bool
	added  []iceberg.DataFile
	closed []closing

	changes, versions, ended int64
}

// closing are rows of a file of current versions that are not current any more.
type closing struct {
	file iceberg.DataFile
	old  []iceberg.DataFile // its position deletes
	dead *dv.RoaringPositionBitmap
	rows *dv.RoaringPositionBitmap
	to   func(pos int64) int64
}

func (v *versions) changesPass(ctx context.Context, w *work) (*pass, error) {
	src := &source{t: v.changes, after: v.upTo, upTo: w.upTo}
	for _, f := range w.files {
		src.tasks = append(src.tasks, f.task)
	}
	var err error
	if src.dead, err = deadRowsOf(ctx, v.changes, src.tasks); err != nil {
		return nil, err
	}
	p, err := v.follow(ctx, src)
	if err != nil {
		return nil, err
	}
	p.upTo, p.last = max(w.upTo, v.upTo), w.last
	return p, nil
}

func deadRowsOf(ctx context.Context, t *lake.Table, tasks []table.FileScanTask) ([]*dv.RoaringPositionBitmap, error) {
	rows, err := t.Rows(ctx, &lake.Files{}, nil, lake.DefaultRoom)
	if err != nil {
		return nil, err
	}
	out := make([]*dv.RoaringPositionBitmap, len(tasks))
	for i, task := range tasks {
		if out[i], err = rows.Deleted(ctx, task); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// follow finds out which versions the rows of a source make and which they end, and writes them.
func (v *versions) follow(ctx context.Context, src *source) (*pass, error) {
	list, loads, err := v.read(ctx, src)
	if err != nil {
		return nil, err
	}
	if loads {
		if err := v.compareWhole(ctx, src, list); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(list, func(a, b change) int {
		return cmp.Or(a.key.Compare(b.key), bytes.Compare(a.order[:], b.order[:]))
	})
	rows := groupRows(list)
	files, err := v.current(ctx)
	if err != nil {
		return nil, err
	}
	now, err := v.find(ctx, files, list, rows, loads)
	if err != nil {
		return nil, err
	}

	p := &pass{changes: int64(len(list))}
	spans := make([][]span, len(src.tasks))
	for i, task := range src.tasks {
		spans[i] = slices.Repeat([]span{{from: noVersion}}, int(task.File.Count()))
	}
	ends := make([]map[int32]int64, len(files))
	for g := range len(rows.starts) - 1 {
		was := now[g]
		var cur *span
		like := was.like
		end := func(at int64) int64 { // a clock at the source may go back
			if cur != nil {
				cur.to = max(at, cur.from)
				at, cur = cur.to, nil
			} else if was.file >= 0 {
				at = max(at, was.from)
				if ends[was.file] == nil {
					ends[was.file] = map[int32]int64{}
				}
				ends[was.file][was.pos], was.file = at, -1
			}
			return at
		}
		for i := rows.starts[g]; i < rows.starts[g+1]; i++ {
			c := &list[i]
			if i > rows.starts[g] && c.order == list[i-1].order {
				continue // written twice
			}
			p.time = max(p.time, c.at/1000)
			there := cur != nil || was.file >= 0
			switch {
			case c.op == 'D':
				end(c.at)
			case there && (c.op == 'L' || c.op == 'S') && c.like == like:
			default:
				from := end(c.at)
				cur = &spans[c.file][c.pos]
				*cur, like = span{from, open}, c.like
				p.versions++
			}
		}
	}
	for i, to := range ends {
		if len(to) == 0 {
			continue
		}
		c := files[i]
		c.rows, c.to = dv.NewRoaringPositionBitmap(), func(pos int64) int64 { return to[int32(pos)] }
		for pos := range to {
			c.rows.Set(uint64(pos))
		}
		p.ended += int64(len(to))
		p.closed = append(p.closed, c)
	}
	p.added, err = v.write(ctx, src, func(file int, pos int64) span { return spans[file][pos] }, p.closed)
	return p, err
}

// read collects the changes. The rows themselves stay where they are.
func (v *versions) read(ctx context.Context, src *source) (list []change, loads bool, err error) {
	names := slices.Clone(v.keys)
	if src.seed == nil {
		names = append(names, opColumn, atColumn, orderColumn)
	}
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(readersAtOnce)
	for n, task := range src.tasks {
		g.Go(func() error {
			var buf []byte
			var found []change
			load := src.seed != nil
			err := src.t.Raw(gctx, task.File, names, func(rec arrow.RecordBatch, first int64) error {
				cols, err := lake.Columns(rec, names)
				if err != nil {
					return err
				}
				keys, what := cols[:len(v.keys)], cols[len(v.keys):]
				for i := range int(rec.NumRows()) {
					pos := first + int64(i)
					if src.dead[n] != nil && src.dead[n].Contains(uint64(pos)) {
						continue
					}
					c := change{file: int32(n), pos: int32(pos)}
					if src.seed != nil {
						c.op, c.at = 'S', src.seed.At*1000
						copy(c.order[:], src.seed.at)
					} else {
						order := what[2].ValueStr(i)
						if at := place(order); at <= src.after || at > src.upTo {
							continue
						}
						if len(order) != len(c.order) || what[0].IsNull(i) || what[1].IsNull(i) {
							return permanentf("a change without its order, kind or time")
						}
						copy(c.order[:], order)
						c.op, c.at = what[0].ValueStr(i)[0], int64(what[1].(*array.Timestamp).Value(i))
						load = load || c.op == 'L'
					}
					c.key = v.hash.Row(&buf, keys, i)
					found = append(found, c)
				}
				return nil
			})
			mu.Lock()
			defer mu.Unlock()
			list, loads = append(list, found...), loads || load
			return err
		})
	}
	return list, loads, g.Wait()
}

// compareWhole fills in like, for changes that may bring a row we have.
func (v *versions) compareWhole(ctx context.Context, src *source, list []change) error {
	byFile := make([][]*change, len(src.tasks))
	for i := range list {
		byFile[list[i].file] = append(byFile[list[i].file], &list[i])
	}
	to, err := v.rowSchema()
	if err != nil {
		return err
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(readersAtOnce)
	for n, wanted := range byFile {
		if len(wanted) == 0 {
			continue
		}
		slices.SortFunc(wanted, func(a, b *change) int { return cmp.Compare(a.pos, b.pos) })
		g.Go(func() error {
			var buf []byte
			return src.t.Raw(gctx, src.tasks[n].File, nil, func(rec arrow.RecordBatch, first int64) error {
				if len(wanted) == 0 || int64(wanted[0].pos) >= first+rec.NumRows() {
					return nil
				}
				rec, err := align(gctx, rec, to)
				if err != nil {
					return err
				}
				defer rec.Release()
				for len(wanted) > 0 && int64(wanted[0].pos) < first+rec.NumRows() {
					wanted[0].like = v.hash.Row(&buf, rec.Columns(), int(int64(wanted[0].pos)-first)).Bits()
					wanted = wanted[1:]
				}
				return nil
			})
		})
	}
	return g.Wait()
}

// groups are the changes of each row. The hash of a key is spread evenly, so its first bits lead close to its place.
type groups struct {
	starts []int
	first  []int32
	shift  int
}

func groupRows(list []change) *groups {
	g := &groups{shift: 64 - bits.Len(uint(len(list)))}
	for i := range list {
		if i == 0 || list[i].key != list[i-1].key {
			g.starts = append(g.starts, i)
		}
	}
	rows := len(g.starts)
	g.starts = append(g.starts, len(list))
	g.first = make([]int32, 1<<(64-g.shift)+1)
	at := 0
	for bucket := range g.first {
		for at < rows && int(list[g.starts[at]].key.Bits()>>g.shift) < bucket {
			at++
		}
		g.first[bucket] = int32(at)
	}
	return g
}

func (g *groups) find(list []change, k lake.Key) int {
	bucket := k.Bits() >> g.shift
	for at := g.first[bucket]; at < g.first[bucket+1]; at++ {
		if list[g.starts[at]].key == k {
			return int(at)
		}
	}
	return -1
}

// find looks up the current versions of the rows that changed.
func (v *versions) find(ctx context.Context, files []closing, list []change, rows *groups, whole bool) ([]version, error) {
	out := make([]version, len(rows.starts)-1)
	for i := range out {
		out[i].file = -1
	}
	if len(out) == 0 {
		return out, nil
	}
	names := append(slices.Clone(v.keys), fromColumn)
	if whole {
		to, err := v.rowSchema()
		if err != nil {
			return nil, err
		}
		for _, f := range to.Fields() {
			names = append(names, f.Name)
		}
	}
	scan := slices.Compact(slices.Sorted(slices.Values(names)))
	at := make([]int, len(names))
	for i, name := range names {
		at[i], _ = slices.BinarySearch(scan, name)
	}
	var mu sync.Mutex
	bufs := make([][]byte, len(files))
	picked := make([][]arrow.Array, len(files))
	err := v.eachCurrent(ctx, files, scan, func(file int, cols []arrow.Array, i int, pos int64) error {
		if picked[file] == nil {
			picked[file] = make([]arrow.Array, len(names))
		}
		in := picked[file]
		for n, c := range at {
			in[n] = cols[c]
		}
		k := len(v.keys)
		g := rows.find(list, v.hash.Row(&bufs[file], in[:k], i))
		if g < 0 {
			return nil
		}
		found := version{file: int32(file), pos: int32(pos), from: int64(in[k].(*array.Timestamp).Value(i))}
		if whole {
			found.like = v.hash.Row(&bufs[file], in[k+1:], i).Bits()
		}
		mu.Lock()
		defer mu.Unlock()
		if out[g].file >= 0 {
			return permanentf("a row has two current versions in the history table")
		}
		out[g] = found
		return nil
	})
	return out, err
}
