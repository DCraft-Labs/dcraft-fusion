package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"dcraft/platform/internal/setup"
)

const stays = " DCraft cannot delete one: after terraform destroy it stays as it is."

type module struct {
	ID      types.String  `tfsdk:"id"`
	Module  types.String  `tfsdk:"module"`
	Enabled types.Bool    `tfsdk:"enabled"`
	Options types.Dynamic `tfsdk:"options"`
}

func newModule() resource.Resource {
	return &object[module, setup.Module]{name: "module", kind: setup.KindModule,
		schema: schema.Schema{Description: "Switches a module, such as privacy, cost or lakehouse, on or off." + stays, Attributes: map[string]schema.Attribute{
			"id":      identity,
			"module":  schema.StringAttribute{Required: true, PlanModifiers: replace()},
			"enabled": schema.BoolAttribute{Required: true},
			"options": schema.DynamicAttribute{Optional: true, Description: "Options as an object. What is left out stays."},
		}},
		in: func(_ context.Context, m *module) (setup.Module, error) {
			o, err := settingsOf("options", m.Options)
			return setup.Module{Module: m.Module.ValueString(), Enabled: m.Enabled.ValueBool(), Options: o}, err
		},
		out: func(o setup.Module, m *module) error {
			m.Module, m.Enabled, m.Options = types.StringValue(o.Module), types.BoolValue(o.Enabled), dynamic(o.Options)
			return nil
		},
	}
}

type policy struct {
	ID     types.String  `tfsdk:"id"`
	Module types.String  `tfsdk:"module"`
	Name   types.String  `tfsdk:"name"`
	Mode   types.String  `tfsdk:"mode"`
	Scope  types.Dynamic `tfsdk:"scope"`
	Rule   types.Dynamic `tfsdk:"rule"`
}

func newPolicy() resource.Resource {
	return &object[policy, setup.Policy]{name: "policy", kind: setup.KindPolicy,
		schema: schema.Schema{Description: "A policy of a module.", Attributes: map[string]schema.Attribute{
			"id":     identity,
			"module": schema.StringAttribute{Required: true, PlanModifiers: replace()},
			"name":   schema.StringAttribute{Required: true, PlanModifiers: replace()},
			"mode":   schema.StringAttribute{Required: true, Description: "What the policy does, such as warn or enforce. The page of the module shows the choices."},
			"scope":  schema.DynamicAttribute{Optional: true, Description: "Where it applies, as an object. Left out: everywhere."},
			"rule":   schema.DynamicAttribute{Required: true, Description: "The rule as an object, as `dcraft export` writes it."},
		}},
		in: func(_ context.Context, m *policy) (setup.Policy, error) {
			p := setup.Policy{Module: m.Module.ValueString(), Name: m.Name.ValueString(), Mode: m.Mode.ValueString()}
			var err error
			if p.Scope, err = settingsOf("scope", m.Scope); err == nil {
				p.Rule, err = settingsOf("rule", m.Rule)
			}
			return p, err
		},
		out: func(p setup.Policy, m *policy) error {
			m.Module, m.Name, m.Mode = types.StringValue(p.Module), types.StringValue(p.Name), types.StringValue(p.Mode)
			if m.Scope = dynamic(p.Scope); len(p.Scope) == 0 {
				m.Scope = types.DynamicNull()
			}
			m.Rule = dynamic(p.Rule)
			return nil
		},
	}
}

type tableRule struct {
	ID            types.String  `tfsdk:"id"`
	Table         types.String  `tfsdk:"table"`
	Connection    types.String  `tfsdk:"connection_name"`
	Destination   types.String  `tfsdk:"destination"`
	PersonKey     types.String  `tfsdk:"person_key"`
	Region        types.String  `tfsdk:"region"`
	RetentionDays types.Int64   `tfsdk:"retention_days"`
	Upkeep        types.Dynamic `tfsdk:"upkeep"`
}

func newTableRule() resource.Resource {
	return &object[tableRule, setup.TableRule]{name: "table_rule", kind: setup.KindRule,
		schema: schema.Schema{Description: "What applies to one table: whose data it holds, where it may be, how long it is kept, and its upkeep." + stays,
			Attributes: map[string]schema.Attribute{
				"id":              identity,
				"table":           schema.StringAttribute{Required: true, PlanModifiers: replace(), Description: "The table at the destination: schema.table"},
				"connection_name": schema.StringAttribute{Optional: true, Description: "Name of the connection that fills it."},
				"destination":     schema.StringAttribute{Optional: true},
				"person_key":      schema.StringAttribute{Optional: true, Description: "Column that says whose row it is."},
				"region":          schema.StringAttribute{Optional: true},
				"retention_days":  schema.Int64Attribute{Optional: true, Description: "Rows that are older are deleted."},
				"upkeep":          schema.DynamicAttribute{Optional: true, Description: "Settings of the upkeep as an object. What is left out stays."},
			}},
		in: func(_ context.Context, m *tableRule) (setup.TableRule, error) {
			u, err := settingsOf("upkeep", m.Upkeep)
			return setup.TableRule{Table: m.Table.ValueString(), Connection: m.Connection.ValueString(), Destination: m.Destination.ValueString(),
				PersonKey: m.PersonKey.ValueString(), Region: m.Region.ValueString(), RetentionDays: int(m.RetentionDays.ValueInt64()), Upkeep: u}, err
		},
		out: func(r setup.TableRule, m *tableRule) error {
			m.Table, m.Connection, m.Destination, m.PersonKey = types.StringValue(r.Table), text(r.Connection), text(r.Destination), text(r.PersonKey)
			m.Region, m.RetentionDays, m.Upkeep = text(r.Region), whole(r.RetentionDays), dynamic(r.Upkeep)
			return nil
		},
	}
}

type columnTag struct {
	ID     types.String `tfsdk:"id"`
	Table  types.String `tfsdk:"table"`
	Column types.String `tfsdk:"column"`
	Tag    types.String `tfsdk:"tag"`
	Kind   types.String `tfsdk:"kind"`
}

func newColumnTag() resource.Resource {
	return &object[columnTag, setup.Tag]{name: "column_tag", kind: setup.KindTag,
		schema: schema.Schema{Description: "Says what a column holds, such as personal data." + stays, Attributes: map[string]schema.Attribute{
			"id":     identity,
			"table":  schema.StringAttribute{Required: true, PlanModifiers: replace(), Description: "schema.table"},
			"column": schema.StringAttribute{Required: true, PlanModifiers: replace()},
			"tag":    schema.StringAttribute{Required: true, Description: "personal or none."},
			"kind":   schema.StringAttribute{Optional: true, Description: "Such as email or phone."},
		}},
		in: func(_ context.Context, m *columnTag) (setup.Tag, error) {
			return setup.Tag{Table: m.Table.ValueString(), Column: m.Column.ValueString(), Tag: m.Tag.ValueString(), Kind: m.Kind.ValueString()}, nil
		},
		out: func(t setup.Tag, m *columnTag) error {
			m.Table, m.Column, m.Tag, m.Kind = types.StringValue(t.Table), types.StringValue(t.Column), types.StringValue(t.Tag), text(t.Kind)
			return nil
		},
	}
}

type comparison struct {
	ID         types.String  `tfsdk:"id"`
	Connection types.String  `tfsdk:"connection_name"`
	Table      types.String  `tfsdk:"table"`
	EveryHours types.Int64   `tfsdk:"every_hours"`
	Repair     types.Bool    `tfsdk:"repair"`
	Recent     types.Dynamic `tfsdk:"recent"`
	Other      types.Dynamic `tfsdk:"other"`
	Off        types.Bool    `tfsdk:"off"`
}

func newComparison() resource.Resource {
	return &object[comparison, setup.Comparison]{name: "comparison", kind: setup.KindComparison,
		schema: schema.Schema{Description: "Compares a copied table with its source again and again. Needs the module privacy.", Attributes: map[string]schema.Attribute{
			"id":              identity,
			"connection_name": schema.StringAttribute{Required: true, PlanModifiers: replace()},
			"table":           schema.StringAttribute{Required: true, PlanModifiers: replace(), Description: "The table at the destination: schema.table"},
			"every_hours":     schema.Int64Attribute{Required: true},
			"repair":          schema.BoolAttribute{Optional: true, Description: "Repairs rows that are different."},
			"recent": schema.DynamicAttribute{Optional: true, PlanModifiers: replaceDynamic(),
				Description: "Compares only rows that changed lately, as an object."},
			"other": schema.DynamicAttribute{Optional: true, PlanModifiers: replaceDynamic(),
				Description: "Compares with a table of another destination: { destination = NAME, table = \"schema.table\" }"},
			"off": schema.BoolAttribute{Optional: true},
		}},
		in: func(_ context.Context, m *comparison) (setup.Comparison, error) {
			c := setup.Comparison{Connection: m.Connection.ValueString(), Table: m.Table.ValueString(), EveryHours: int(m.EveryHours.ValueInt64()),
				Repair: m.Repair.ValueBool(), Off: m.Off.ValueBool()}
			var err error
			if c.Recent, err = settingsOf("recent", m.Recent); err == nil {
				c.Other, err = settingsOf("other", m.Other)
			}
			return c, err
		},
		out: func(c setup.Comparison, m *comparison) error {
			m.Connection, m.Table, m.EveryHours = types.StringValue(c.Connection), types.StringValue(c.Table), types.Int64Value(int64(c.EveryHours))
			m.Repair, m.Off, m.Recent, m.Other = yes(c.Repair), yes(c.Off), dynamic(c.Recent), dynamic(c.Other)
			return nil
		},
	}
}
