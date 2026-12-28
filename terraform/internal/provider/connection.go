package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"dcraft/platform/internal/setup"
)

type connection struct {
	ID          types.String  `tfsdk:"id"`
	Name        types.String  `tfsdk:"name"`
	Source      types.String  `tfsdk:"source"`
	Destination types.String  `tfsdk:"destination"`
	State       types.String  `tfsdk:"state"`
	Mode        *mode         `tfsdk:"mode"`
	Resources   types.Dynamic `tfsdk:"resources"`
	Tables      []table       `tfsdk:"tables"`
}

type mode struct {
	Copy             types.String `tfsdk:"copy"`
	RepeatMinutes    types.Int64  `tfsdk:"repeat_minutes"`
	OnBreakingChange types.String `tfsdk:"on_breaking_change"`
}

type table struct {
	Schema   types.String            `tfsdk:"schema"`
	Table    types.String            `tfsdk:"table"`
	ToSchema types.String            `tfsdk:"to_schema"`
	ToTable  types.String            `tfsdk:"to_table"`
	Keys     []types.String          `tfsdk:"keys"`
	Cursor   types.String            `tfsdk:"cursor"`
	Columns  []types.String          `tfsdk:"columns"`
	Rename   map[string]types.String `tfsdk:"rename"`
	Steps    types.String            `tfsdk:"steps"`
	Off      types.Bool              `tfsdk:"off"`
}

type connectionResource struct {
	object[connection, setup.Connection]
}

func newConnection() resource.Resource {
	optional := func(text string) schema.StringAttribute {
		return schema.StringAttribute{Optional: true, Description: text}
	}
	r := &connectionResource{}
	r.object = object[connection, setup.Connection]{name: "connection", kind: setup.KindConnection, in: connectionIn, out: connectionOut,
		schema: schema.Schema{
			Description: "A connection copies tables of a source to a destination.",
			Attributes: map[string]schema.Attribute{
				"id":          identity,
				"name":        schema.StringAttribute{Required: true, PlanModifiers: replace()},
				"source":      schema.StringAttribute{Required: true, PlanModifiers: replace(), Description: "Name of the source: dcraft_source.shop.name"},
				"destination": schema.StringAttribute{Required: true, PlanModifiers: replace(), Description: "Name of the destination: dcraft_destination.lake.name"},
				"state":       optional("running, paused or draft. Left out: a new one stays a draft, and nobody is started or stopped."),
				"mode": schema.SingleNestedAttribute{Optional: true, Attributes: map[string]schema.Attribute{
					"copy":               optional("follow, once or changes."),
					"repeat_minutes":     schema.Int64Attribute{Optional: true},
					"on_breaking_change": optional("continue or hold."),
				}},
				"resources": schema.DynamicAttribute{Optional: true, Description: "Limits of its workers, as an object."},
				"tables": schema.ListNestedAttribute{Optional: true, Description: "The tables to copy. A table that is taken out of the list is no longer copied. Without the list the tables are left alone.",
					NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
						"schema":    optional("Schema at the source."),
						"table":     schema.StringAttribute{Required: true},
						"to_schema": optional("Schema at the destination."),
						"to_table":  optional("Table at the destination."),
						"keys":      schema.ListAttribute{Optional: true, ElementType: types.StringType},
						"cursor":    optional("Column that grows with every change, for sources without a change log."),
						"columns":   schema.ListAttribute{Optional: true, ElementType: types.StringType, Description: "Left out: all columns."},
						"rename":    schema.MapAttribute{Optional: true, ElementType: types.StringType, Description: "New names of columns, by their old names."},
						"steps":     optional("Transform steps: jsonencode({...}), as `dcraft export` writes them."),
						"off":       schema.BoolAttribute{Optional: true},
					}}},
			},
		},
	}
	return r
}

func texts(in []types.String) (out []string) {
	for _, one := range in {
		out = append(out, one.ValueString())
	}
	return out
}

func listOf(in []string) (out []types.String) {
	for _, one := range in {
		out = append(out, types.StringValue(one))
	}
	return out
}

func connectionIn(_ context.Context, m *connection) (setup.Connection, error) {
	c := setup.Connection{Name: m.Name.ValueString(), Source: m.Source.ValueString(), Destination: m.Destination.ValueString(), State: m.State.ValueString()}
	var err error
	if c.Resources, err = settingsOf("resources", m.Resources); err != nil {
		return c, err
	}
	if m.Mode != nil {
		c.Mode = &setup.Mode{Copy: m.Mode.Copy.ValueString(), RepeatMinutes: int(m.Mode.RepeatMinutes.ValueInt64()), OnBreakingChange: m.Mode.OnBreakingChange.ValueString()}
	}
	if m.Tables != nil {
		c.Tables = []setup.Table{}
	}
	for _, t := range m.Tables {
		one := setup.Table{Schema: t.Schema.ValueString(), Table: t.Table.ValueString(), ToSchema: t.ToSchema.ValueString(), ToTable: t.ToTable.ValueString(),
			Keys: texts(t.Keys), Cursor: t.Cursor.ValueString(), Columns: texts(t.Columns), Off: t.Off.ValueBool()}
		for old, name := range t.Rename {
			if one.Rename == nil {
				one.Rename = map[string]string{}
			}
			one.Rename[old] = name.ValueString()
		}
		if s := t.Steps.ValueString(); s != "" {
			if err := json.Unmarshal([]byte(s), &one.Steps); err != nil {
				return c, fmt.Errorf("the steps of the table %s are no JSON object. Write steps = jsonencode({...})", one.Source())
			}
		}
		c.Tables = append(c.Tables, one)
	}
	return c, nil
}

func connectionOut(c setup.Connection, m *connection) error {
	before := m.Tables
	m.Name, m.Source, m.Destination, m.State = types.StringValue(c.Name), types.StringValue(c.Source), types.StringValue(c.Destination), text(c.State)
	m.Resources, m.Mode, m.Tables = dynamic(c.Resources), nil, nil
	if c.Mode != nil {
		m.Mode = &mode{text(c.Mode.Copy), whole(c.Mode.RepeatMinutes), text(c.Mode.OnBreakingChange)}
	}
	if c.Tables != nil || before != nil {
		m.Tables = []table{}
	}
	for _, t := range c.Tables {
		one := table{Schema: text(t.Schema), Table: types.StringValue(t.Table), ToSchema: text(t.ToSchema), ToTable: text(t.ToTable), Keys: listOf(t.Keys),
			Cursor: text(t.Cursor), Columns: listOf(t.Columns), Off: yes(t.Off)}
		for old, name := range t.Rename {
			if one.Rename == nil {
				one.Rename = map[string]types.String{}
			}
			one.Rename[old] = types.StringValue(name)
		}
		if len(t.Steps) > 0 {
			raw, err := json.Marshal(t.Steps)
			if err != nil {
				return errors.New("the steps cannot be written as JSON")
			}
			one.Steps = types.StringValue(string(raw))
		}
		m.Tables = append(m.Tables, one)
	}
	return nil
}

func (r *connectionResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	oneOf(ctx, req, resp, path.Root("state"), setup.Running, setup.Paused, setup.Draft)
	oneOf(ctx, req, resp, path.Root("mode").AtName("copy"), "follow", "once", "changes")
	oneOf(ctx, req, resp, path.Root("mode").AtName("on_breaking_change"), "continue", "hold")
}

func oneOf(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse, at path.Path, allowed ...string) {
	var got types.String
	if d := req.Config.GetAttribute(ctx, at, &got); d.HasError() || got.IsNull() || got.IsUnknown() {
		return
	}
	for _, a := range allowed {
		if got.ValueString() == a {
			return
		}
	}
	resp.Diagnostics.AddAttributeError(at, "This value does not exist", fmt.Sprintf("It must be one of: %v", allowed))
}
