// Package contract holds the shapes shared between services. contract/README.md is the
// human version; when the two disagree, fix both.
package contract

import "encoding/json"

// Message types of event format 2.
const (
	TypeRows             = "cdc_transform"
	TypeSnapshotBegin    = "snapshot_begin" // rows of a first load follow; changes from here on win over them
	TypeSnapshotComplete = "snapshot_complete"
	TypeSchemaChange     = "schema_change"
	TypeTruncate         = "truncate"
	TypeHeartbeat        = "heartbeat"
	TypeReplay           = "replay" // from the control plane: write a message again that was set aside
)

// Pos is a place in the source's change log. Positions of one epoch sort in source order.
type Pos [3]uint64

// Compare returns -1, 0 or 1.
func (p Pos) Compare(q Pos) int {
	for i := range p {
		switch {
		case p[i] < q[i]:
			return -1
		case p[i] > q[i]:
			return 1
		}
	}
	return 0
}

// Message is one Redis entry: many events of one table.
type Message struct {
	Format         int               `json:"format"`
	Type           string            `json:"type"`
	ConnectionID   string            `json:"connection_id"`
	SourceSchema   string            `json:"source_schema"`
	SourceTable    string            `json:"source_table"`
	DestSchema     string            `json:"dest_schema"`
	DestTable      string            `json:"dest_table"`
	PrimaryKeys    []string          `json:"primary_keys"`
	SchemaID       int64             `json:"schema_id"`
	Epoch          uint64            `json:"epoch"`
	SafePos        Pos               `json:"safe_pos"`
	Snapshot       bool              `json:"snapshot"`
	Reload         bool              `json:"reload,omitempty"` // of snapshot_begin: the table was loaded before
	TransformSteps []json.RawMessage `json:"transform_steps"`
	TS             int64             `json:"ts,omitempty"` // of messages without rows: the source's clock
	Events         []Event           `json:"events"`
	Loaded         []LoadedTable     `json:"loaded,omitzero"` // of snapshot_complete: the source tables that are complete. Without it, all that began
}

// LoadedTable names a table at the source.
type LoadedTable struct {
	Schema string `json:"schema"`
	Table  string `json:"table"`
}

// Event is one row change. Op is INSERT, UPDATE or DELETE.
type Event struct {
	Op    string          `json:"op"`
	PK    json.RawMessage `json:"pk"`
	Pos   Pos             `json:"pos"`
	TS    int64           `json:"ts"`
	After json.RawMessage `json:"after,omitempty"`
}

// Snapshot summary keys written with every lake commit.
const (
	SummaryConnection = "cdc.connection"
	SummaryEpoch      = "cdc.epoch"
	SummarySafePos    = "cdc.safe_pos"
	SummaryTS         = "cdc.ts"
)
