package lake

import (
	"context"
	"fmt"
	"net/http"

	"dcraft/platform/internal/cp"
	iceio "github.com/apache/iceberg-go/io"
)

// Settings say how to open one destination's catalog. They hold secrets: never log them.
// The control plane builds them in app/services/platform/upkeep_destinations.py.
type Settings struct {
	DestinationID    string            `json:"destination_id"`
	BankID           *string           `json:"bank_id"`
	Catalog          string            `json:"catalog"` // see OpenCatalog
	Name             string            `json:"name"`
	URI              string            `json:"uri"`
	Warehouse        string            `json:"warehouse"`
	AWS              AWS               `json:"aws"`
	Properties       map[string]string `json:"properties"` // iceberg-go catalog and storage properties
	FormatVersion    int               `json:"format_version"`
	MaxFormatVersion int               `json:"max_format_version"`
	OwnStorage       bool              `json:"own_storage"` // storage access never comes from the environment
	Encryption       Encryption        `json:"encryption"`
	OwnIdentity      bool              `json:"own_identity"` // the operator lets destinations without keys use the pod\'s own identity
	Warning          string            `json:"-"`            // what a person should know about the storage keys
	installation     bool              // the catalog is this installation\'s own, and so are the storage keys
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

// CleansItself: the catalog merges files, expires snapshots and removes unused files on its own, and
// does not let us do it (Amazon S3 Tables, Unity Catalog).
func (s Settings) CleansItself() bool { return s.Catalog == "s3tables" || s.Catalog == "unity" }

// HasKeys: the destination has storage keys or a role of its own. Without them the catalog hands out keys or signs requests.
func (s Settings) HasKeys() bool {
	return s.AWS.AccessKeyID != "" || s.AWS.RoleARN != "" || s.Properties[iceio.S3AccessKeyID] != ""
}

// String keeps the secrets out of logs and error messages.
func (s Settings) String() string { return s.Catalog + " " + s.DestinationID }

// GoString does the same for %#v.
func (s Settings) GoString() string { return s.String() }

func fetchSettings(ctx context.Context, c *cp.Client, destinationID string) (Settings, int, error) {
	var s Settings
	code, err := c.Do(ctx, http.MethodGet, "/lake/destinations/"+destinationID, nil, nil, &s)
	if err != nil {
		return s, code, fmt.Errorf("settings of destination %s: %w", destinationID, err)
	}
	s.Warning = s.useEnvironment()
	return s, code, nil
}
