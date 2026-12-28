package delta

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
)

// Files that are written during a reload carry its mark in their name. At the end all other files
// go: their rows were either replaced during the reload, and are hidden, or did not come again.
// Joining files keeps the two kinds apart, and a file that is written again keeps its mark.
//
// Another program can also write to the table or join its files. Then old and new rows cannot be
// told apart any more, and nothing is removed.

const (
	ownFile  = "-connect"
	fileType = ".snappy.parquet"
)

func fileName(id, mark string) string {
	if mark != "" {
		mark = "-" + mark
	}
	return "part-" + id + ownFile + mark + fileType
}

// markOf reads the mark back. own is false for a file of another program.
func markOf(path string) (mark string, own bool) {
	name, ok := strings.CutSuffix(path, fileType)
	at := strings.LastIndex(name, ownFile)
	if !ok || at < 0 {
		return "", false
	}
	return strings.TrimPrefix(name[at+len(ownFile):], "-"), true
}

// markFor is the mark of a file that takes the place of others.
func markFor(files []*addFile) string {
	mark := ""
	for i, f := range files {
		m, _ := markOf(f.Path)
		if i > 0 && m != mark {
			return ""
		}
		mark = m
	}
	return mark
}

// A mark also holds the time at which the reload began. It is only compared with the files of other programs.
func (d *destination) StartReload(ctx context.Context, t *connect.Target, id string) (string, error) {
	x, err := d.table(t)
	if err != nil {
		return "", err
	}
	if err := x.refresh(ctx); err != nil || x.snap.version < 0 {
		return "", err
	}
	return fmt.Sprintf("%s-%d", id, time.Now().UnixMilli()), nil
}

// clockError is how much the clocks of two programs may differ.
const clockError = time.Hour

func (d *destination) EndReload(ctx context.Context, t *connect.Target, mark string, remove bool) (int64, error) {
	if !remove {
		return 0, nil
	}
	var began int64
	if _, err := fmt.Sscanf(mark[strings.LastIndex(mark, "-")+1:], "%d", &began); err != nil {
		return 0, connect.Fatal(errors.New("the mark of the reload cannot be read"))
	}
	x, err := d.table(t)
	if err != nil {
		return 0, err
	}
	if err := x.refresh(ctx); err != nil || x.snap.version < 0 {
		return 0, err
	}
	var gone int64
	for more := true; more; {
		var rows int64
		err := x.change(ctx, "DELETE", func() ([]action, error) {
			rows, more = 0, false
			var out []action
			for _, p := range x.snap.paths() {
				f := x.snap.files[p]
				m, own := markOf(p)
				if own && m == mark {
					continue
				}
				if !own && f.ModificationTime > began-clockError.Milliseconds() {
					return nil, connect.Fatal(errors.New("another program wrote to the Delta table during the reload, so old and new rows cannot be told apart"))
				}
				if len(out) == 20_000 { // the most for one version
					more = true
					continue
				}
				rows += f.facts().NumRecords
				if f.DeletionVector != nil {
					rows -= f.DeletionVector.Cardinality
				}
				out = append(out, removal(f, true))
			}
			return out, nil
		})
		if err != nil {
			return gone, err
		}
		gone += rows
	}
	return gone, nil
}
