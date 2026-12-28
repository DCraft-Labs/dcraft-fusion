package erase

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/apache/iceberg-go"
)

// check is the result of verify_erase. found is zero only when every file that any snapshot,
// branch or tag can still reach was read, and the person was in none of them.
type check struct {
	Found            int64            `json:"found"`
	RowsInTable      int64            `json:"found_rows_in_table_files"`
	InDeletes        int64            `json:"found_in_delete_files"`
	InStatistics     int              `json:"found_in_statistics"`
	InLeftovers      int              `json:"found_in_unused_files"`
	Snapshots        int              `json:"snapshots_checked"`
	Refs             int              `json:"branches_and_tags_checked"`
	NessieRefs       int              `json:"nessie_refs_without_table"` // other branches and tags of a Nessie server
	Manifests        int              `json:"manifests_checked"`
	Files            int              `json:"files_checked"`
	FolderListed     bool             `json:"folder_listed"`
	FolderUnreadable int              `json:"folder_unreadable"`
	SimilarStats     int              `json:"statistics_with_similar_start"`
	CurrentSnapshot  string           `json:"current_snapshot"`
	StartedAt        time.Time        `json:"started_at"`
	Requests         map[string]int64 `json:"requests"` // everybody who was looked for; found is for all of them together
}

// verify reads every file again, with nothing remembered from the erase job.
func (e *eraser) verify(ctx context.Context, t *task) (any, error) {
	out := &check{StartedAt: time.Now().UTC(), Requests: t.who.requests(nil)}
	md := t.table.Metadata()
	if s := t.table.CurrentSnapshot(); s != nil {
		out.CurrentSnapshot = ids([]int64{s.SnapshotID})[0]
	}
	for range md.Refs() {
		out.Refs++
	}
	var err error
	if out.NessieRefs, err = t.refuseNessieRefs(ctx); err != nil {
		return nil, err
	}
	all, err := t.inv.snapshots(ctx, md.Snapshots())
	if err != nil {
		return nil, err
	}
	out.Snapshots = len(all)
	files, manifests := map[string]fileUse{}, map[string]*manifest{}
	for _, ms := range all {
		for _, m := range ms {
			manifests[key(m.path)] = m
			for _, u := range m.uses {
				if have, ok := files[key(u.path)]; !ok || (u.live && !have.live) {
					files[key(u.path)] = u
				}
			}
		}
	}
	out.Manifests = len(manifests)
	if err := t.files.checkAll(ctx, slices.Collect(maps.Values(files))); err != nil {
		return nil, err
	}
	for k, u := range files {
		c, ok := t.files.known(u.path)
		if !ok || (c.missing && u.live) {
			return nil, fmt.Errorf("file %s is part of the table but could not be read", base(k))
		}
		if !c.missing {
			out.Files++
		}
		if u.content == iceberg.EntryContentData {
			out.RowsInTable += c.rows
		} else {
			out.InDeletes += c.rows
		}
	}
	for _, m := range manifests {
		for _, u := range m.uses {
			// The statistics of a file we could read are covered by its contents.
			if c, _ := t.files.known(u.path); c.missing && u.exact {
				out.InStatistics++
			} else if !c.dirty() && (u.exact || u.similar) {
				out.SimilarStats++
			}
		}
	}
	refs, err := t.references(ctx)
	if err != nil {
		return nil, err
	}
	left, listed, unreadable, err := t.leftovers(ctx, refs)
	if err != nil {
		return nil, err
	}
	out.InLeftovers, out.FolderListed, out.FolderUnreadable = len(left), listed, unreadable
	out.Found = out.RowsInTable + out.InDeletes + int64(out.InStatistics) + int64(out.InLeftovers)
	for id := range out.Requests {
		out.Requests[id] = out.Found
	}
	return out, nil
}
