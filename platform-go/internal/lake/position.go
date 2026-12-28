package lake

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"dcraft/platform/internal/contract"
	"github.com/apache/iceberg-go"
)

const (
	positionPrefix = "cdc."
	reloadProperty = "dcraft.reload"
)

// ReloadMark returns the sequence number up to which files are from before an unfinished reload of the
// table (cdc-sink-go/reload.go), and whether there is one. When the reload ends, the sink removes all
// files up to it. So rows from both sides must never end up in one file, and files that only hold
// old rows must be given a sequence number that is not above it.
func (t *Table) ReloadMark() (before int64, open bool) {
	_, rest, _ := strings.Cut(t.Properties()[reloadProperty], " ")
	before, err := strconv.ParseInt(rest, 10, 64)
	return before, err == nil
}

type position struct {
	epoch uint64
	pos   []uint64
}

func positionOf(props iceberg.Properties) (p position, ok bool) {
	if json.Unmarshal([]byte(props["cdc.safe_pos"]), &p.pos) != nil {
		return p, false
	}
	epoch, err := strconv.ParseUint(props["cdc.epoch"], 10, 64)
	p.epoch = epoch
	return p, err == nil
}

func (p position) after(q position) bool {
	if p.epoch != q.epoch {
		return p.epoch > q.epoch
	}
	return slices.Compare(p.pos, q.pos) > 0
}

// Position returns the cdc.* keys (contract/README.md, section 2) that say how far this table has
// followed its source: the furthest ones in its history. Nil when the sink never wrote them.
func (t *Table) Position() iceberg.Properties {
	var best position
	var from iceberg.Properties
	consider := func(props iceberg.Properties) {
		if p, ok := positionOf(props); ok && (from == nil || p.after(best)) {
			best, from = p, props
		}
	}
	consider(t.Properties())
	for _, s := range t.Metadata().Snapshots() {
		if s.Summary != nil {
			consider(s.Summary.Properties)
		}
	}
	if from == nil {
		return nil
	}
	out := iceberg.Properties{}
	for k, v := range from {
		if strings.HasPrefix(k, positionPrefix) && k != "cdc.sink" {
			out[k] = v
		}
	}
	return out
}

// Stamp is the summary for a snapshot that a job commits on top of t. It repeats the source
// position, which stays true because the snapshot holds the same changes. Without it, expiring
// the sink's own snapshots would lose the position. Call it on the table given to a stage function.
func (t *Table) Stamp(job *contract.Job) iceberg.Properties {
	out := Summary(job)
	for k, v := range t.Position() {
		out[k] = v
	}
	// The sink trusts a reload only if every snapshot since its beginning is marked (cdc-sink-go/reload.go, alone).
	if before, open := t.ReloadMark(); open {
		at, snap := strconv.FormatInt(before, 10), t.CurrentSnapshot()
		if snap == nil || snap.SequenceNumber <= before {
			out[reloadProperty] = at
		} else if snap.Summary != nil {
			if mark := snap.Summary.Properties[reloadProperty]; mark == at || strings.HasPrefix(mark, at+" ") {
				out[reloadProperty] = mark
			}
		}
	}
	return out
}
