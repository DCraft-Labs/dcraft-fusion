package erase

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/person"
	"github.com/apache/iceberg-go"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
	"github.com/twmb/avro/ocf"
	"golang.org/x/sync/errgroup"
)

const (
	filesAtOnce     = 4
	manifestsAtOnce = 8
	filePathFieldID = 2147483546 // file_path in position delete files (Iceberg spec)
)

// noPanic turns a panic into an error. Broken files are read in side goroutines, where a
// panic would stop the whole service and print whatever it holds.
func noPanic(err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("panic: %v", r)
	}
}

func isEOF(err error) bool { return errors.Is(err, io.EOF) }

// fileUse is one manifest entry.
type fileUse struct {
	path    string
	format  iceberg.FileFormat
	content iceberg.ManifestEntryContent
	live    bool // false: the entry only records that the file was removed
	seq     int64
	target  string           // for position deletes: the one data file they apply to, if known
	vector  iceberg.DataFile // set for deletion vectors
	exact   bool             // the entry's column statistics name the person
	similar bool             // the statistics hold the first letters of the person's value
}

// manifest is one manifest file. These never change.
type manifest struct {
	path string
	uses []fileUse
}

// inventory reads what snapshots refer to, each manifest once.
type inventory struct {
	fs   iceio.IO
	who  *people
	col  *column
	mu   sync.Mutex
	seen map[string]*manifest
}

func newInventory(fs iceio.IO, who *people, col *column) *inventory {
	return &inventory{fs: fs, who: who, col: col, seen: map[string]*manifest{}}
}

func (v *inventory) snapshot(ctx context.Context, s table.Snapshot) ([]*manifest, error) {
	list, err := s.Manifests(ctx, v.fs)
	if err != nil {
		return nil, fmt.Errorf("manifest list of snapshot %d: %w", s.SnapshotID, err)
	}
	out := make([]*manifest, len(list))
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(manifestsAtOnce)
	for i, m := range list {
		g.Go(func() (err error) {
			out[i], err = v.manifest(ctx, m)
			return err
		})
	}
	return out, g.Wait()
}

// snapshots returns every snapshot's manifests by snapshot ID.
func (v *inventory) snapshots(ctx context.Context, all []table.Snapshot) (map[int64][]*manifest, error) {
	out := make(map[int64][]*manifest, len(all))
	var mu sync.Mutex
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(manifestsAtOnce)
	for _, s := range all {
		g.Go(func() error {
			ms, err := v.snapshot(ctx, s)
			mu.Lock()
			out[s.SnapshotID] = ms
			mu.Unlock()
			return err
		})
	}
	return out, g.Wait()
}

func (v *inventory) manifest(ctx context.Context, m iceberg.ManifestFile) (got *manifest, err error) {
	defer noPanic(&err)
	k := key(m.FilePath())
	v.mu.Lock()
	got = v.seen[k]
	v.mu.Unlock()
	if got != nil {
		return got, nil
	}
	got = &manifest{path: m.FilePath()}
	for e, err := range m.Entries(ctx, v.fs, false) {
		if err != nil {
			return nil, fmt.Errorf("manifest %s: %w", base(m.FilePath()), err)
		}
		got.uses = append(got.uses, v.use(e))
	}
	v.mu.Lock()
	v.seen[k] = got
	v.mu.Unlock()
	return got, nil
}

func (v *inventory) use(e iceberg.ManifestEntry) fileUse {
	df := e.DataFile()
	u := fileUse{path: df.FilePath(), format: df.FileFormat(), content: df.ContentType(),
		live: e.Status() != iceberg.EntryStatusDELETED, seq: e.DataSequenceNumber()}
	lower, upper := df.LowerBoundValues(), df.UpperBoundValues()
	if u.content == iceberg.EntryContentPosDeletes {
		if ref := df.ReferencedDataFile(); ref != nil {
			u.target = *ref
			if table.IsDeletionVector(df) {
				u.vector = df
			}
		} else if lo := lower[filePathFieldID]; len(lo) > 0 && bytes.Equal(lo, upper[filePathFieldID]) {
			u.target = string(lo)
		}
	}
	for _, bounds := range []map[int][]byte{lower, upper} {
		for id, raw := range bounds {
			if id != v.col.id && !v.col.older[id] {
				continue
			}
			texts := boundTexts(v.col.typ, raw)
			u.exact = u.exact || v.who.finder().find(texts) != nobody
			u.similar = u.similar || slices.ContainsFunc(texts, v.who.startsWith)
		}
	}
	return u
}

func boundTexts(typ iceberg.Type, raw []byte) []string {
	switch typ.(type) {
	case iceberg.Int32Type, iceberg.Int64Type: // int columns may have become long later
		switch len(raw) {
		case 4:
			return person.Number(strconv.Itoa(int(int32(binary.LittleEndian.Uint32(raw)))))
		case 8:
			return person.Number(strconv.FormatInt(int64(binary.LittleEndian.Uint64(raw)), 10))
		}
	case iceberg.StringType:
		return person.Text(string(raw))
	case iceberg.BinaryType, iceberg.FixedType:
		return person.Bytes(raw)
	}
	lit, err := iceberg.LiteralFromBytes(typ, raw)
	if err != nil {
		return nil
	}
	if _, isUUID := typ.(iceberg.UUIDType); isUUID {
		return person.Text(lit.String())
	}
	return person.Number(lit.String())
}

// orphanManifest reads an avro file from the metadata folder that no snapshot uses.
// It returns nil for manifest lists, which name no data files.
func (v *inventory) orphanManifest(ctx context.Context, path string) (got *manifest, err error) {
	defer noPanic(&err)
	v.mu.Lock()
	got = v.seen[key(path)]
	v.mu.Unlock()
	if got != nil {
		return got, nil
	}
	f, err := v.fs.Open(ctx, path)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		return nil, err
	}
	head, err := ocf.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	meta := head.Metadata()
	head.Close()
	if len(meta["partition-spec"]) == 0 {
		return nil, nil
	}
	content := iceberg.ManifestContentData
	if string(meta["content"]) == "deletes" {
		content = iceberg.ManifestContentDeletes
	}
	m := iceberg.NewManifestBuilder(3, path, int64(len(raw)), 0, 0).Content(content).SequenceNumber(0, 0).Build()
	r, err := iceberg.NewManifestReader(m, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	got = &manifest{path: path}
	for {
		e, err := r.ReadEntry()
		if isEOF(err) {
			break
		}
		if err != nil {
			return nil, err
		}
		got.uses = append(got.uses, v.use(e))
	}
	v.mu.Lock()
	v.seen[key(path)] = got
	v.mu.Unlock()
	return got, nil
}

// stored is one file found in the table's folder.
type stored struct {
	path     string
	modified time.Time
}

// list returns the files in the table's own data and metadata folders. ok is false when
// the storage cannot list, or when files are kept in a folder other tables may share.
func list(ctx context.Context, store iceio.IO, t table.Metadata) (data, meta []stored, ok bool, err error) {
	walker, can := store.(iceio.ListableIO)
	if !can {
		return nil, nil, false, nil
	}
	ok = true
	root := strings.TrimRight(t.Location(), "/")
	for _, p := range []string{"write.data.path", "write.metadata.path", "write.object-storage.path", "write.folder-storage.path"} {
		v := key(t.Properties()[p]) + "/"
		if t.Properties()[p] != "" && !strings.HasPrefix(v, key(root)+"/data/") && !strings.HasPrefix(v, key(root)+"/metadata/") {
			ok = false
		}
	}
	for _, folder := range []struct {
		name string
		out  *[]stored
	}{{"data", &data}, {"metadata", &meta}} {
		err := walker.WalkDir(ctx, root+"/"+folder.name, func(path string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || d.IsDir() {
				return err
			}
			info, err := d.Info()
			if err != nil || info.Size() == 0 { // empty objects only mark a folder
				return err
			}
			*folder.out = append(*folder.out, stored{path, info.ModTime()})
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, nil, false, fmt.Errorf("list the %s folder: %w", folder.name, err)
		}
	}
	return data, meta, ok, nil
}

func formatOf(path string) (iceberg.FileFormat, bool) {
	switch strings.ToLower(path[strings.LastIndex(path, ".")+1:]) {
	case "parquet":
		return iceberg.ParquetFile, true
	case "orc":
		return iceberg.OrcFile, true
	case "avro":
		return iceberg.AvroFile, true
	case "puffin", "bin":
		return iceberg.PuffinFile, true
	}
	return "", false
}
