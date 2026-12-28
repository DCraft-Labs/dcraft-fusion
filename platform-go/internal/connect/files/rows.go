package files

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/shape"
)

const (
	formatCSV     = "CSV"
	formatJSON    = "JSON lines"
	formatParquet = "Parquet"
	formatAvro    = "Avro"
)

// content reads the rows of one file.
type content struct {
	// cols are the columns that the file names itself. JSON names none.
	cols []connect.Column
	// next returns io.EOF after the last row. raw is the text of a JSON row.
	next  func() (row map[string]any, raw []byte, err error)
	skip  func(n int64) error
	close func()
	// holds says that the last row has a share of the memory for large rows, which ends with the next one.
	holds func() bool
}

// formatOf decides by the name when a person did not choose.
func (o *options) formatOf(name string) (string, error) {
	if o.format != "" {
		return o.format, nil
	}
	lower := strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(name), ".gz"), ".gzip")
	for format, ends := range map[string][]string{formatCSV: {".csv", ".tsv", ".txt"}, formatJSON: {".json", ".jsonl", ".ndjson"}, formatParquet: {".parquet", ".parq", ".pq"}, formatAvro: {".avro"}} {
		if slices.ContainsFunc(ends, func(end string) bool { return strings.HasSuffix(lower, end) }) {
			return format, nil
		}
	}
	return "", errors.New("its name does not tell the format. Choose the format in the settings of the source")
}

func (s *source) openRows(ctx context.Context, t *tab, o object) (*content, error) {
	if o.Size == 0 {
		return &content{next: func() (map[string]any, []byte, error) { return nil, nil, io.EOF }, skip: func(int64) error { return nil }, close: func() {}}, nil
	}
	format, err := s.o.formatOf(o.Name)
	if err != nil {
		return nil, connect.Fatal(err)
	}
	if format == formatParquet {
		return openParquet(ctx, s.st, o, s.o.customer)
	}
	body := &steady{ctx: ctx, st: s.st, o: o}
	in := bufio.NewReaderSize(body, 1<<20) // SFTP asks for the parts of it at the same time
	start, err := in.Peek(2)
	if err != nil && err != io.EOF {
		_ = body.Close()
		return nil, err
	}
	if len(start) == 2 && start[0] == 0x1f && start[1] == 0x8b {
		z, err := gzip.NewReader(in)
		if err != nil {
			_ = body.Close()
			return nil, damaged(err)
		}
		in = bufio.NewReaderSize(z, 256<<10)
	}
	if format == formatAvro { // binary, so it has no text encoding
		c, err := avroRows(t, in, body)
		if err != nil {
			_ = body.Close()
			return nil, err
		}
		c.close = func() { _ = body.Close() }
		return c, nil
	}
	if format == formatMainframe {
		c, err := s.o.mainframeRows(t.p.name, in)
		if err != nil {
			_ = body.Close()
			return nil, err
		}
		c.close = func() { _ = body.Close() }
		return c, nil
	}
	text, err := s.o.decoded(in)
	if err != nil {
		_ = body.Close()
		return nil, err
	}
	var c *content
	left := &ration{room: room{ctx: ctx, who: s.o.customer}}
	if format == formatCSV {
		c, err = s.csvRows(t, rationed{text, left}, strings.HasSuffix(strings.TrimSuffix(strings.ToLower(o.Name), ".gz"), ".tsv"))
	} else {
		c = jsonRows(text, left)
	}
	if err != nil {
		_ = body.Close()
		left.free()
		return nil, err
	}
	c.close = func() { _ = body.Close(); left.free() }
	c.holds = func() bool { return left.taken > 0 }
	return c, nil
}

// damaged tells a broken file from a broken connection.
func damaged(err error) error {
	switch {
	case errors.Is(err, gzip.ErrHeader), errors.Is(err, gzip.ErrChecksum), errors.Is(err, io.ErrUnexpectedEOF):
		return connect.Fatal(errors.New("the compressed file is damaged or cut off"))
	}
	return err
}

// decoded turns the text into UTF-8 and removes the mark at its start.
func (o *options) decoded(in *bufio.Reader) (*bufio.Reader, error) {
	switch o.encoding {
	case "windows-1252":
		return bufio.NewReaderSize(transform.NewReader(in, charmap.Windows1252.NewDecoder()), 64<<10), nil
	case "UTF-16":
		return bufio.NewReaderSize(transform.NewReader(in, unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewDecoder()), 64<<10), nil
	}
	mark, err := in.Peek(3)
	if err != nil && err != io.EOF {
		return nil, damaged(err)
	}
	if string(mark) == "\xef\xbb\xbf" {
		_, _ = in.Discard(3)
	}
	return in, nil
}

func (s *source) csvRows(t *tab, in rationed, tabs bool) (*content, error) {
	r := csv.NewReader(in)
	r.ReuseRecord = true
	r.Comma = s.o.delimiter
	if tabs && !s.o.delimiterSet {
		r.Comma = '\t'
	}
	number := 0
	read := func() ([]string, error) {
		in.r.row()
		number++
		rec, err := r.Read()
		if errors.Is(err, errLong) {
			return nil, connect.Fatal(fmt.Errorf("row %d is longer than %d MB. Perhaps a quotation mark is not closed", number, longestLine>>20))
		}
		if errors.Is(err, errNoRoom) {
			return nil, err
		}
		var bad *csv.ParseError
		if errors.As(err, &bad) {
			switch {
			case errors.Is(err, csv.ErrFieldCount):
				return nil, connect.Fatal(fmt.Errorf("line %d has %d fields, but the first line has %d. Check the separator, or correct the file", bad.StartLine, len(rec), r.FieldsPerRecord))
			case errors.Is(err, csv.ErrQuote), errors.Is(err, csv.ErrBareQuote):
				return nil, connect.Fatal(fmt.Errorf("line %d has a quotation mark in the wrong place", bad.Line))
			}
		}
		if err != nil && err != io.EOF {
			return nil, damaged(err)
		}
		return rec, err
	}
	first, err := read()
	if err == io.EOF {
		return &content{next: func() (map[string]any, []byte, error) { return nil, nil, io.EOF }, skip: func(int64) error { return nil }}, nil
	}
	if err != nil {
		return nil, err
	}
	if len(first) > mostColumns {
		return nil, errColumns
	}
	names, held := make([]string, len(first)), []string(nil)
	for i, name := range first {
		if names[i] = strings.TrimSpace(name); !s.o.header || names[i] == "" {
			names[i] = fmt.Sprintf("column_%d", i+1)
		}
		if !utf8.ValidString(name) {
			return nil, errEncoding(1)
		}
		if slices.Contains(names[:i], names[i]) {
			return nil, connect.Fatal(fmt.Errorf("two columns are called %s", names[i]))
		}
	}
	if !s.o.header {
		held = slices.Clone(first)
	}
	c := &content{}
	for _, name := range names {
		c.cols = append(c.cols, t.typeOf(name, connect.Column{Name: name, Type: connect.String, Nullable: true}))
	}
	record := func() ([]string, error) {
		if held != nil {
			rec := held
			held = nil
			return rec, nil
		}
		return read()
	}
	c.next = func() (map[string]any, []byte, error) {
		rec, err := record()
		if err != nil {
			return nil, nil, err
		}
		row := make(map[string]any, len(rec))
		for i, text := range rec {
			if !utf8.ValidString(text) {
				line, _ := r.FieldPos(0)
				return nil, nil, errEncoding(line)
			}
			row[names[i]] = s.o.cell(c.cols[i].Type, text)
		}
		return row, nil, nil
	}
	c.skip = func(n int64) error {
		for ; n > 0; n-- {
			if _, err := record(); err != nil {
				return err
			}
		}
		return nil
	}
	return c, nil
}

func errEncoding(line int) error {
	return connect.Fatal(fmt.Errorf("line %d is not UTF-8 text. Choose the text encoding in the settings of the source", line))
}

// cell reads a CSV field. Without a type it stays text: guessing would turn 007 into 7.
func (o *options) cell(kind, text string) any {
	if o.nullText != "" && text == o.nullText || text == "" && kind != connect.String {
		return nil
	}
	return typed(kind, text)
}

// typed writes text in the type a person chose. What does not fit stays text, and the writer
// then keeps it in _cdc_misfits.
func typed(kind, text string) any {
	trimmed := strings.TrimSpace(text)
	switch kind {
	case connect.Int, connect.Long:
		if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
			return n
		}
	case connect.Float, connect.Double:
		if f, err := strconv.ParseFloat(trimmed, 64); err == nil {
			return shape.Float(f)
		}
	case connect.Boolean:
		if b, err := strconv.ParseBool(strings.ToLower(trimmed)); err == nil {
			return b
		}
	case connect.Decimal, connect.Date, connect.Time, connect.Timestamp, connect.Timestamptz:
		return trimmed
	}
	return text
}

func jsonRows(in *bufio.Reader, left *ration) *content {
	line, number := []byte(nil), 0
	read := func() error {
		for {
			if line = line[:0]; cap(line) > ordinary {
				line = nil // a large row must not stay in memory
			}
			left.row()
			number++
			for {
				part, err := in.ReadSlice('\n')
				line = append(line, part...)
				if limit := left.more(len(part)); limit == errLong {
					return connect.Fatal(fmt.Errorf("line %d is longer than %d MB. The file must have one JSON object per line", number, longestLine>>20))
				} else if limit != nil {
					return limit
				}
				if err == nil {
					break
				}
				if err == io.EOF {
					if len(strings.TrimSpace(string(line))) == 0 {
						return io.EOF
					}
					break
				}
				if !errors.Is(err, bufio.ErrBufferFull) {
					return damaged(err)
				}
			}
			if len(strings.TrimSpace(string(line))) > 0 {
				return nil
			}
		}
	}
	return &content{
		next: func() (map[string]any, []byte, error) {
			if err := read(); err != nil {
				return nil, nil, err
			}
			if len(line) > mostValues && values(line) > mostValues {
				return nil, nil, connect.Fatal(fmt.Errorf("line %d has more than %d values", number, mostValues))
			}
			v, err := shape.Value(line)
			row, ok := v.(map[string]any)
			if err == nil && !ok {
				err = errors.New("it is not a JSON object")
			}
			if err != nil {
				return nil, nil, connect.Fatal(fmt.Errorf("line %d: %w. The file must have one JSON object per line", number, err))
			}
			return row, line, nil
		},
		skip: func(n int64) error {
			for ; n > 0; n-- {
				if err := read(); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

// typeOf returns the type a person chose for a column, or the one that was found.
func (t *tab) typeOf(name string, found connect.Column) connect.Column {
	if c, ok := t.types[name]; ok {
		return c
	}
	return found
}

// learn makes sure that every value of a row has a column, and writes it in the type of that column.
func (t *tab) learn(cols []connect.Column, row map[string]any, raw []byte) (grew bool) {
	have := t.cols
	if cols == nil {
		for name, v := range row {
			if _, known := have.Find(name); known || v == nil {
				continue
			}
			var g shape.Guess
			g.Add(row, shape.Fields(raw))
			cols = g.Columns()
			break
		}
	}
	for _, c := range cols {
		c = t.typeOf(c.Name, c)
		if slices.Contains(t.Keys, c.Name) {
			c.Nullable = false
		}
		grew = have.Learn(c) || grew
	}
	for name, v := range row {
		c, known := have.Find(name)
		if !known {
			delete(row, name) // null, and no file ever had a value here
			continue
		}
		if s, ok := v.(string); ok && t.types[name].Type != "" {
			row[name] = typed(c.Type, s)
			continue
		}
		if n, ok := v.(json.Number); ok && c.Type == connect.Boolean {
			row[name] = n.String()
			continue
		}
		row[name] = shape.Fit(c.Type, v)
	}
	return grew
}
