package files

import (
	"bufio"
	"errors"
	"fmt"
	"io"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/mainframe"
)

const (
	formatMainframe = "Mainframe (EBCDIC)"
	judged          = 100 // records that are read before the first one is sent
)

// mainframeRows reads the records of a file that a mainframe program wrote. A copybook that does not
// belong to a file gives nonsense and no error, so the numbers of the first records are looked at.
func (o *options) mainframeRows(table string, in *bufio.Reader) (*content, error) {
	layout := o.mainframe[table]
	if layout == nil {
		return nil, connect.Fatal(fmt.Errorf("the table %s has no copybook", table))
	}
	records, err := layout.Records(in, o.records, o.recordLength)
	if err != nil {
		return nil, connect.Fatal(err)
	}
	said := func(err error) error {
		if wrong := (mainframe.Wrong{}); errors.As(err, &wrong) {
			return connect.Fatal(err)
		}
		return damaged(err)
	}
	type record struct {
		row  map[string]any
		size []byte
	}
	var tally mainframe.Tally
	number := int64(0)
	read := func() (record, error) {
		b, err := records.Next()
		if err == io.EOF {
			return record{}, err
		}
		if err != nil {
			return record{}, said(err)
		}
		number++
		row, err := layout.Row(b, &tally)
		if err != nil {
			return record{}, connect.Fatal(fmt.Errorf("record %d: %w", number, err))
		}
		return record{row, b}, nil
	}
	var held []record
	var later error
	for taken := 0; len(held) < judged && taken < batchBytes; {
		r, err := read()
		if err != nil {
			later = err // comes after the records before it
			break
		}
		taken += len(r.size)
		r.size = r.size[:len(r.size):len(r.size)]
		held = append(held, r)
	}
	if tally.Wrong*2 > tally.Numbers {
		return nil, connect.Fatal(fmt.Errorf("%d of %d numbers in the first %d records are no numbers. The copybook does not describe this file, or the file was changed on its way, for example sent as text",
			tally.Wrong, tally.Numbers, len(held)))
	}
	next := func() (record, error) {
		if len(held) > 0 {
			r := held[0]
			held = held[1:]
			return r, nil
		}
		if later != nil {
			return record{}, later
		}
		return read()
	}
	return &content{
		cols: layout.Columns(),
		next: func() (map[string]any, []byte, error) {
			r, err := next()
			return r.row, r.size, err
		},
		skip: func(n int64) error {
			for ; n > 0; n-- {
				if len(held) == 0 && later == nil {
					if _, err := records.Next(); err == io.EOF {
						return err
					} else if err != nil {
						return said(err)
					}
					number++
					continue
				}
				if _, err := next(); err != nil {
					return err
				}
			}
			return nil
		},
		close: func() {},
	}, nil
}
