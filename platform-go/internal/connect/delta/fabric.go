package delta

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"gocloud.dev/blob"
	"gocloud.dev/blob/azureblob"

	"dcraft/platform/internal/connect"
)

// Microsoft Fabric: Delta tables in a lakehouse. OneLake speaks the API of Azure Blob Storage, with the workspace as
// the container: https://learn.microsoft.com/fabric/onelake/onelake-access-api. Fabric finds new tables by itself.

func init() { connect.RegisterDestination("fabric", openFabric) }

var (
	azureRegion = regexp.MustCompile(`^[a-z]{4,30}\d?$`)
	guid        = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
	workspaces  = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N} _.()-]{0,255}$`)
	lakehouses  = regexp.MustCompile(`^\p{L}[\p{L}\p{N}_]{0,122}$`)
	fabricNames = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
)

func openFabric(_ context.Context, s connect.Settings) (connect.Destination, error) {
	if err := s.Need("workspace", "lakehouse"); err != nil {
		return nil, err
	}
	host := "onelake.blob.fabric.microsoft.com"
	if region := s.Str("region"); region != "" { // then the data does not pass through another region
		if !azureRegion.MatchString(region) {
			return nil, connect.Fatal(errors.New("the region must look like westeurope"))
		}
		host = region + "-" + host
	}
	who, err := entra(s)
	if err != nil {
		return nil, err
	}
	guarded, _ := connect.HTTP(0)
	return oneLake("https://"+host, s, who, guarded)
}

func oneLake(base string, s connect.Settings, who azcore.TokenCredential, by policy.Transporter) (*fabric, error) {
	workspace, item := s.Str("workspace"), s.Str("lakehouse")
	switch ids := guid.MatchString(workspace); {
	case ids != guid.MatchString(item):
		return nil, connect.Fatal(errors.New("give both the workspace and the lakehouse by name, or both by ID"))
	case ids:
	case !workspaces.MatchString(workspace) || !lakehouses.MatchString(strings.TrimSuffix(item, ".Lakehouse")):
		return nil, connect.Fatal(errors.New("the name of the workspace or the lakehouse has characters that cannot be used here; give the IDs of both"))
	default:
		item = strings.TrimSuffix(item, ".Lakehouse") + ".Lakehouse"
	}
	client, err := container.NewClient(base+"/"+url.PathEscape(workspace), who, &container.ClientOptions{ClientOptions: azcore.ClientOptions{Transport: by}})
	if err != nil {
		return nil, connect.Fatal(errors.New("the settings of the workspace cannot be used"))
	}
	in := func(folder string) func() (*blob.Bucket, error) {
		return func() (*blob.Bucket, error) {
			b, err := azureblob.OpenBucket(context.Background(), client, nil)
			if err != nil {
				return nil, err
			}
			return blob.PrefixedBucket(b, item+"/"+folder+"/"), nil
		}
	}
	d, err := start(in("Tables"), strings.Join([]string{"fabric", base, workspace, item}, "\x00"), s.Int("keep_days", 7), s.Int("seconds_between_versions", 2))
	if err != nil {
		return nil, err
	}
	d.trial = in("Files") // Fabric looks at everything in Tables
	return &fabric{d}, nil
}

// fabric is the Delta writer with the rules of Fabric.
type fabric struct{ *destination }

// zoned makes times without a zone to times in UTC. The SQL endpoint of Fabric and Power BI leave columns of the
// type timestamp_ntz out: https://learn.microsoft.com/fabric/data-warehouse/data-types
func zoned(t *connect.Target) *connect.Target {
	out := *t
	out.Columns = make([]connect.Column, len(t.Columns))
	for i, c := range t.Columns {
		if c.Type == connect.Timestamp {
			c.Type = connect.Timestamptz
		}
		out.Columns[i] = c
	}
	return &out
}

func (f *fabric) Prepare(ctx context.Context, t *connect.Target) error {
	for _, name := range []string{t.Schema, t.Name} {
		if !fabricNames.MatchString(name) {
			return connect.Fatal(fmt.Errorf("the name %s cannot be used in Microsoft Fabric: schemas and tables may only have letters, digits and _", name))
		}
	}
	return f.destination.Prepare(ctx, zoned(t))
}

func (f *fabric) Apply(ctx context.Context, t *connect.Target, rows []connect.Row) error {
	return f.destination.Apply(ctx, zoned(t), rows)
}

var (
	_ connect.Eraser      = (*fabric)(nil)
	_ connect.Lister      = (*fabric)(nil)
	_ connect.Reloader    = (*fabric)(nil)
	_ connect.ArrowReader = (*fabric)(nil)
)
