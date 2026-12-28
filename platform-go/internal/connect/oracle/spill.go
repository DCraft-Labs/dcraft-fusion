package oracle

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"

	"dcraft/platform/internal/connect/spread"
	"dcraft/platform/internal/contract"
)

const (
	heldKeys  = 50_000     // of one pile in memory; the rest waits in a file
	heldBytes = 32 << 20   // and the rows that belong to them
	mostBytes = 1024 << 20 // of rows of one pile in its file. The others are looked up

	blockKeys, blockBytes = 2000, 1 << 20 // at most in one block of the file
	blocksOnce            = 16            // are read from it at the same time
)

// key names one row that was changed, or a table that was emptied.
type key struct {
	Table  int      `json:"t"` // its number in reader.order
	Values []string `json:"k,omitempty"`
	// Known once the transaction was committed:
	Pos     contract.Pos `json:"p"`
	At      int64        `json:"a,omitempty"` // milliseconds
	Emptied bool         `json:"e,omitempty"`
	Refill  bool         `json:"r,omitempty"` // and its rows have to be read again
	// Row is what the log says about a new row: its values in the order of the columns. Shape is the number of the
	// description of the table that this order belongs to.
	Row   []any `json:"w,omitempty"`
	Shape int   `json:"s,omitempty"`
}

// size is about what the row of a key takes.
func (k key) size() (n int) {
	for _, v := range k.Row {
		if s, ok := v.(string); ok {
			n += len(s)
		}
		n += 16
	}
	return n
}

// pile holds the keys of one transaction, or of all that were committed, in the order of the
// changes.
type pile struct {
	seq    string       // part of the transaction number that LogMiner does not always know
	first  uint64       // SCN of the first change
	blank  map[int]bool // tables with a change whose key is only in a later line
	undone bool         // a part of it was taken back, so its new rows have to be looked up
	held   []key
	bytes  int // of the rows in held
	stored int
	onDisk int // bytes of rows
	file   *os.File
	end    int64 // of the file
	blocks []block
}

// block is a part of the file of a pile.
type block struct {
	at         int64
	size, keys int
}

func (p *pile) add(k key) error {
	if len(p.held) >= heldKeys || p.bytes >= heldBytes {
		if err := p.store(); err != nil {
			return fmt.Errorf("a large transaction could not be put on the disk: %w", err)
		}
	}
	p.held, p.bytes = append(p.held, k), p.bytes+k.size()
	return nil
}

// store writes what is in memory to the file, in blocks that several processors make.
func (p *pile) store() error {
	if p.file == nil {
		f, err := os.CreateTemp("", "connect-*") // only this user may read it
		if err != nil {
			return err
		}
		if err := os.Remove(f.Name()); err != nil { // it vanishes with the process
			f.Close()
			return err
		}
		p.file = f
	}
	keep := p.onDisk < mostBytes
	if keep {
		p.onDisk += p.bytes
	}
	var parts [][]key
	spread.Portions(len(p.held), blockKeys, blockBytes, func(i int) int { return p.held[i].size() }, func(from, to int) error {
		parts = append(parts, p.held[from:to])
		return nil
	})
	raw, errs := make([][]byte, len(parts)), make([]error, len(parts))
	spread.Each(len(parts), 1, func(i int) {
		if !keep {
			for n := range parts[i] {
				parts[i][n].Row = nil
			}
		}
		raw[i], errs[i] = json.Marshal(parts[i])
	})
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for i, one := range raw {
		if _, err := p.file.WriteAt(one, p.end); err != nil {
			return err
		}
		p.blocks = append(p.blocks, block{at: p.end, size: len(one), keys: len(parts[i])})
		p.end += int64(len(one))
	}
	p.stored += len(p.held)
	clear(p.held) // or the rows would stay in memory
	p.held, p.bytes = p.held[:0], 0
	return nil
}

func (p *pile) len() int { return p.stored + len(p.held) }

func (p *pile) each(do func(key) error) error {
	for some := range slices.Chunk(p.blocks, blocksOnce) {
		keys, errs := make([][]key, len(some)), make([]error, len(some))
		spread.Each(len(some), 1, func(i int) { keys[i], errs[i] = p.load(some[i]) })
		if err := errors.Join(errs...); err != nil {
			return fmt.Errorf("a large transaction could not be read from the disk: %w", err)
		}
		for _, list := range keys {
			for _, k := range list {
				if err := do(k); err != nil {
					return err
				}
			}
		}
	}
	for _, k := range p.held {
		if err := do(k); err != nil {
			return err
		}
	}
	return nil
}

func (p *pile) load(b block) (keys []key, err error) {
	raw := make([]byte, b.size)
	if _, err := p.file.ReadAt(raw, b.at); err != nil {
		return nil, err
	}
	from := json.NewDecoder(bytes.NewReader(raw))
	from.UseNumber()
	if err := from.Decode(&keys); err != nil {
		return nil, err
	}
	if len(keys) != b.keys {
		return nil, errors.New("a part of it is missing")
	}
	return keys, nil
}

func (p *pile) close() {
	if p.file != nil {
		p.file.Close()
		p.file, p.blocks = nil, nil
	}
}
