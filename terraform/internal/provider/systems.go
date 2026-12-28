package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"dcraft/platform/internal/setup"
)

type system struct {
	ID             types.String  `tfsdk:"id"`
	Name           types.String  `tfsdk:"name"`
	Type           types.String  `tfsdk:"type"`
	Settings       types.Dynamic `tfsdk:"settings"`
	Secrets        types.Map     `tfsdk:"secrets"`
	SecretsVersion types.Int64   `tfsdk:"secrets_version"`
}

type systemResource struct{ object[system, setup.System] }

func newSource() resource.Resource      { return newSystem("source", setup.KindSource) }
func newDestination() resource.Resource { return newSystem("destination", setup.KindDestination) }

func newSystem(name, kind string) resource.Resource {
	r := &systemResource{}
	r.object = object[system, setup.System]{name: name, kind: kind, secrets: addSecrets,
		schema: schema.Schema{
			Description: "A " + name + ". Which types there are and what each needs shows `dcraft list types` and the page \"New " + name + "\".",
			Attributes: map[string]schema.Attribute{
				"id":   identity,
				"name": schema.StringAttribute{Required: true, PlanModifiers: replace(), Description: "The name in DCraft. Another name makes another " + name + "."},
				"type": schema.StringAttribute{Required: true, PlanModifiers: replace(), Description: "Such as postgresql, files_s3 or snowflake."},
				"settings": schema.DynamicAttribute{Optional: true, Description: "The settings as an object. What is left out stays as the installation has it. " +
					"Secrets do not belong here: they would be readable in the state."},
				"secrets": schema.MapAttribute{Optional: true, Sensitive: true, WriteOnly: true, ElementType: types.StringType,
					Description: "Passwords and keys by the name of their setting, such as password or config.api_key. They are sent and not kept in the plan or the state. Needs Terraform 1.11."},
				"secrets_version": schema.Int64Attribute{Optional: true, Description: "Terraform cannot see that a secret changed. Raise this number to send the secrets again."},
			},
		},
		in: func(_ context.Context, m *system) (setup.System, error) {
			set, err := settingsOf("settings", m.Settings)
			return setup.System{Name: m.Name.ValueString(), Type: strings.ToLower(m.Type.ValueString()), Settings: set}, err
		},
		out: func(s setup.System, m *system) error {
			m.Name = types.StringValue(s.Name)
			if !strings.EqualFold(m.Type.ValueString(), s.Type) {
				m.Type = types.StringValue(s.Type)
			}
			m.Settings, m.Secrets = dynamic(s.Settings), types.MapNull(types.StringType)
			return nil
		},
	}
	return r
}

// addSecrets puts references into the settings, so that no plan and no message can hold a value.
func addSecrets(ctx context.Context, config tfsdk.Config, one *setup.System) (map[string]string, error) {
	var given map[string]string
	if d := config.GetAttribute(ctx, path.Root("secrets"), &given); d.HasError() {
		return nil, errors.New("secrets must be a map of texts")
	}
	values := map[string]string{}
	for i, at := range names(given) {
		if given[at] == "" {
			return nil, fmt.Errorf("the secret %s is empty", at)
		}
		into := one.Settings
		if into == nil {
			into = map[string]any{}
			one.Settings = into
		}
		parts := strings.Split(at, ".")
		for _, p := range parts[:len(parts)-1] {
			if into[p] == nil {
				into[p] = map[string]any{}
			}
			inner, ok := into[p].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("the secret %s lies below a setting that is no object", at)
			}
			into = inner
		}
		last := parts[len(parts)-1]
		if into[last] != nil {
			return nil, fmt.Errorf("%s is in the settings and in the secrets", at)
		}
		name := fmt.Sprintf("SECRET_%d", i)
		into[last], values[name] = "${"+name+"}", given[at]
	}
	return values, nil
}

// ValidateConfig finds secrets by the names of their settings, before they get into a state.
func (r *systemResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var kind types.String
	var given types.Dynamic
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("type"), &kind)...)
	if resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("settings"), &given)...); !resp.Diagnostics.HasError() {
		r.check(nil, kind, given, func(text string) {
			resp.Diagnostics.AddAttributeError(path.Root("settings"), "The settings cannot be used", text)
		})
	}
}

// ModifyPlan knows from the installation which settings are secret, also when their names do not tell.
func (r *systemResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || r.at == nil || r.at.later {
		return
	}
	var name, kind types.String
	var given types.Dynamic
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("name"), &name)...)
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("type"), &kind)...)
	if resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("settings"), &given)...); resp.Diagnostics.HasError() {
		return
	}
	err := r.at.with(ctx, r.kind, name.ValueString(), func(a *setup.Applier) error {
		r.check(a.Now, kind, given, func(text string) {
			resp.Diagnostics.AddAttributeError(path.Root("settings"), "The settings cannot be used", text)
		})
		return nil
	})
	if err != nil {
		r.failed(&resp.Diagnostics, "planned", err)
	}
}

func (r *systemResource) check(now *setup.State, kind types.String, given types.Dynamic, fail func(string)) {
	set := known(given)
	m, ok := set.(map[string]any)
	if set != nil && !ok {
		fail("settings must be an object: { name = value }")
		return
	}
	if at := now.SecretAt(r.kind, strings.ToLower(kind.ValueString()), m); at != "" {
		fail(fmt.Sprintf("%s is a secret. Everybody who can read the state could read it there. Write it under secrets: secrets = { %q = var.NAME }", at, at))
	} else if at := variable(m, ""); at != "" {
		fail(at + " refers to a variable in the way of the dcraft tool. Write it under secrets instead")
	}
}
