package main

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"net/http"
	"time"

	iceio "github.com/apache/iceberg-go/io"
)

// Settings say how to open one destination's catalog and how to create tables in it. They hold secrets: never log
// them. The control plane builds them in app/services/platform/upkeep_destinations.py.
type Settings struct {
	DestinationID    string             `json:"destination_id"`
	Catalog          string             `json:"catalog"` // see OpenCatalog
	Name             string             `json:"name"`
	URI              string             `json:"uri"`
	Warehouse        string             `json:"warehouse"`
	AWS              AWS                `json:"aws"`
	Properties       map[string]string  `json:"properties"` // iceberg-go catalog and storage properties
	FormatVersion    int                `json:"format_version"`
	MaxFormatVersion int                `json:"max_format_version"`
	Compression      string             `json:"compression"`
	TableProperties  map[string]string  `json:"table_properties"` // for new tables
	OwnStorage       bool               `json:"own_storage"`      // storage access never comes from the environment
	Encryption       Encryption         `json:"encryption"`
	OwnIdentity      bool               `json:"own_identity"`  // the operator lets destinations without keys use the pod\'s own identity
	SharedTables     []string           `json:"shared_tables"` // lake tables that other connections write to as well
	OneStep          bool               `json:"one_step"`      // the changes of one source transaction become visible in all tables at once
	History          map[string]History `json:"history"`       // tables that are kept with every version of their rows, by name
	Warning          string             `json:"-"`             // what a person should know about the storage keys
	installation     bool               // the catalog is this installation\'s own, and so are the storage keys
}

// AWS is the identity used for Glue and S3. Empty keys mean the pod's own identity, if that is allowed.
type AWS struct {
	Region          string `json:"region"`
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	SessionToken    string `json:"session_token"`
	RoleARN         string `json:"role_arn"`
	ExternalID      string `json:"external_id"`
	SessionName     string `json:"role_session_name"`
}

func (s Settings) String() string   { return s.Catalog + " " + s.DestinationID }
func (s Settings) GoString() string { return s.String() }

// loadSettings asks the control plane where a connection writes to. Without a control plane, the environment
// describes one Nessie catalog for all connections.
func loadSettings(ctx context.Context, cfg Config, cp *controlPlane, conn string) (Settings, error) {
	s := Settings{Catalog: "nessie", Name: "nessie", URI: cfg.CatalogURI, FormatVersion: 2, MaxFormatVersion: 2, Compression: "zstd", OwnIdentity: true}
	if cp != nil {
		s = Settings{}
		if _, err := cp.do(ctx, http.MethodGet, "/lake/connections/"+conn+"/destination", nil, &s); err != nil {
			return s, fmt.Errorf("destination of connection %s: %w", conn, err)
		}
	}
	s.Warning = s.useEnvironment()
	return s, nil
}

const settingsEvery = time.Minute

// followChoices takes over, while the sink runs, what a person switches on a connection: one step, and history.
func (w *Writer) followChoices(ctx context.Context) {
	if w.cp == nil {
		return
	}
	for t := time.NewTicker(settingsEvery); ; {
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
			if s, err := loadSettings(ctx, w.cfg, w.cp, w.conn); err != nil {
				log.Printf("conn %s: settings not read again, the present ones stay: %v", w.conn, err)
			} else {
				w.choose(s)
			}
		}
	}
}

func (w *Writer) choose(s Settings) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if s.OneStep != w.settings.OneStep {
		w.noOneStep = false
	}
	w.settings.OneStep, w.settings.History = s.OneStep, s.History
}

// HasKeys: the destination has storage keys or a role of its own. Without them the catalog hands out keys or signs requests.
func (s Settings) HasKeys() bool {
	return s.AWS.AccessKeyID != "" || s.AWS.RoleARN != "" || s.Properties[iceio.S3AccessKeyID] != ""
}

// onlyVectors: Unity Catalog refuses equality deletes, so rows can only be changed with deletion vectors, in v3 tables.
// It also refuses bucket partitions, compression settings and columns of type time.
func (s Settings) onlyVectors() bool { return s.Catalog == "unity" }

// newTableVersion is the format for tables the sink creates.
func (s Settings) newTableVersion() int {
	return min(max(s.FormatVersion, 2), cmp.Or(s.MaxFormatVersion, 2)) // v1 has no row deletes
}
