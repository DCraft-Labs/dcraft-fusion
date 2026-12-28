package upkeep

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"dcraft/platform/internal/lake"
	iceio "github.com/apache/iceberg-go/io"
)

const metadataLimit = 256 << 20

// ownFolder makes sure that the folder is the table's own before unused files in it are deleted. The catalog may be
// a server that somebody typed, and what it says decides which files count as unused. So the folder has to hold the
// table's metadata file, that file has to say the same as the catalog, and there may be no other table in the folder.
func ownFolder(ctx context.Context, store iceio.IO, t *lake.Table, files []stored) error {
	folder, at := t.Metadata().Location(), t.MetadataLocation()
	_, inBucket, _ := strings.Cut(strings.TrimRight(folder, "/"), "/")
	if scheme, rest, ok := strings.Cut(strings.TrimRight(folder, "/"), "://"); ok && scheme != "file" {
		_, inBucket, _ = strings.Cut(rest, "/")
	}
	if inBucket == "" {
		return permanentf("the table has no folder of its own, so its unused files cannot be told from others")
	}
	if !lake.Within(folder, at) {
		return permanentf("the table's metadata file is not in the table's folder, so it is not certain that the folder is its own. Nothing is deleted")
	}
	var there struct {
		UUID     string `json:"table-uuid"`
		Location string `json:"location"`
		Snapshot *int64 `json:"current-snapshot-id"`
	}
	if err := readMetadata(ctx, store, at, &there); err != nil {
		return fmt.Errorf("read the table's metadata file: %w", err)
	}
	var here int64 = -1
	if snap := t.CurrentSnapshot(); snap != nil {
		here = snap.SnapshotID
	}
	if there.Snapshot == nil {
		there.Snapshot = new(int64(-1))
	}
	if there.UUID != t.Metadata().TableUUID().String() || strings.TrimRight(there.Location, "/") != strings.TrimRight(folder, "/") || *there.Snapshot != here {
		return permanentf("the catalog and the table's metadata file do not say the same about this table. Nothing is deleted")
	}
	mine := path.Dir(lake.Place(at))
	var written, newest time.Time
	for _, f := range files {
		if !f.isMetadata() {
			continue
		}
		if path.Dir(lake.Place(f.path)) != mine {
			return permanentf("there is another table in this table's folder. Nothing is deleted")
		}
		if lake.Place(f.path) == lake.Place(at) {
			written = f.at
		}
		if f.at.After(newest) {
			newest = f.at
		}
	}
	// On Nessie another branch may have a newer version. The clean-up there looks at all branches.
	if t.Settings.Catalog != "nessie" && newest.Sub(written) > time.Hour {
		return fmt.Errorf("there are newer versions of the table in its folder than the one the catalog shows. Nothing is deleted before the next change of the table")
	}
	return nil
}

func readMetadata(ctx context.Context, store iceio.IO, name string, out any) error {
	f, err := store.Open(ctx, name)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(name, ".gz") || strings.HasSuffix(name, ".gz.metadata.json") {
		if r, err = gzip.NewReader(f); err != nil {
			return err
		}
	}
	return json.NewDecoder(io.LimitReader(r, metadataLimit)).Decode(out)
}
