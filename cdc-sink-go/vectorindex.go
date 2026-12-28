package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apache/iceberg-go"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
	"github.com/apache/iceberg-go/table/dv"
	"golang.org/x/sync/errgroup"
)

// A deletion vector names a file and row numbers in it, so the sink has to know where the row of a key is. This index
// holds that in memory, for the files that can hold a key of the batch at hand: 40 to 60 bytes per row. Files whose
// key range does not meet the batch are never read, so a table with rising keys needs almost no memory, however large.
//
// Files never change, which makes this safe: what was read from a file stays true for as long as the table has it.
// sync compares the files with the newest snapshot before every use, so files merged by upkeep are noticed.

// noVectors says why a commit has to use equality deletes. That is always correct, only slower to read.
type noVectors struct{ why string }

func (e noVectors) Error() string { return "cannot find row positions: " + e.why }

const (
	filesReadAtOnce = 8
	// maxFilesHit bounds how long a commit takes: about 0.4 s when it changes the vectors of 2,400 files. A table gets
	// there only with thousands of small files that upkeep has not merged yet.
	maxFilesHit = 3000
)

// rowPlace is one row in the index. Rows with the same key form a chain: child tables have many per parent.
type rowPlace struct {
	file, row uint32
	next      uint32 // 0 ends the chain
}

type indexedFile struct {
	n       uint32 // its place in vectorIndex.files
	df      iceberg.DataFile
	keys    []keyHash // read, but not in the index yet
	indexed bool
	used    int64            // tick of the last batch that could have had a key in it
	vector  iceberg.DataFile // its deletion vector
	deleted *dv.RoaringPositionBitmap
}

// held is how many keys it keeps in memory.
func (f *indexedFile) held() int64 {
	if f.indexed {
		return f.df.Count()
	}
	return int64(len(f.keys))
}

type vectorIndex struct {
	mu       sync.Mutex
	name     string
	ids      []int
	columns  []string
	snapshot int64 // the index describes this snapshot; 0 when it is not known
	files    []*indexedFile
	byPath   map[string]uint32
	rows     map[keyHash]uint32 // first place of a key
	places   []rowPlace         // number 0 is not used
	free     uint32
	stale    int64 // rows in places whose file is gone
	oldStyle bool  // position delete files of format v2 are left
	tick     int64
	usedAt   time.Time
}

func newVectorIndex(name string, ids []int, columns []string) *vectorIndex {
	x := &vectorIndex{name: name, ids: ids, columns: columns, byPath: map[string]uint32{}}
	x.dropRows()
	return x
}

// vectorMemory shares one limit between the tables of all connections.
var vectorMemory = struct {
	mu      sync.Mutex
	indexes []*vectorIndex
	held    atomic.Int64
	limit   int64
}{limit: int64(envInt("SINK_VECTOR_KEYS", 10_000_000))}

func registerIndex(x *vectorIndex) {
	vectorMemory.mu.Lock()
	vectorMemory.indexes = append(vectorMemory.indexes, x)
	vectorMemory.mu.Unlock()
}

func (x *vectorIndex) dropRows() {
	x.rows, x.places, x.free, x.stale = map[keyHash]uint32{}, make([]rowPlace, 1), 0, 0
}

// forgetKeys frees the keys of the files that drop chooses. The files stay known and are read again when needed.
func (x *vectorIndex) forgetKeys(drop func(*indexedFile) bool) {
	rebuild := false
	for _, f := range x.files {
		if f != nil && f.held() > 0 && drop(f) {
			vectorMemory.held.Add(-f.held())
			rebuild = rebuild || f.indexed
			f.keys, f.indexed = nil, false
		}
	}
	if rebuild || x.stale > 0 {
		x.rebuild()
	}
}

// rebuild leaves out the places of files that are gone or no longer indexed, and numbers the files again.
func (x *vectorIndex) rebuild() {
	rows, places, files := x.rows, x.places, x.files
	x.dropRows()
	x.files = make([]*indexedFile, 0, len(x.byPath))
	for _, f := range files {
		if f != nil {
			f.n = uint32(len(x.files))
			x.files = append(x.files, f)
			x.byPath[f.df.FilePath()] = f.n
		}
	}
	for k, at := range rows {
		for ; at != 0; at = places[at].next {
			if f := files[places[at].file]; f != nil && f.indexed {
				x.insert(k, f.n, places[at].row)
			}
		}
	}
}

func (x *vectorIndex) insert(k keyHash, file, row uint32) {
	place := rowPlace{file: file, row: row, next: x.rows[k]}
	at := x.free
	if at != 0 {
		x.free = x.places[at].next
		x.places[at] = place
	} else {
		at = uint32(len(x.places))
		x.places = append(x.places, place)
	}
	x.rows[k] = at
}

// remove forgets every row of a key.
func (x *vectorIndex) remove(k keyHash) {
	at := x.rows[k]
	if at == 0 {
		return
	}
	delete(x.rows, k)
	for at != 0 {
		next := x.places[at].next
		x.places[at] = rowPlace{next: x.free}
		x.free, at = at, next
	}
}

// room makes space for n more keys. It frees files this batch does not need, then other tables that nobody uses now.
func (x *vectorIndex) room(n int64) bool {
	fits := func() bool { return vectorMemory.held.Load()+n <= vectorMemory.limit }
	if fits() {
		return true
	}
	if n > vectorMemory.limit {
		return false
	}
	var idle []*indexedFile
	for _, f := range x.files {
		if f != nil && f.used < x.tick && f.held() > 0 {
			idle = append(idle, f)
		}
	}
	slices.SortFunc(idle, func(a, b *indexedFile) int { return cmp.Compare(a.used, b.used) })
	victims := map[*indexedFile]bool{}
	over := vectorMemory.held.Load() + n - vectorMemory.limit*3/4 // more than needed, so that this is rare
	for _, f := range idle {
		if over <= 0 {
			break
		}
		victims[f], over = true, over-f.held()
	}
	x.forgetKeys(func(f *indexedFile) bool { return victims[f] })
	if fits() {
		return true
	}
	vectorMemory.mu.Lock()
	others := slices.Clone(vectorMemory.indexes)
	vectorMemory.mu.Unlock()
	for _, o := range others {
		if o == x || !o.mu.TryLock() {
			continue
		}
		if time.Since(o.usedAt) > time.Minute {
			o.forgetKeys(func(*indexedFile) bool { return true })
		}
		o.mu.Unlock()
		if fits() {
			return true
		}
	}
	return false
}

func (x *vectorIndex) addFile(df iceberg.DataFile, keys []keyHash) *indexedFile {
	f := &indexedFile{n: uint32(len(x.files)), df: df, used: x.tick}
	if len(keys) > 0 && vectorMemory.held.Load()+int64(len(keys)) <= vectorMemory.limit {
		f.keys = keys
		vectorMemory.held.Add(int64(len(keys)))
	}
	x.byPath[df.FilePath()] = f.n
	x.files = append(x.files, f)
	return f
}

func (x *vectorIndex) dropFile(path string) {
	n := x.byPath[path]
	f := x.files[n]
	vectorMemory.held.Add(-f.held())
	if f.indexed {
		x.stale += f.df.Count()
	}
	x.files[n] = nil
	delete(x.byPath, path)
}

// sync brings the list of files to the table's current snapshot. Nothing but manifests is read.
func (x *vectorIndex) sync(ctx context.Context, t *table.Table, store iceio.IO) error {
	snap := t.CurrentSnapshot()
	if snap != nil && x.snapshot == snap.SnapshotID {
		return nil
	}
	x.snapshot = 0
	live, vectors := map[string]iceberg.DataFile{}, map[string]iceberg.DataFile{}
	x.oldStyle = false
	if snap != nil {
		manifests, err := snap.Manifests(ctx, store)
		if err != nil {
			return err
		}
		for _, m := range manifests {
			for e, err := range m.Entries(ctx, store, true) {
				if err != nil {
					return fmt.Errorf("manifest %s: %w", m.FilePath(), err)
				}
				df := e.DataFile()
				switch {
				case df.ContentType() == iceberg.EntryContentData:
					live[df.FilePath()] = df
				case table.IsDeletionVector(df):
					vectors[*df.ReferencedDataFile()] = df
				case df.ContentType() == iceberg.EntryContentPosDeletes:
					x.oldStyle = true
				}
			}
		}
	}
	for path := range x.byPath {
		if live[path] == nil {
			x.dropFile(path)
		}
	}
	for path, df := range live {
		if _, known := x.byPath[path]; !known {
			x.addFile(df, nil)
		}
		f := x.files[x.byPath[path]]
		if v := vectors[path]; !sameVector(v, f.vector) {
			f.vector, f.deleted = v, nil
		}
	}
	if x.stale > 0 && x.stale >= int64(len(x.places))/2 || len(x.files) > 2*len(x.byPath)+1000 {
		x.rebuild()
	}
	if snap != nil {
		x.snapshot = snap.SnapshotID
	}
	return nil
}

func sameVector(a, b iceberg.DataFile) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	x, y := a.ContentOffset(), b.ContentOffset()
	return a.FilePath() == b.FilePath() && x != nil && y != nil && *x == *y
}

// load makes sure that every file that can hold one of the keys is in the index.
func (x *vectorIndex) load(ctx context.Context, t *table.Table, store iceio.IO, span *keySpan) error {
	if x.oldStyle {
		return noVectors{"position delete files of format v2 are left; the next upkeep run turns them into deletion vectors"}
	}
	var need []*indexedFile
	var toRead int64
	for _, f := range x.files {
		if f == nil || !span.mayMeet(f.df) {
			continue
		}
		f.used = x.tick
		if f.df.FileFormat() != iceberg.ParquetFile {
			return noVectors{fmt.Sprintf("a data file is in %s format", f.df.FileFormat())}
		}
		if f.indexed && (f.vector == nil || f.deleted != nil) {
			continue
		}
		if need = append(need, f); f.held() == 0 {
			toRead += f.df.Count()
		}
	}
	if len(need) == 0 {
		return nil
	}
	if toRead > 0 && !x.room(toRead) {
		return noVectors{fmt.Sprintf("the keys of %d more rows do not fit the limit of %d (SINK_VECTOR_KEYS)", toRead, vectorMemory.limit)}
	}
	t0 := time.Now()
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(filesReadAtOnce)
	for _, f := range need {
		g.Go(func() (err error) {
			if f.vector != nil && f.deleted == nil {
				if f.deleted, err = dv.ReadDV(gctx, store, f.vector); err != nil {
					return fmt.Errorf("read deletion vector %s: %w", f.vector.FilePath(), err)
				}
			}
			if f.held() > 0 || f.df.Count() == 0 {
				return nil
			}
			if f.keys, err = readKeys(gctx, t, f.df, x.columns); err != nil {
				f.keys = nil
				return err
			}
			vectorMemory.held.Add(int64(len(f.keys)))
			return nil
		})
	}
	if err := g.Wait(); err != nil { // what was read is kept for the next attempt
		return err
	}
	for _, f := range need {
		if f.indexed {
			continue
		}
		for row, k := range f.keys {
			if f.deleted == nil || !f.deleted.Contains(uint64(row)) {
				x.insert(k, f.n, uint32(row))
			}
		}
		f.keys, f.indexed = nil, true
	}
	if took := time.Since(t0); toRead > 1_000_000 {
		log.Printf("%s: read the keys of %d rows in %v to find the rows that change", x.name, toRead, took.Round(time.Millisecond))
	}
	return nil
}

// find returns, per file, the rows that hold one of the keys now.
func (x *vectorIndex) find(keys []keyHash) map[uint32][]int64 {
	hits := map[uint32][]int64{}
	for _, k := range keys {
		for at := x.rows[k]; at != 0; at = x.places[at].next {
			p := x.places[at]
			f := x.files[p.file]
			if f == nil || !f.indexed || f.deleted != nil && f.deleted.Contains(uint64(p.row)) {
				continue
			}
			hits[p.file] = append(hits[p.file], int64(p.row))
		}
	}
	return hits
}

// isNoVectors reports whether the commit should use equality deletes instead.
func isNoVectors(err error) (string, bool) {
	var n noVectors
	if errors.As(err, &n) {
		return n.why, true
	}
	return "", false
}
