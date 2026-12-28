package lake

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
	"golang.org/x/sync/errgroup"
)

const (
	cacheLimit     = 512 << 20
	parallelReads  = 16
	manifestSuffix = ".avro"
)

// metaCache keeps manifests and manifest lists in memory. They never change once written.
//
// The sink adds a few manifests per second, so a busy table has thousands of them. Reading them
// from S3 for each commit attempt would take longer than the time between two sink commits, and
// our commit would lose every time. With the cache an attempt only reads what is new.
type metaCache struct {
	mu    sync.Mutex
	files map[string][]byte
	size  int
}

func (c *metaCache) get(name string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.files[name]
	return b, ok
}

func (c *metaCache) put(name string, b []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.files[name]; ok || c.size+len(b) > cacheLimit {
		return
	}
	c.files[name] = b
	c.size += len(b)
}

// cachedIO reads manifests through the cache and passes everything else on.
type cachedIO struct {
	iceio.WriteFileIO
	cache    *metaCache
	onRemove func(string)
}

func (c *cachedIO) Open(ctx context.Context, name string) (iceio.File, error) {
	if !strings.HasSuffix(name, manifestSuffix) {
		return c.WriteFileIO.Open(ctx, name)
	}
	b, ok := c.cache.get(name)
	if !ok {
		f, err := c.WriteFileIO.Open(ctx, name)
		if err != nil {
			return nil, err
		}
		b, err = io.ReadAll(f)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		c.cache.put(name, b)
	}
	return &memFile{Reader: bytes.NewReader(b), name: path.Base(name)}, nil
}

func (c *cachedIO) removed(name string) {
	if c.onRemove != nil {
		c.onRemove(name)
	}
}

func (c *cachedIO) Remove(ctx context.Context, name string) error {
	err := c.WriteFileIO.Remove(ctx, name)
	if err == nil {
		c.removed(name)
	}
	return err
}

// cachedBulkIO is cachedIO for storage that deletes many files in one request.
type cachedBulkIO struct {
	*cachedIO
	bulk iceio.BulkRemovableIO
}

func (c *cachedBulkIO) DeleteFiles(ctx context.Context, names []string) ([]string, error) {
	done, err := c.bulk.DeleteFiles(ctx, names)
	for _, n := range done {
		c.removed(n)
	}
	return done, err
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

// MetaIO is the table's storage with manifests cached for as long as the table is in use.
func (t *Table) MetaIO(ctx context.Context) (iceio.IO, error) {
	base, err := t.Table.FS(ctx)
	if err != nil {
		return nil, err
	}
	switch base.(type) {
	case *cachedIO, *cachedBulkIO:
		return base, nil
	}
	w, ok := base.(iceio.WriteFileIO)
	if !ok {
		return nil, fmt.Errorf("the storage of %s cannot be written to", strings.Join(t.Identifier(), "."))
	}
	c := &cachedIO{WriteFileIO: w, cache: t.cache, onRemove: t.OnRemove}
	if bulk, ok := base.(iceio.BulkRemovableIO); ok {
		return &cachedBulkIO{cachedIO: c, bulk: bulk}, nil
	}
	return c, nil
}

// warm reads the manifests of the current snapshot side by side, before they are needed one by one.
func (t *Table) warm(ctx context.Context) error {
	snap := t.CurrentSnapshot()
	if snap == nil {
		return nil
	}
	store, err := t.MetaIO(ctx)
	if err != nil {
		return err
	}
	manifests, err := snap.Manifests(ctx, store)
	if err != nil {
		return err
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(parallelReads)
	for _, m := range manifests {
		if _, ok := t.cache.get(m.FilePath()); ok {
			continue
		}
		g.Go(func() error {
			f, err := store.Open(gctx, m.FilePath())
			if err != nil {
				return err
			}
			return f.Close()
		})
	}
	return g.Wait()
}

// oneTry is the catalog a transaction sees. iceberg-go would answer a lost race by replaying the
// staged snapshot on the new table state by itself. The snapshot would then carry a source
// position (cdc.*) and checks that belong to the old state, so Table.Commit stages again instead.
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

// staging is the same table with cached manifests and without iceberg-go's own retries.
func (t *Table) staging() *Table {
	out := *t
	out.Table = table.New(t.Identifier(), t.Metadata(), t.MetadataLocation(), t.MetaIO, oneTry{t.cat},
		table.WithSnapshotHistoryLimitedToRefsFrom(t.Table))
	return &out
}

// after is the table as a commit left it.
func (t *Table) after(done *table.Table) *Table {
	out := *t
	out.Table = table.New(t.Identifier(), done.Metadata(), done.MetadataLocation(), t.Table.FS, t.cat)
	return &out
}
