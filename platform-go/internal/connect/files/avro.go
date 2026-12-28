package files

import (
	"errors"
	"fmt"
	"io"

	"github.com/twmb/avro"
	"github.com/twmb/avro/ocf"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/kafka"
)

// Writers make blocks of 64 KB or so. One process reads the files of all customers, so a block
// that unpacks to more than this is refused.
const mostBlock = 32 << 20

// broken keeps what went wrong while the file was fetched, which is not the fault of the file.
type broken struct {
	in  io.Reader
	err error
}

func (b *broken) Read(p []byte) (int, error) {
	n, err := b.in.Read(p)
	if err != nil && err != io.EOF {
		b.err = err
	}
	return n, err
}

// avroRows reads an Avro object container file, which carries its schema.
func avroRows(t *tab, in io.Reader, body *steady) (*content, error) {
	from := &broken{in: in}
	said := func(err error) error {
		if from.err != nil {
			return damaged(from.err)
		}
		return connect.Fatal(fmt.Errorf("it is not a whole Avro object container file, or a block is larger than %d MB", mostBlock>>20))
	}
	file, err := ocf.NewReader(from, ocf.WithSchemaOpts(avro.WithLaxNames(nil)), ocf.WithMaxBlockBytes(mostBlock), ocf.WithMaxDecompressedBlockBytes(mostBlock))
	if err != nil {
		return nil, said(err)
	}
	columns, row := kafka.AvroRows(file.Schema())
	if len(columns) > mostColumns {
		return nil, errColumns
	}
	c := &content{}
	for _, col := range columns {
		c.cols = append(c.cols, t.typeOf(col.Name, col))
	}
	read := func() (any, error) {
		var v any
		err := file.Decode(&v)
		if errors.Is(err, io.EOF) && from.err == nil {
			return nil, io.EOF // ocf says io.EOF only between two blocks
		}
		if err != nil {
			return nil, said(err)
		}
		return v, nil
	}
	c.next = func() (map[string]any, []byte, error) {
		v, err := read()
		if err != nil {
			return nil, nil, err
		}
		return row(v), nil, nil
	}
	c.skip = func(n int64) error {
		for ; n > 0; n-- {
			if _, err := read(); err != nil {
				return err
			}
		}
		return nil
	}
	return c, nil
}
