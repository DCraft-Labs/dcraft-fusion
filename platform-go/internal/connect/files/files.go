// Package files reads CSV, JSON lines, Parquet, Avro and mainframe files from S3, Google Cloud Storage,
// Azure Blob Storage and SFTP servers. One pattern of file names makes one table.
//
// Every listing is compared with the versions that were read before (index.go), so a file that
// arrives late with an old time is found. A file that changed is read again. When file and row
// number are the key, rows that it no longer has are deleted. Rows of a file that was removed
// from the bucket stay: most buckets remove or archive old files on purpose.
package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/shape"
	"dcraft/platform/internal/connect/mainframe"
)

const (
	tableSchema = "files"
	colFile     = "_file"
	colRow      = "_row"
	sampleFiles = 3
	sampleRows  = 300
)

func init() {
	connect.RegisterSource("files_s3", opener(openS3))
	connect.RegisterSource("files_gcs", opener(openGCS))
	connect.RegisterSource("files_azure", opener(openAzure))
	connect.RegisterSource("files_sftp", opener(openSFTP))
}

type options struct {
	tables       []pattern
	format       string // empty: by the name of the file
	encoding     string
	delimiter    rune
	delimiterSet bool
	header       bool
	nullText     string
	keys         map[string][]string
	types        map[string]map[string]connect.Column
	every        time.Duration
	settle       time.Duration
	leaveOut     map[string]bool
	mainframe    map[string]*mainframe.Layout
	records      string // how the records of a mainframe file follow each other
	recordLength int
	customer     string // given by the control plane, for the limits in limits.go
}

type pattern struct {
	name, prefix string
	fits         *regexp.Regexp
}

type source struct {
	o  *options
	st store
}

func opener(open func(context.Context, connect.Settings) (store, error)) connect.OpenSource {
	return func(ctx context.Context, set connect.Settings) (connect.Source, error) {
		o, err := parse(set)
		if err != nil {
			return nil, connect.Fatal(err)
		}
		st, err := open(ctx, set)
		if err != nil {
			return nil, err
		}
		return &source{o: o, st: st}, nil
	}
}

func parse(set connect.Settings) (*options, error) {
	if err := set.Need("tables"); err != nil {
		return nil, err
	}
	o := &options{encoding: set.Str("encoding"), header: set.Bool("csv_header", true), nullText: set.Str("null_text"),
		every: time.Duration(max(set.Int("every_seconds", 300), 10)) * time.Second, settle: time.Duration(max(set.Int("settle_seconds", 0), 0)) * time.Second,
		delimiter: ',', leaveOut: map[string]bool{}, customer: set.Str("customer")}
	names, patterns, err := shape.Lines("Tables", set.Str("tables"), "=")
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		text := strings.TrimPrefix(patterns[name], "/")
		o.tables = append(o.tables, pattern{name: name, prefix: shape.Prefix(text), fits: shape.Pattern(text)})
	}
	if len(o.tables) == 0 {
		return nil, errors.New("enter at least one table, such as: orders = exports/orders/**/*.csv")
	}
	switch f := set.Str("format"); f {
	case formatCSV, formatJSON, formatParquet, formatAvro:
		o.format = f
	case formatMainframe:
		o.format, o.records, o.recordLength = f, set.Str("records"), set.Int("record_length", 0)
		var err error
		if o.mainframe, err = mainframe.Layouts(set.Str("copybooks"), set.Str("record_types"), set.Str("code_page"), names); err != nil {
			return nil, err
		}
	case "", "by file name":
	default:
		return nil, fmt.Errorf("the format %q is not known", f)
	}
	// Str removes spaces, and a tab is one of the separators.
	switch d, _ := set["csv_delimiter"].(string); d {
	case "":
	case "tab", `\t`, "\t":
		o.delimiter, o.delimiterSet = '\t', true
	default:
		r, n := utf8.DecodeRuneInString(d)
		if n != len(d) || r == '"' || r == '\n' || r == '\r' || r == utf8.RuneError {
			return nil, errors.New("the CSV separator must be one character, or the word tab")
		}
		o.delimiter, o.delimiterSet = r, true
	}
	if o.keys, err = shape.Keys("Key fields", set.Str("key_fields")); err != nil {
		return nil, err
	}
	if o.types, err = shape.Types("Column types", set.Str("column_types")); err != nil {
		return nil, err
	}
	for _, line := range strings.Split(set.Str("leave_out"), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			o.leaveOut[line] = true
		}
	}
	return o, nil
}

func (s *source) Close() error { return s.st.Close() }

func (o *options) table(name string) (pattern, error) {
	for _, p := range o.tables {
		if p.name == name {
			return p, nil
		}
	}
	return pattern{}, connect.Fatal(fmt.Errorf("the table %s is copied, but the settings of the source have no line for it", name))
}

// each lists the files of a table. Files that are still settling are left for the next time.
func (s *source) each(ctx context.Context, p pattern, call func(object) error) error {
	now := time.Now()
	return s.st.list(ctx, p.prefix, func(o object) error {
		if strings.HasSuffix(o.Name, "/") || !p.fits.MatchString(o.Name) || s.o.leaveOut[o.Name] {
			return nil
		}
		if s.o.settle > 0 && now.Sub(o.Modified) < s.o.settle {
			return nil
		}
		return call(o)
	})
}

var errEnough = errors.New("enough files")

func (s *source) Check(ctx context.Context) error {
	for _, p := range s.o.tables {
		var one *object
		err := s.each(ctx, p, func(o object) error {
			if o.Size == 0 {
				return nil
			}
			one = &o
			return errEnough
		})
		if err != nil && !errors.Is(err, errEnough) {
			return err
		}
		if one == nil {
			continue // files may come later; Discover shows that there are none yet
		}
		if _, err := s.o.formatOf(one.Name); err != nil {
			return connect.Fatal(fmt.Errorf("%s: %w", one.Name, err))
		}
		body, err := s.st.open(ctx, *one, 0, 1)
		if err != nil {
			if errors.Is(err, errChanged) {
				continue
			}
			return s.said("read "+one.Name, err)
		}
		_, err = io.Copy(io.Discard, body)
		_ = body.Close()
		if err != nil {
			return s.said("read "+one.Name, err)
		}
	}
	return nil
}

// said keeps an explanation that was given already.
func (s *source) said(doing string, err error) error {
	if refused := (refusal{}); errors.As(err, &refused) {
		return refused.error
	}
	return s.st.explain(doing, err)
}

func (s *source) Discover(ctx context.Context) ([]connect.Table, error) {
	var out []connect.Table
	for _, p := range s.o.tables {
		t := s.newTab(p, &tabState{})
		if err := s.describe(ctx, t); err != nil {
			return nil, err
		}
		out = append(out, t.table())
	}
	return out, nil
}

// tab is one table while it is read.
type tab struct {
	*tabState
	p     pattern
	cols  *shape.Columns
	types map[string]connect.Column
	idx   *index
	pass  uint32
	told  bool // Schema was called
}

func (s *source) newTab(p pattern, st *tabState) *tab {
	t := &tab{tabState: st, p: p, cols: shape.NewColumns(st.Columns), types: s.o.types[p.name], idx: &index{files: map[uint64]seen{}}}
	return t
}

func (s *source) keysOf(name string) []string {
	if named := s.o.keys[name]; len(named) > 0 {
		return named
	}
	return []string{colFile, colRow}
}

func (t *tab) positional() bool {
	return len(t.Keys) == 2 && t.Keys[0] == colFile && t.Keys[1] == colRow
}

func (t *tab) table() connect.Table {
	return connect.Table{Schema: tableSchema, Name: t.p.name, Columns: t.cols.List, Keys: t.Keys}
}

// describe finds the columns of a table from the newest of its first files.
func (s *source) describe(ctx context.Context, t *tab) error {
	t.Keys = s.keysOf(t.p.name)
	if t.positional() {
		t.cols.Learn(connect.Column{Name: colFile, Type: connect.String})
		t.cols.Learn(connect.Column{Name: colRow, Type: connect.Long})
	}
	var found []object
	err := s.each(ctx, t.p, func(o object) error {
		if o.Size == 0 {
			return nil
		}
		if found = append(found, o); len(found) == 1000 {
			return errEnough
		}
		return nil
	})
	if err != nil && !errors.Is(err, errEnough) {
		return err
	}
	slices.SortFunc(found, func(a, b object) int { return b.Modified.Compare(a.Modified) })
	var cols []connect.Column
	var guess shape.Guess
	for _, o := range found[:min(len(found), sampleFiles)] {
		c, err := s.openRows(ctx, t, o)
		if errors.Is(err, errChanged) {
			continue
		}
		if err != nil {
			return s.inFile(o.Name, err)
		}
		cols = append(cols, c.cols...)
		for n := 0; c.cols == nil && n < sampleRows; n++ {
			row, raw, err := c.next()
			if err == io.EOF || errors.Is(err, errChanged) {
				break
			}
			if err != nil {
				c.close()
				return s.inFile(o.Name, err)
			}
			guess.Add(row, shape.Fields(raw))
		}
		c.close()
	}
	all := shape.NewColumns(append(cols, guess.Columns()...))
	for _, k := range t.Keys { // first the keys
		c, ok := all.Find(k)
		if !ok {
			if t.positional() {
				continue
			}
			c = connect.Column{Name: k, Type: connect.String}
		}
		c = t.typeOf(k, c)
		c.Nullable = false
		t.cols.Learn(c)
	}
	for _, c := range all.List {
		if !slices.Contains(t.Keys, c.Name) {
			t.cols.Learn(t.typeOf(c.Name, c))
		}
	}
	t.Columns = t.cols.List
	return nil
}

func (s *source) inFile(name string, err error) error {
	if err == nil || errors.Is(err, errChanged) || errors.Is(err, context.Canceled) {
		return err
	}
	if refused := (refusal{}); errors.As(err, &refused) {
		return refused.error
	}
	return fmt.Errorf("the file %s: %w", name, err)
}
