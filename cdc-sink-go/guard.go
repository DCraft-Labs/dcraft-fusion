package main

import (
	"encoding/binary"
	"time"

	"github.com/cespare/xxhash/v2"
)

// SnapshotGuard remembers which keys CDC has touched while a first load is running, and drops snapshot rows for
// those keys that arrive in LATER batches (inside one batch Compact already decides). 64-bit hashes keep it small:
// tens of millions of keys fit in a few hundred MB. It lives in the (sequential) stream reader; guards.go stores it.
type SnapshotGuard struct {
	Open    bool      // a first load is running, or may be about to start
	Rows    bool      // rows of that load have arrived
	Since   time.Time // when it was opened
	Dropped int64
	touched map[string]*touchedKeys // by table
	first   *firstWrites            // nil when the load began in an earlier process
}

// touchedKeys belong to one epoch: when positions start over, the source is read again from now on, and its rows
// are then newer than every change of the epoch before.
type touchedKeys struct {
	epoch uint64
	keys  map[uint64]struct{}
}

func NewSnapshotGuard() *SnapshotGuard {
	return &SnapshotGuard{Open: true, Since: time.Now(), touched: map[string]*touchedKeys{}, first: newFirstWrites()}
}

// Close ends the load.
func (g *SnapshotGuard) Close() {
	*g = SnapshotGuard{Dropped: g.Dropped, touched: map[string]*touchedKeys{}}
}

func (g *SnapshotGuard) table(name string, epoch uint64) *touchedKeys {
	t := g.touched[name]
	if t == nil || epoch > t.epoch {
		t = &touchedKeys{epoch: epoch, keys: map[uint64]struct{}{}}
		g.touched[name] = t
	}
	return t
}

// Filter removes snapshot rows whose key was already touched by CDC in an earlier batch, then records this batch's
// CDC keys. Call once per batch, in stream order. It returns the keys that are new, one piece per table and epoch.
func (g *SnapshotGuard) Filter(tables map[string]*TableBatch) (pieces [][]byte) {
	for name, tb := range tables {
		if len(tb.Events) == 0 {
			continue
		}
		t := g.table(name, tb.Events[0].Epoch)
		kept := tb.Events[:0]
		for _, e := range tb.Events {
			if e.Epoch > t.epoch {
				t = g.table(name, e.Epoch)
			}
			if e.Snap {
				if _, hit := t.keys[xxhash.Sum64String(e.PK)]; hit {
					g.Dropped++
					continue
				}
			}
			kept = append(kept, e)
		}
		tb.Events = kept
		var piece []byte
		for _, e := range tb.Events {
			if e.Snap || e.Epoch < t.epoch {
				continue
			}
			h := xxhash.Sum64String(e.PK)
			if _, known := t.keys[h]; known {
				continue
			}
			t.keys[h] = struct{}{}
			if piece == nil {
				piece = binary.AppendUvarint(nil, uint64(len(name)))
				piece = append(piece, name...)
				piece = binary.BigEndian.AppendUint64(piece, t.epoch)
			}
			piece = binary.BigEndian.AppendUint64(piece, h)
		}
		if piece != nil {
			pieces = append(pieces, piece)
		}
	}
	return pieces
}

// forget drops the keys of a table that is loaded again from here on: the load brings the rows of these changes too, and
// the ones written before it will be removed. It returns the piece that says so.
func (g *SnapshotGuard) forget(name string) []byte {
	delete(g.touched, name)
	piece := append(binary.AppendUvarint(nil, uint64(len(name))), name...)
	return binary.BigEndian.AppendUint64(piece, 0)
}

// restore puts back a piece Filter returned. It reports false for one it cannot read.
func (g *SnapshotGuard) restore(piece string) bool {
	b := []byte(piece)
	n, used := binary.Uvarint(b)
	if used <= 0 || uint64(len(b)-used) < n+8 || (uint64(len(b)-used)-n)%8 != 0 {
		return false
	}
	name, b := string(b[used:used+int(n)]), b[used+int(n):]
	epoch := binary.BigEndian.Uint64(b)
	if len(b) == 8 {
		delete(g.touched, name) // written by forget
		return true
	}
	t := g.table(name, epoch)
	if epoch < t.epoch {
		return true
	}
	for b = b[8:]; len(b) > 0; b = b[8:] {
		t.keys[binary.BigEndian.Uint64(b)] = struct{}{}
	}
	return true
}

// Truncations remembers where tables were emptied, and drops rows older than that which arrive later: rows of a
// first load that was still running, and changes sent again after the source reader restarted. guards.go stores it.
type Truncations map[string]Mark

// Filter must be called once per batch, in stream order, before SnapshotGuard.Filter. It returns what is new.
func (t Truncations) Filter(tables map[string]*TableBatch) (added Truncations) {
	for name, tb := range tables {
		if tb.Truncate {
			if at, ok := t[name]; ok && at.Compare(tb.TruncatedAt) >= 0 {
				tb.Truncate = false // the same message again: the table was already emptied
			} else {
				t[name] = tb.TruncatedAt
				if added == nil {
					added = Truncations{}
				}
				added[name] = tb.TruncatedAt
			}
		}
		at, ok := t[name]
		if !ok {
			continue
		}
		kept := tb.Events[:0]
		for _, e := range tb.Events {
			if e.HasPos && at.Compare(Mark{Epoch: e.Epoch, Pos: e.Pos}) > 0 {
				continue
			}
			kept = append(kept, e)
		}
		tb.Events = kept
	}
	return added
}
