package files

import (
	"bytes"
	"context"

	"dcraft/platform/internal/connect/spread"
)

const readAhead = 2 // batches that are read while an earlier one is sent

// given is a row as the file has it. raw is the text of a JSON row.
type given struct {
	row map[string]any
	raw []byte
}

type batch struct {
	rows []given
	err  error // what came after the rows: io.EOF at the end of the file
	sent chan struct{}
}

// batches reads a file in a goroutine of its own and gives its rows to send, in their order. Rows that
// took a share of the memory are sent before the file is read on, because the share ends there.
func (c *content) batches(ctx context.Context, send func(rows []given, err error) error) error {
	var wait chan struct{}
	read := func(ctx context.Context) (b batch, more bool) {
		if wait != nil {
			select {
			case <-wait:
			case <-ctx.Done():
				return batch{err: ctx.Err()}, false
			}
			wait = nil
		}
		for size := 0; len(b.rows) < batchRows && size < batchBytes; {
			row, raw, err := c.next()
			if err != nil {
				b.err = err
				return b, false
			}
			takes := weight(row) + len(raw)
			if len(raw) <= ordinary {
				raw = bytes.Clone(raw) // the reader uses the memory of a small row again
			}
			b.rows = append(b.rows, given{row, raw})
			if size += takes; takes > ordinary {
				break
			}
		}
		if c.holds != nil && c.holds() {
			b.sent = make(chan struct{})
			wait = b.sent
		}
		return b, true
	}
	return spread.Ahead(ctx, readAhead, read, func(b batch) error {
		if err := send(b.rows, b.err); err != nil {
			return err
		}
		if b.sent != nil {
			close(b.sent)
		}
		return nil
	})
}

// weight is about what the values of a row take.
func weight(row map[string]any) (size int) {
	for _, v := range row {
		if s, ok := v.(string); ok {
			size += len(s)
		}
		size += 16
	}
	return size
}
