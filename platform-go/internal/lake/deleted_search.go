package lake

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"os"
	"sync"
	"sync/atomic"

	"github.com/apache/iceberg-go/table/dv"
)

// memorySearch holds all keys in memory.
type memorySearch struct {
	written []int64 // sequence number of every data file
	mu      sync.Mutex
	newest  map[keyHash]int64
	found   []*dv.RoaringPositionBitmap
}

func newMemorySearch(written []int64, count int64) *memorySearch {
	return &memorySearch{written: written, newest: map[keyHash]int64{}, found: make([]*dv.RoaringPositionBitmap, len(written))}
}

func (m *memorySearch) remove(keys []keyHash, seq int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range keys {
		m.newest[k] = max(m.newest[k], seq)
	}
	return nil
}

func (m *memorySearch) look(file int, rows []rowKey) error {
	for _, r := range rows {
		if m.newest[r.keyHash] > m.written[file] {
			mark(m.found, file, r.pos)
		}
	}
	return nil
}

func mark(found []*dv.RoaringPositionBitmap, file int, pos int64) {
	if found[file] == nil {
		found[file] = dv.NewRoaringPositionBitmap()
	}
	found[file].Set(uint64(pos))
}

func (m *memorySearch) finish(context.Context) ([]*dv.RoaringPositionBitmap, error) {
	return m.found, nil
}
func (m *memorySearch) close() {}

// diskSearch sorts deletes and rows by their key into parts on disk, so that one part of the deletes fits in memory.
// The files hold hashes with random seeds, never keys, and have no name: they are gone when the process ends.
type diskSearch struct {
	written []int64
	filter  *keyFilter
	deletes []*part
	rows    []*part
}

const (
	maxParts   = 512
	deleteSize = 24 // key, sequence number
	rowSize    = 28 // key, file, position
)

type part struct {
	mu sync.Mutex
	f  *os.File
	w  *bufio.Writer
}

func newDiskSearch(written []int64, count int64, room Room) (_ *diskSearch, err error) {
	d := &diskSearch{written: written, filter: newKeyFilter(count, room.Filter)}
	defer func() {
		if err != nil {
			d.close()
		}
	}()
	parts := min(maxParts, count*5/4/room.Keys+1)
	for range parts {
		for _, list := range []*[]*part{&d.deletes, &d.rows} {
			p, err := newPart(room.Dir)
			if err != nil {
				return nil, err
			}
			*list = append(*list, p)
		}
	}
	return d, nil
}

func newPart(dir string) (*part, error) {
	f, err := os.CreateTemp(dir, "lake-keys-*")
	if err != nil {
		return nil, noRoom(err)
	}
	if err := os.Remove(f.Name()); err != nil {
		f.Close()
		return nil, noRoom(err)
	}
	return &part{f: f, w: bufio.NewWriterSize(f, 32<<10)}, nil
}

func noRoom(err error) error {
	return fmt.Errorf("the search for deleted rows needs space for temporary files (lakeops.scratch in the Helm chart): %w", err)
}

func (d *diskSearch) remove(keys []keyHash, seq int64) error {
	out := make([][]byte, len(d.deletes))
	for _, k := range keys {
		d.filter.add(k)
		at := k.a % uint64(len(out))
		out[at] = binary.LittleEndian.AppendUint64(appendKey(out[at], k), uint64(seq))
	}
	return write(d.deletes, out)
}

func (d *diskSearch) look(file int, rows []rowKey) error {
	out := make([][]byte, len(d.rows))
	for _, r := range rows {
		if !d.filter.has(r.keyHash) {
			continue
		}
		at := r.a % uint64(len(out))
		b := binary.LittleEndian.AppendUint32(appendKey(out[at], r.keyHash), uint32(file))
		out[at] = binary.LittleEndian.AppendUint64(b, uint64(r.pos))
	}
	return write(d.rows, out)
}

func appendKey(b []byte, k keyHash) []byte {
	return binary.LittleEndian.AppendUint64(binary.LittleEndian.AppendUint64(b, k.a), k.b)
}

func readKey(b []byte) keyHash {
	return keyHash{binary.LittleEndian.Uint64(b), binary.LittleEndian.Uint64(b[8:])}
}

func write(parts []*part, data [][]byte) error {
	for i, b := range data {
		if len(b) == 0 {
			continue
		}
		p := parts[i]
		p.mu.Lock()
		_, err := p.w.Write(b)
		p.mu.Unlock()
		if err != nil {
			return noRoom(err)
		}
	}
	return nil
}

func (d *diskSearch) finish(ctx context.Context) ([]*dv.RoaringPositionBitmap, error) {
	d.filter = nil
	found := make([]*dv.RoaringPositionBitmap, len(d.written))
	newest := map[keyHash]int64{}
	for i := range d.deletes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		clear(newest)
		err := d.deletes[i].each(deleteSize, func(b []byte) {
			k := readKey(b)
			newest[k] = max(newest[k], int64(binary.LittleEndian.Uint64(b[16:])))
		})
		if err != nil {
			return nil, err
		}
		err = d.rows[i].each(rowSize, func(b []byte) {
			file := int(binary.LittleEndian.Uint32(b[16:]))
			if newest[readKey(b)] > d.written[file] {
				mark(found, file, int64(binary.LittleEndian.Uint64(b[20:])))
			}
		})
		if err != nil {
			return nil, err
		}
	}
	return found, nil
}

// each reads the part from the start, and gives its space back.
func (p *part) each(size int, fn func([]byte)) error {
	if err := p.w.Flush(); err != nil {
		return noRoom(err)
	}
	if _, err := p.f.Seek(0, io.SeekStart); err != nil {
		return noRoom(err)
	}
	r, b := bufio.NewReaderSize(p.f, 1<<20), make([]byte, size)
	for {
		if _, err := io.ReadFull(r, b); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return noRoom(err)
		}
		fn(b)
	}
	return p.f.Truncate(0)
}

func (d *diskSearch) close() {
	for _, p := range append(d.deletes, d.rows...) {
		_ = p.f.Close()
	}
}

// keyFilter answers "certainly not deleted" for most rows without a lookup on disk. It is a Bloom filter whose six bits
// for a key lie in one block of 64 bytes.
type keyFilter struct{ blocks [][8]uint64 }

func newKeyFilter(count, limit int64) *keyFilter {
	return &keyFilter{make([][8]uint64, max(1, min(count*10/8, limit)/64))}
}

func (f *keyFilter) block(k keyHash) *[8]uint64 {
	at, _ := bits.Mul64(k.b, uint64(len(f.blocks)))
	return &f.blocks[at]
}

func (f *keyFilter) add(k keyHash) {
	b := f.block(k)
	for i := range 6 {
		n := k.a >> (10 + 9*i) & 511
		atomic.OrUint64(&b[n>>6], 1<<(n&63))
	}
}

func (f *keyFilter) has(k keyHash) bool {
	b := f.block(k)
	for i := range 6 {
		if n := k.a >> (10 + 9*i) & 511; b[n>>6]&(1<<(n&63)) == 0 {
			return false
		}
	}
	return true
}
