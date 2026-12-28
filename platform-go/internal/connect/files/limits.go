package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/apache/arrow-go/v18/arrow/memory"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/share"
)

// One process reads the files of all customers. A file of a few KB can unpack to a row of many GB.
const (
	longestLine = 32 << 20
	mostColumns = 10_000
	mostValues  = 1_000_000 // inside one JSON row: each takes much more memory than text
	mostForFile = 256 << 20 // for the rows of a Parquet file that are unpacked together
	mostFooter  = 32 << 20  // the description of a Parquet file is read as a whole
	oneStep     = 32 << 20
	ordinary    = 1 << 20     // a row up to here needs no share
	rowTakes    = 3 * oneStep // the text, its values, and the message
)

var waitForRoom = 30 * time.Second

// largeRows is what large rows may take in this process, by customer. Ordinary rows need none of it.
var largeRows = &share.Share{All: 768 << 20, Each: 256 << 20}

var errNoRoom = errors.New("other files of yours with very large rows are being read. This one is tried again")

var errColumns = connect.Fatal(fmt.Errorf("the file has more than %d columns", mostColumns))

// room is what one open file has taken.
type room struct {
	ctx   context.Context
	who   string
	taken int64
}

func (r *room) take(n int64) error {
	if !largeRows.Wait(r.ctx, r.who, n, waitForRoom) {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		return errNoRoom
	}
	r.taken += n
	return nil
}

func (r *room) free() {
	if r.taken > 0 {
		largeRows.Give(r.who, r.taken)
		r.taken = 0
	}
}

// ration limits the text of one row.
type ration struct {
	room
	size int64
}

var errLong = errors.New("the row is too long")

// row begins the next row. The one before was sent when it was large.
func (r *ration) row() { r.size = 0; r.free() }

func (r *ration) more(n int) error {
	if r.size += int64(n); r.size > longestLine {
		return errLong
	}
	if r.size > ordinary && r.taken == 0 {
		return r.take(rowTakes)
	}
	return nil
}

// rationed counts what the CSV reader takes for one row. That reader looks a few KB ahead.
type rationed struct {
	in io.Reader
	r  *ration
}

func (c rationed) Read(p []byte) (int, error) {
	n, err := c.in.Read(p)
	if limit := c.r.more(n); limit != nil {
		return 0, limit
	}
	return n, err
}

// values counts the values in a JSON text without unpacking it.
func values(line []byte) (n int) {
	text := false
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case text && c == '\\':
			i++
		case c == '"':
			text = !text
		case !text && (c == ',' || c == '[' || c == '{'):
			n++
		}
	}
	return n
}

// counted gives memory to the Parquet reader and stops it when the rows that are unpacked together need
// too much. It counts anew for every batch, because the reader does not return everything it takes.
type counted struct {
	room
	live, had int64
}

var unlimited = memory.DefaultAllocator

type tooMuch struct{ error }

func (t tooMuch) Unwrap() error { return t.error }

func (c *counted) batch() { c.live, c.had = 0, 0; c.free() }

func (c *counted) add(n int) {
	c.live += int64(n)
	if c.live > mostForFile {
		panic(tooMuch{connect.Fatal(fmt.Errorf("a few rows of the file need more than %d MB of memory", mostForFile>>20))})
	}
	for c.live > c.had+oneStep { // the first step is free
		if err := c.take(oneStep); err != nil {
			panic(tooMuch{err})
		}
		c.had += oneStep
	}
}

func (c *counted) Allocate(size int) []byte {
	c.add(size)
	return unlimited.Allocate(size)
}

func (c *counted) Reallocate(size int, b []byte) []byte {
	if size > cap(b) {
		c.add(size) // both are in use while one is copied
		defer func() { c.live = max(c.live-int64(cap(b)), 0) }()
	}
	return unlimited.Reallocate(size, b)
}

func (c *counted) Free(b []byte) {
	c.live = max(c.live-int64(cap(b)), 0)
	unlimited.Free(b)
}

// guarded turns the stop of counted into an error, unless the reader did so already.
func guarded(do func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			stop, ok := p.(tooMuch)
			if !ok {
				panic(p)
			}
			err = stop.error
		}
	}()
	return do()
}
