package contract

import (
	"encoding/json"
	"time"
)

// Job kinds run by lakeops.
const (
	JobMeasure       = "measure"        // table size and health -> lake_table_stats
	JobCompact       = "compact"        // merge small files, turn equality deletes into deletion vectors
	JobExpire        = "expire"         // drop old snapshots
	JobRemoveOrphans = "remove_orphans" // delete files no snapshot uses
	JobUpgradeV3     = "upgrade_v3"     // one-way format upgrade
	JobErase         = "erase"          // remove one person's rows, then the files that held them
	JobVerifyErase   = "verify_erase"   // prove the person is gone from every live file
	JobProof         = "proof"          // compare source and lake
	JobScanPersonal  = "scan_personal"  // suggest column tags from samples
)

// Job is one claimed piece of work.
type Job struct {
	ID            string          `json:"job_id"`
	Module        string          `json:"module"`
	Kind          string          `json:"kind"`
	BankID        *string         `json:"bank_id"`
	ConnectionID  *string         `json:"connection_id"`
	DestinationID *string         `json:"destination_id"`
	TableRef      *string         `json:"table_ref"`
	Payload       json.RawMessage `json:"payload"`
	Attempt       int             `json:"attempt"`
	LeaseUntil    time.Time       `json:"lease_until"`
}

// Decision is one line of the per-minute decision summary.
type Decision struct {
	Minute         time.Time `json:"minute"`
	Module         string    `json:"module"`
	PolicyID       *string   `json:"policy_id"`
	Subject        string    `json:"subject"`
	Decision       string    `json:"decision"`
	Mode           string    `json:"mode"`
	Count          int64     `json:"count"`
	EstimatedBytes int64     `json:"estimated_bytes"`
	EstimatedUSD   float64   `json:"estimated_usd"`
}
