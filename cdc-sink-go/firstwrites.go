package main

import (
	"context"
	"math/bits"
	"slices"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
	"github.com/cespare/xxhash/v2"
)

// Every row the sink writes to a format 2 table comes with an equality delete for its key, because an older row with that
// key may be there. A load writes millions of rows, and nearly all of those deletes remove nothing. They still cost every
// reader dearly. firstWrites knows which keys a load writes for the first time:
//
//   - In a table that this load created, they need no delete.
//   - In a table that is loaded again, their deletes hide the rows from before the reload while it runs. They are kept in
//     files of their own, and go together with those rows at its end (reload.go).
//
// It lives in memory only. After a restart, for a batch that is tried again and when the table is shared, nothing is known
// to be the first, and every row gets its delete. That is always right.
type firstWrites struct {
	id     *loadID
	layers []keyLayer // each holds twice the keys of the one before
	full   bool
	mixed  map[string]bool // tables that had changes in this process before the load began
}

// loadID stands for one load of one process.
type loadID struct{ _ byte }

func newFirstWrites() *firstWrites { return &firstWrites{id: &loadID{}} }

// keyLayer is a Bloom filter whose bits for a key lie in one block of 64 bytes.
type keyLayer struct {
	blocks [][8]uint64
	room   int // keys it may still take
}

const (
	firstLayer = 8 << 20 // bytes, for 6.7 million keys at 10 bits each
	layerCount = 5       // 248 MB in all, for 208 million keys. Later keys get their deletes
)

func newKeyLayer(size int) keyLayer {
	return keyLayer{make([][8]uint64, size/64), size * 8 / 10}
}

// add notes a key and reports whether it was certainly not there before.
func (f *firstWrites) add(h uint64) (first bool) {
	h = bits.RotateLeft64(h*0x9e3779b97f4a7c15, 32) * 0xd6e8feb86659fd93 // block and bits must not depend on each other
	for i := range f.layers {
		if f.layers[i].has(h) {
			return false
		}
	}
	last := len(f.layers) - 1
	if last < 0 || f.layers[last].room == 0 {
		if last+1 == layerCount {
			f.full = true
			return false
		}
		f.layers = append(f.layers, newKeyLayer(firstLayer<<(last+1)))
		last++
	}
	f.layers[last].add(h)
	return true
}

func (l *keyLayer) at(h uint64) (b *[8]uint64, bitsOf uint64) {
	hi, _ := bits.Mul64(h, uint64(len(l.blocks)))
	return &l.blocks[hi], h * 0xa0761d6478bd642f
}

func (l *keyLayer) has(h uint64) bool {
	b, v := l.at(h)
	for i := range 6 {
		if n := v >> (10 + 9*i) & 511; b[n>>6]&(1<<(n&63)) == 0 {
			return false
		}
	}
	return true
}

func (l *keyLayer) add(h uint64) {
	b, v := l.at(h)
	for i := range 6 {
		n := v >> (10 + 9*i) & 511
		b[n>>6] |= 1 << (n & 63)
	}
	l.room--
}

// mark sets Event.First on the rows of a batch. Call once per batch, in stream order, with every batch of the load.
func (f *firstWrites) mark(tables map[string]*TableBatch) {
	for name, tb := range tables {
		if f.full {
			return
		}
		tb.load = f.id
		tb.mixed = f.mixed[name]
		seed := xxhash.Sum64String(name)
		for i := range tb.Events {
			tb.Events[i].First = f.add(xxhash.Sum64String(tb.Events[i].PK) ^ seed)
		}
	}
}

// deleteKeys turns the keys of a batch into the deletes it needs. fresh are those that only rows from before a reload need.
func (w *Writer) deleteKeys(tb *TableBatch, kc *keyColumns, evs []Event, all []arrow.RecordBatch) (needed, fresh []arrow.RecordBatch) {
	if tb.load == nil || tb.again {
		return all, nil
	}
	w.mu.Lock()
	created := w.createdBy[tb.name()] == tb.load && !tb.mixed
	shared := slices.Contains(w.settings.SharedTables, strings.ToLower(tb.name()))
	w.mu.Unlock()
	if shared || !created && !tb.reloading {
		return all, nil
	}
	var first, other []Event
	for _, e := range evs {
		if e.First {
			first = append(first, e)
		} else {
			other = append(other, e)
		}
	}
	if len(first) == 0 {
		return all, nil
	}
	releaseAll(all)
	if len(other) > 0 {
		needed, _ = BuildKeyRecords(tb, kc, other, w.rowsBS)
	}
	if !created {
		fresh, _ = BuildKeyRecords(tb, kc, first, w.rowsBS)
	}
	return needed, fresh
}

// note remembers the delete files that can go when the reload of their table ends.
func (r *reloads) note(done []*Prepared) {
	for _, p := range done {
		if len(p.Fresh) == 0 {
			continue
		}
		name := p.NS + "." + p.Name
		if t, ok := r.tables[name]; ok && !t.resumed {
			for _, df := range p.Fresh {
				t.fresh = append(t.fresh, df.FilePath())
			}
			r.tables[name] = t
		}
	}
}

// deadAfter lists the equality deletes that nothing needs once the files up to a sequence number are gone: those the reload
// wrote only for them, and those older than every file that stays.
func deadAfter(ctx context.Context, t *table.Table, before int64, fresh []string) (out []iceberg.DataFile, err error) {
	store, err := t.FS(ctx)
	if err != nil {
		return nil, err
	}
	manifests, err := t.CurrentSnapshot().Manifests(ctx, store)
	if err != nil {
		return nil, err
	}
	own := make(map[string]bool, len(fresh))
	for _, path := range fresh {
		own[path] = true
	}
	oldest := t.CurrentSnapshot().SequenceNumber
	var deletes []iceberg.ManifestEntry
	for _, m := range manifests {
		for e, err := range m.Entries(ctx, store, true) {
			if err != nil {
				return nil, err
			}
			switch df := e.DataFile(); {
			case df.ContentType() == iceberg.EntryContentData && e.DataSequenceNumber() > before:
				oldest = min(oldest, e.DataSequenceNumber())
			case df.ContentType() == iceberg.EntryContentEqDeletes && own[df.FilePath()]:
				out = append(out, df)
			case df.ContentType() == iceberg.EntryContentEqDeletes:
				deletes = append(deletes, e)
			}
		}
	}
	for _, e := range deletes {
		if e.DataSequenceNumber() <= oldest {
			out = append(out, e.DataFile())
		}
	}
	return out, nil
}
