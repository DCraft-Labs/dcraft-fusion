package erase

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"sync"

	"dcraft/platform/internal/worker"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/apache/iceberg-go"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
	"golang.org/x/sync/errgroup"
)

const readBatch = 64 << 10 // rows

// column is where a table keeps the person.
type column struct {
	id    int
	typ   iceberg.Type
	name  string
	path  []int        // position in the current schema, one step per nested struct
	older map[int]bool // IDs of dropped columns that had the same name
}

func findColumn(md table.Metadata, name string) (*column, error) {
	f, ok := md.CurrentSchema().FindFieldByNameCaseInsensitive(name)
	if !ok {
		return nil, worker.Permanent(fmt.Errorf("the lake table has no column %q", name))
	}
	c := &column{id: f.ID, typ: f.Type, name: name, older: map[int]bool{}}
	if c.path = pathTo(md.CurrentSchema().Fields(), f.ID); c.path == nil {
		return nil, worker.Permanent(fmt.Errorf("column %q is inside a list, so rows cannot be matched by it", name))
	}
	for _, s := range md.Schemas() {
		if old, ok := s.FindFieldByNameCaseInsensitive(name); ok && old.ID != f.ID {
			c.older[old.ID] = true
		}
	}
	for _, spec := range md.PartitionSpecs() {
		for _, pf := range spec.Fields() {
			switch pf.Transform.(type) {
			case iceberg.IdentityTransform, iceberg.TruncateTransform:
				for _, id := range pf.SourceIDs {
					if id == c.id || c.older[id] {
						return nil, worker.Permanent(fmt.Errorf("the table is or was partitioned by %q, so folder names hold people; erasing from such a table is not supported", name))
					}
				}
			}
		}
	}
	return c, nil
}

func pathTo(fields []iceberg.NestedField, id int) []int {
	for i, f := range fields {
		if f.ID == id {
			return []int{i}
		}
		if s, ok := f.Type.(*iceberg.StructType); ok {
			if rest := pathTo(s.FieldList, id); rest != nil {
				return append([]int{i}, rest...)
			}
		}
	}
	return nil
}

// leaf follows path into the batch's nested columns.
func leaf(rec arrow.RecordBatch, path []int) (arrow.Array, error) {
	col := rec.Column(path[0])
	for _, i := range path[1:] {
		s, ok := col.(*array.Struct)
		if !ok || i >= s.NumField() {
			return nil, errors.New("the file's nested columns do not match the table schema")
		}
		col = s.Field(i)
	}
	return col, nil
}

// content is what one file holds about the people of the job. Deletes are ignored: a row that a
// delete marker hides is still in the file.
type content struct {
	rows    int64
	older   bool // found in a dropped column of the same name
	missing bool // the file does not exist
}

func (c content) dirty() bool { return c.rows > 0 }

// reader looks for people in files. Files never change, so each is read once.
type reader struct {
	fs   iceio.IO
	who  *people
	col  *column
	mu   sync.Mutex
	seen map[string]content
}

func newReader(fs iceio.IO, who *people, col *column) *reader {
	return &reader{fs: fs, who: who, col: col, seen: map[string]content{}}
}

// known returns the result of an earlier check.
func (r *reader) known(path string) (content, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.seen[key(path)]
	return c, ok
}

func (r *reader) check(ctx context.Context, path string, format iceberg.FileFormat) (content, error) {
	if c, ok := r.known(path); ok {
		return c, nil
	}
	c, err := r.read(ctx, path, format)
	if errors.Is(err, fs.ErrNotExist) {
		c, err = content{missing: true}, nil
	}
	if err != nil {
		return c, fmt.Errorf("read %s: %w", base(path), err)
	}
	r.mu.Lock()
	r.seen[key(path)] = c
	r.mu.Unlock()
	return c, nil
}

// checkAll reads files side by side and stops at the first error.
func (r *reader) checkAll(ctx context.Context, files []fileUse) error {
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(filesAtOnce)
	for _, f := range files {
		g.Go(func() error {
			_, err := r.check(ctx, f.path, f.format)
			return err
		})
	}
	return g.Wait()
}

func (r *reader) read(ctx context.Context, path string, format iceberg.FileFormat) (c content, err error) {
	defer noPanic(&err)
	switch format {
	case iceberg.PuffinFile: // deletion vectors and statistics: row numbers and hashes only
		return c, nil
	case iceberg.ParquetFile:
	default:
		return c, worker.Permanent(fmt.Errorf("%s files cannot be searched", format))
	}
	f, err := r.fs.Open(ctx, path)
	if err != nil {
		return c, err
	}
	defer f.Close()
	pr, err := file.NewParquetReader(f)
	if err != nil {
		return c, err
	}
	defer pr.Close()
	leaves, older, err := r.leaves(pr)
	if err != nil || len(leaves) == 0 {
		return c, err
	}
	fr, err := pqarrow.NewFileReader(pr, pqarrow.ArrowReadProperties{BatchSize: readBatch}, memory.DefaultAllocator)
	if err != nil {
		return c, err
	}
	for i, l := range leaves {
		n, err := r.count(ctx, fr, l)
		if err != nil {
			return c, err
		}
		c.rows += n
		c.older = c.older || (n > 0 && older[i])
	}
	return c, nil
}

// leaves finds the person column by field ID, or by name in files written without IDs.
func (r *reader) leaves(pr *file.Reader) (found []int, older []bool, err error) {
	schema := pr.MetaData().Schema
	for i := range schema.NumColumns() {
		col := schema.Column(i)
		id := int(col.SchemaNode().FieldID())
		switch {
		case id == r.col.id, id <= 0 && strings.EqualFold(col.Path(), r.col.name):
			older = append(older, false)
		case r.col.older[id]:
			older = append(older, true)
		default:
			continue
		}
		if col.MaxRepetitionLevel() > 0 {
			return nil, nil, worker.Permanent(fmt.Errorf("column %q is inside a list in some files", r.col.name))
		}
		found = append(found, i)
	}
	return found, older, nil
}

func (r *reader) count(ctx context.Context, fr *pqarrow.FileReader, leafIndex int) (n int64, err error) {
	rr, err := fr.GetRecordReader(ctx, []int{leafIndex}, nil)
	if err != nil {
		return 0, err
	}
	defer rr.Release()
	for rr.Next() {
		col := rr.RecordBatch().Column(0)
		for { // only the one leaf was read, so every struct on the way has one field
			s, ok := col.(*array.Struct)
			if !ok {
				break
			}
			col = s.Field(0)
		}
		hit, err := matcher(col, r.who)
		if err != nil {
			return 0, err
		}
		for i := range col.Len() {
			if hit(i) != nobody {
				n++
			}
		}
	}
	if err := rr.Err(); err != nil && !isEOF(err) {
		return 0, err
	}
	return n, ctx.Err()
}

// key makes paths comparable: the same object may be written as s3:// or s3a://.
func key(p string) string {
	if _, rest, ok := strings.Cut(p, "://"); ok {
		p = rest
	}
	return strings.TrimPrefix(path.Clean(strings.TrimPrefix(p, "file:")), "/")
}

// base is the only part of a path that is reported: folder names may hold column values.
func base(p string) string { return path.Base(p) }
