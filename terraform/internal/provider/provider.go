// Package provider is the Terraform provider. What it does with an installation is in
// platform-go/internal/setup, which the command-line tool uses too.
package provider

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"dcraft/platform/internal/setup"
)

type dcraft struct{ version string }

func New(version string) func() provider.Provider {
	return func() provider.Provider { return &dcraft{version} }
}

type settings struct {
	URL      types.String `tfsdk:"url"`
	User     types.String `tfsdk:"user"`
	Password types.String `tfsdk:"password"`
	Insecure types.Bool   `tfsdk:"insecure"`
}

func (p *dcraft) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName, resp.Version = "dcraft", p.version
}

func (p *dcraft) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Keeps the sources, destinations, connections and rules of a DCraft installation.",
		Attributes: map[string]schema.Attribute{
			"url":      schema.StringAttribute{Optional: true, Description: "Address of the installation, such as https://dcraft.example.com. Or set DCRAFT_URL."},
			"user":     schema.StringAttribute{Optional: true, Description: "A user of DCraft with the rights to change what is described here. Or set DCRAFT_USER."},
			"password": schema.StringAttribute{Optional: true, Sensitive: true, Description: "Better set DCRAFT_PASSWORD, so that it is in no file."},
			"insecure": schema.BoolAttribute{Optional: true, Description: "Allows an address without encryption (http). Others on the way can then read the password."},
		},
	}
}

func (p *dcraft) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var set settings
	if resp.Diagnostics.Append(req.Config.Get(ctx, &set)...); resp.Diagnostics.HasError() {
		return
	}
	at := &installation{}
	if set.URL.IsUnknown() || set.User.IsUnknown() || set.Password.IsUnknown() {
		at.later = true // comes from something that is not there yet
	} else {
		pick := func(v types.String, env string) string {
			if v.ValueString() != "" {
				return v.ValueString()
			}
			return os.Getenv(env)
		}
		url := pick(set.URL, "DCRAFT_URL")
		at.user, at.password = pick(set.User, "DCRAFT_USER"), pick(set.Password, "DCRAFT_PASSWORD")
		if url == "" {
			resp.Diagnostics.AddAttributeError(path.Root("url"), "The address is missing", "Enter url, or set DCRAFT_URL.")
			return
		}
		var err error
		if at.url, err = setup.Address(url, set.Insecure.ValueBool()); err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("url"), "The address cannot be used", err.Error())
			return
		}
		if at.user == "" || at.password == "" {
			resp.Diagnostics.AddError("The sign-in is missing", "Enter user and password, or set DCRAFT_USER and DCRAFT_PASSWORD.")
			return
		}
	}
	resp.ResourceData = at
}

func (p *dcraft) DataSources(context.Context) []func() datasource.DataSource { return nil }

func (p *dcraft) Resources(context.Context) []func() resource.Resource {
	return []func() resource.Resource{newSource, newDestination, newConnection, newModule, newPolicy, newTableRule, newColumnTag, newComparison}
}

// installation is one DCraft for a run of Terraform. Terraform asks for many resources at the same
// time; they wait for each other, because each change is compared with everything that is there.
type installation struct {
	url, user, password string
	later               bool

	mu     sync.Mutex
	client *setup.Client
	now    *setup.State
	read   time.Time
	old    map[string]bool // objects that were changed since
}

const fresh = time.Minute

func (i *installation) with(ctx context.Context, kind, name string, do func(*setup.Applier) error) error {
	if i == nil {
		return errors.New("the provider is not set up")
	}
	if i.later {
		return errors.New("the address or the sign-in of the provider is not known yet")
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.client == nil {
		c, err := setup.Login(ctx, i.url, i.user, i.password)
		if err != nil {
			return err
		}
		i.client = c
	}
	if i.now == nil || time.Since(i.read) > fresh || i.old[kind+"/"+name] {
		now, err := setup.Read(ctx, i.client)
		if err != nil {
			return err
		}
		i.now, i.read, i.old = now, time.Now(), map[string]bool{}
	}
	return do(&setup.Applier{C: i.client, Now: i.now, Env: func(string) (string, bool) { return "", false }})
}

// changed is called inside with, after a change. Nobody knows what a failed one has left behind.
func (i *installation) changed(kind, name string, one any, err error) {
	if err != nil {
		i.now = nil
		return
	}
	if i.old[kind+"/"+name] = true; one != nil {
		i.now.Note(kind, one)
	}
}
