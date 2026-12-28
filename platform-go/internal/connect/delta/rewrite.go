package delta

import (
	"context"
	"errors"

	"github.com/RoaringBitmap/roaring/v2/roaring64"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/compute"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect"
)

const (
	sideBySide = 4 // files that are read at the same time
	inHand     = 4 // records of a file that wait to be written
)

// rewrite copies files into one new file without the hidden rows. It gives nil when none are left. Several files
// are read at once, and written in their order.
func (x *table) rewrite(ctx context.Context, t *connect.Target, files []*addFile, hidden map[string]*roaring64.Bitmap, change bool) (*addFile, error) {
	at, err := x.places(t)
	if err != nil {
		return nil, err
	}
	o, err := x.output(ctx, at, change, markFor(files))
	if err != nil {
		return nil, err
	}
	reading, stop := context.WithCancel(ctx)
	defer stop()
	g, now := errgroup.WithContext(reading)
	read, turn := make([]chan arrow.RecordBatch, len(files)), make(chan struct{}, sideBySide)
	for i := range read {
		read[i] = make(chan arrow.RecordBatch, inHand)
	}
	g.Go(func() error { // the files get their turn in their order, so the one that is written now is always being read
		for i, f := range files {
			select {
			case turn <- struct{}{}:
			case <-now.Done():
				return now.Err()
			}
			g.Go(func() error {
				defer func() { <-turn }()
				err := x.kept(now, f, hidden[f.Path], read[i])
				if err == nil {
					close(read[i])
				}
				return err
			})
		}
		return nil
	})
	err = func() error {
		for _, records := range read {
			for more := true; more; {
				var rec arrow.RecordBatch
				select {
				case rec, more = <-records:
				case <-now.Done():
					return now.Err()
				}
				if more {
					err := o.write(rec)
					rec.Release()
					if err != nil {
						return err
					}
				}
			}
		}
		return nil
	}()
	if err != nil {
		stop()
	}
	if first := g.Wait(); first != nil && (err == nil || errors.Is(err, context.Canceled)) {
		err = first // why the reading ended
	}
	if err != nil {
		o.drop()
		return nil, err
	}
	if o.rows == 0 {
		o.drop()
		return nil, nil
	}
	if err := o.close(); err != nil {
		return nil, err
	}
	x.keys.put(o.add.Path, o.hashes)
	return o.add, nil
}

// kept sends the rows of a file that are not hidden.
func (x *table) kept(ctx context.Context, f *addFile, hide *roaring64.Bitmap, to chan<- arrow.RecordBatch) error {
	send := func(rec arrow.RecordBatch) error {
		select {
		case to <- rec:
			return nil
		case <-ctx.Done():
			rec.Release()
			return ctx.Err()
		}
	}
	n := uint64(0)
	return scan(ctx, x.b, f, x.schema, func(rec arrow.RecordBatch) error {
		from := n
		n += uint64(rec.NumRows())
		if hide == nil || hide.IsEmpty() {
			rec.Retain()
			return send(rec)
		}
		b := array.NewBooleanBuilder(memory.DefaultAllocator)
		defer b.Release()
		for i := range uint64(rec.NumRows()) {
			b.Append(!hide.Contains(from + i))
		}
		keep, err := compute.FilterRecordBatch(ctx, rec, b.NewArray(), compute.DefaultFilterOptions())
		if err != nil {
			return errors.New("rows of a data file cannot be left out")
		}
		return send(keep)
	})
}
