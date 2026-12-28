package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/apache/iceberg-go/catalog"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
)

const (
	manifestsKept = 128 << 20 // bytes of manifests held per table
	copiesKept    = 64 << 20  // bytes of new data files held while their keys are read
)

// fileCopies holds whole files in memory. A file never changes once it is written.
type fileCopies struct {
	mu    sync.Mutex
	files map[string][]byte
	size  int
	limit int
	wants func(name string) bool
	fresh bool // when full: true drops everything and goes on, false keeps what it has
}

// manifestCache spares a commit from reading the manifests again that earlier commits wrote or read.
func manifestCache() *fileCopies {
	return &fileCopies{files: map[string][]byte{}, limit: manifestsKept, fresh: true,
		wants: func(name string) bool { return strings.HasSuffix(name, ".avro") }}
}

// newFileCopies keeps the data files of one batch until their key columns were read back.
func newFileCopies() *fileCopies {
	return &fileCopies{files: map[string][]byte{}, limit: copiesKept,
		wants: func(name string) bool { return strings.HasSuffix(name, ".parquet") }}
}

func (c *fileCopies) get(name string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.files[name]
	return b, ok
}

func (c *fileCopies) put(name string, b []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.files[name]; ok || len(b) > c.limit {
		return
	}
	if c.size+len(b) > c.limit {
		if !c.fresh {
			return
		}
		clear(c.files)
		c.size = 0
	}
	c.files[name] = b
	c.size += len(b)
}

// copyingIO is a table's storage that serves files from memory where it can.
type copyingIO struct {
	iceio.WriteFileIO
	copies  *fileCopies
	onReads bool // also keep what is read, not only what is written
}

func (c *copyingIO) Open(ctx context.Context, name string) (iceio.File, error) {
	if b, ok := c.copies.get(name); ok {
		return &memFile{Reader: bytes.NewReader(b), name: path.Base(name)}, nil
	}
	f, err := c.WriteFileIO.Open(ctx, name)
	if err != nil || !c.onReads || !c.copies.wants(name) {
		return f, err
	}
	b, err := io.ReadAll(f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	c.copies.put(name, b)
	return &memFile{Reader: bytes.NewReader(b), name: path.Base(name)}, nil
}

func (c *copyingIO) Create(ctx context.Context, name string) (iceio.FileWriter, error) {
	w, err := c.WriteFileIO.Create(ctx, name)
	if err != nil || !c.copies.wants(name) {
		return w, err
	}
	return &copyingWriter{FileWriter: w, copies: c.copies, name: name}, nil
}

func (c *copyingIO) WriteFile(ctx context.Context, name string, p []byte) error {
	err := c.WriteFileIO.WriteFile(ctx, name, p)
	if err == nil && c.copies.wants(name) {
		c.copies.put(name, bytes.Clone(p))
	}
	return err
}

type copyingWriter struct {
	iceio.FileWriter
	copies *fileCopies
	name   string
	buf    bytes.Buffer
	broken bool // too large or failed: no copy
}

func (w *copyingWriter) Write(p []byte) (int, error) {
	n, err := w.FileWriter.Write(p)
	if w.broken = w.broken || err != nil || w.buf.Len()+n > w.copies.limit; w.broken {
		w.buf = bytes.Buffer{}
	} else {
		w.buf.Write(p[:n])
	}
	return n, err
}

func (w *copyingWriter) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{w}, r)
}

func (w *copyingWriter) Close() error {
	err := w.FileWriter.Close()
	if err == nil && !w.broken {
		w.copies.put(w.name, w.buf.Bytes())
	}
	return err
}

type memFile struct {
	*bytes.Reader
	name string
}

func (f *memFile) Close() error               { return nil }
func (f *memFile) Stat() (fs.FileInfo, error) { return memInfo{f}, nil }

type memInfo struct{ f *memFile }

func (i memInfo) Name() string       { return i.f.name }
func (i memInfo) Size() int64        { return i.f.Reader.Size() }
func (i memInfo) Mode() fs.FileMode  { return 0o444 }
func (i memInfo) ModTime() time.Time { return time.Time{} }
func (i memInfo) IsDir() bool        { return false }
func (i memInfo) Sys() any           { return nil }

// oneTry is the catalog a transaction on a v3 table sees. iceberg-go would answer a lost race by replaying the staged
// snapshot by itself. Row positions belong to the files of one table state, so we find them again instead.
type oneTry struct{ catalog.Catalog }

func (oneTry) LoadTable(context.Context, table.Identifier) (*table.Table, error) {
	return nil, fmt.Errorf("%w: another writer was first", table.ErrCommitFailed)
}

func (c oneTry) LoadTableWithFullSnapshotHistory(ctx context.Context, id table.Identifier) (*table.Table, error) {
	if full, ok := c.Catalog.(table.FullSnapshotHistoryLoader); ok {
		return full.LoadTableWithFullSnapshotHistory(ctx, id)
	}
	return c.Catalog.LoadTable(ctx, id)
}

// through returns the table with its storage behind copies.
func through(t *table.Table, cat table.CatalogIO, copies *fileCopies, onReads bool) *table.Table {
	return table.New(t.Identifier(), t.Metadata(), t.MetadataLocation(), func(ctx context.Context) (iceio.IO, error) {
		base, err := t.FS(ctx)
		if err != nil {
			return nil, err
		}
		w, ok := base.(iceio.WriteFileIO)
		if !ok {
			return nil, fmt.Errorf("the storage of %s cannot be written to", strings.Join(t.Identifier(), "."))
		}
		return &copyingIO{WriteFileIO: w, copies: copies, onReads: onReads}, nil
	}, cat, table.WithSnapshotHistoryLimitedToRefsFrom(t))
}
