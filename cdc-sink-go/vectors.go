package main

import (
	"context"
	"fmt"
	"log"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/iceberg-go"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
	"github.com/apache/iceberg-go/table/dv"
	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
)

// changedKeys is what a batch changes in a v3 table: every row that has one of these keys before the commit goes.
type changedKeys struct {
	columns *keyColumns
	names   []string
	records []arrow.RecordBatch // for equality deletes, when row positions cannot be found
	hashes  []keyHash
	span    keySpan
	written map[string][]keyHash // keys of the new data files, by path; a file may be missing
}

// newChangedKeys also reads the keys of the new files back, from memory. The writer splits rows over partitions and
// files and may sort them, so the file itself is the only reliable word on where each row went.
func newChangedKeys(ctx context.Context, t *table.Table, kc *keyColumns, keys []arrow.RecordBatch, files []iceberg.DataFile, copies *fileCopies) (*changedKeys, error) {
	c := &changedKeys{columns: kc, span: keySpan{id: kc.ids[0]}, written: map[string][]keyHash{}}
	for _, f := range kc.schema.Fields() {
		c.names = append(c.names, f.Name)
	}
	for _, rec := range keys {
		cols, err := namedColumns(rec, c.names)
		if err != nil {
			return nil, err
		}
		c.hashes = hashKeys(c.hashes, cols, int(rec.NumRows()))
		c.span.add(cols[0])
		rec.Retain() // the committer may need it; the garbage collector frees it
		c.records = append(c.records, rec)
	}
	c.span.sort()
	if copies == nil {
		return c, nil
	}
	read := make([][]keyHash, len(files))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(4)
	for i, df := range files {
		if _, ok := copies.get(df.FilePath()); !ok {
			continue // too large to keep: read from storage if a later batch needs it
		}
		g.Go(func() (err error) {
			read[i], err = readKeys(gctx, t, df, c.names)
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	for i, df := range files {
		if read[i] != nil {
			c.written[df.FilePath()] = read[i]
		}
	}
	return c, nil
}

// vectorTable is what the committer keeps about a v3 table between commits.
type vectorTable struct {
	index       *vectorIndex
	manifests   *fileCopies
	onlyVectors bool   // the catalog refuses equality deletes
	told        string // the last reason for equality deletes that was logged
}

func (w *Writer) vectorTable(p *Prepared) *vectorTable {
	key := p.NS + "." + p.Name
	v := w.vectors[key]
	if v == nil {
		v = &vectorTable{manifests: manifestCache(), onlyVectors: w.settings.onlyVectors()}
		w.vectors[key] = v
	}
	if v.index == nil || !slices.Equal(v.index.ids, p.Changed.columns.ids) {
		if v.index != nil {
			v.index.mu.Lock()
			v.index.forgetKeys(func(*indexedFile) bool { return true })
			v.index.mu.Unlock()
		}
		v.index = newVectorIndex(key, p.Changed.columns.ids, p.Changed.names)
		registerIndex(v.index)
	}
	return v
}

// commitVectors commits a batch to a v3 table: new rows, and deletion vectors for the rows they replace. It works on
// one table state at a time and starts over on the newest one when another writer was faster.
func (w *Writer) commitVectors(ctx context.Context, p *Prepared, at Mark) (time.Duration, error) {
	t0 := time.Now()
	v := w.vectorTable(p)
	x := v.index
	x.mu.Lock()
	defer x.mu.Unlock()
	x.usedAt = t0
	x.tick++
	for attempt := 0; ; attempt++ {
		t, err := w.loadOrCreate(ctx, p.NS, p.Name, nil, "")
		if err != nil {
			return time.Since(t0), err
		}
		cat := w.catalog()
		if w.step != nil {
			t, cat = w.step.see(x.name, t), w.step
		}
		now := through(t, oneTry{cat}, v.manifests, true)
		store, err := now.FS(ctx)
		if err != nil {
			return time.Since(t0), err
		}
		d, err := v.stage(ctx, now, store.(iceio.WriteFileIO), p)
		if err != nil {
			return time.Since(t0), err
		}
		if len(p.DataFs)+len(d.add)+len(d.equality) == 0 {
			return time.Since(t0), nil // deletes of keys the table does not have
		}
		tx := now.NewTransaction()
		delta := tx.NewRowDelta(w.summary(now, at)).AddRows(p.DataFs...).AddDeletes(d.add...).AddDeletes(d.equality...).RemoveDeletes(d.replaced...)
		var done *table.Table
		if err = delta.Commit(ctx); err == nil {
			done, err = tx.Commit(ctx)
		}
		if done != nil {
			if err != nil {
				log.Printf("%s: clean-up after a commit: %v", x.name, err)
			}
			nt := table.New(t.Identifier(), done.Metadata(), done.MetadataLocation(), t.FS, cat, table.WithSnapshotHistoryLimitedToRefsFrom(done))
			w.keep(x.name, nt)
			x.committed(nt, p, d)
			return time.Since(t0), nil
		}
		w.forget(p.NS, p.Name)
		if !lostRace(err) {
			return time.Since(t0), fmt.Errorf("commit: %w", err) // it may have worked: the files must stay
		}
		if d.path != "" {
			_ = store.Remove(context.WithoutCancel(ctx), d.path)
		}
		if attempt >= 9 {
			return time.Since(t0), fmt.Errorf("commit: %w", err)
		}
		time.Sleep(rand.N(time.Duration(attempt+1) * 20 * time.Millisecond))
	}
}

// staged is what one commit attempt does about the rows it replaces.
type staged struct {
	hits          map[uint32][]int64
	path          string // the file with the new deletion vectors
	add, replaced []iceberg.DataFile
	equality      []iceberg.DataFile
}

func (v *vectorTable) stage(ctx context.Context, t *table.Table, store iceio.WriteFileIO, p *Prepared) (*staged, error) {
	x, d := v.index, &staged{}
	if err := x.sync(ctx, t, store); err != nil {
		return nil, fmt.Errorf("list the files of %s: %w", x.name, err)
	}
	err := x.load(ctx, t, store, &p.Changed.span)
	if err == nil {
		if d.hits = x.find(p.Changed.hashes); len(d.hits) > maxFilesHit {
			err = noVectors{fmt.Sprintf("one batch changes rows in more than %d files", maxFilesHit)}
			d.hits = nil
		}
	}
	if err != nil {
		why, instead := isNoVectors(err)
		if !instead {
			return nil, err
		}
		if v.onlyVectors {
			return nil, fmt.Errorf("%s: %s, and this catalog takes no equality deletes", x.name, why)
		}
		if v.told != why {
			v.told = why
			log.Printf("%s: %s -- using equality deletes, which upkeep replaces by deletion vectors", x.name, why)
		}
		if len(p.EqFs) == 0 { // a second attempt can use the same files
			if p.EqFs, err = writeEqualityDeletes(ctx, t, p.Changed.columns, p.Changed.records); err != nil {
				return nil, err
			}
		}
		d.equality = p.EqFs
		return d, nil
	}
	if v.told != "" {
		log.Printf("%s: writing deletion vectors again", x.name)
		v.told = ""
	}
	if len(d.hits) == 0 {
		return d, nil
	}
	w := dv.NewDVWriter(store, func(id int32) *iceberg.PartitionSpec { return t.Metadata().PartitionSpecByID(int(id)) })
	for n, rows := range d.hits {
		f := x.files[n]
		if f.vector != nil { // a file has one vector at most: the new one holds the old rows too
			w.Load(f.df.FilePath(), f.deleted, f.df.SpecID(), f.df.Partition())
			d.replaced = append(d.replaced, f.vector)
		}
		if err := w.Add(f.df.FilePath(), rows, f.df.SpecID(), f.df.Partition()); err != nil {
			return nil, err
		}
	}
	places, err := t.LocationProvider()
	if err != nil {
		return nil, err
	}
	path := places.NewDataLocation(uuid.NewString()+"-deletes.puffin", "")
	if d.add, err = w.Flush(ctx, path); err != nil {
		return nil, fmt.Errorf("write deletion vectors: %w", err)
	}
	d.path = path
	return d, nil
}

// committed brings the index to the snapshot a commit made, without reading anything.
func (x *vectorIndex) committed(t *table.Table, p *Prepared, d *staged) {
	snap := t.CurrentSnapshot()
	parent := int64(0)
	if snap.ParentSnapshotID != nil {
		parent = *snap.ParentSnapshotID
	}
	if parent != x.snapshot { // not the snapshot we looked at: list the files again next time
		x.snapshot = 0
		return
	}
	if d.equality == nil {
		for _, k := range p.Changed.hashes {
			x.remove(k)
		}
	}
	for _, vector := range d.add {
		f := x.files[x.byPath[*vector.ReferencedDataFile()]]
		if f.vector = vector; f.deleted == nil {
			f.deleted = dv.NewRoaringPositionBitmap()
		}
		for _, row := range d.hits[f.n] {
			f.deleted.Set(uint64(row))
		}
	}
	for _, df := range p.DataFs {
		x.addFile(df, p.Changed.written[df.FilePath()])
	}
	x.snapshot = snap.SnapshotID
}
