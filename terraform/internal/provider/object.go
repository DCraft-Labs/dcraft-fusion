package provider

import (
	"context"
	"fmt"
	"reflect"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/dynamicplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"

	"dcraft/platform/internal/setup"
)

// object is a resource. M is what Terraform keeps of it, and O what the installation knows.
type object[M, O any] struct {
	name, kind string
	schema     schema.Schema
	in         func(context.Context, *M) (O, error)
	out        func(O, *M) error
	// secrets adds what is in the configuration but never in the state. It returns the values by the
	// names that the object refers to.
	secrets func(ctx context.Context, config tfsdk.Config, one *O) (map[string]string, error)
	at      *installation
}

func keep() []planmodifier.String {
	return []planmodifier.String{stringplanmodifier.UseStateForUnknown()}
}

func replace() []planmodifier.String {
	return []planmodifier.String{stringplanmodifier.RequiresReplace()}
}

func replaceDynamic() []planmodifier.Dynamic {
	return []planmodifier.Dynamic{dynamicplanmodifier.RequiresReplace()}
}

var identity = schema.StringAttribute{Computed: true, PlanModifiers: keep(), Description: "The id in the installation, or the name when there is none."}

func (r *object[M, O]) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_" + r.name
}

func (r *object[M, O]) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = r.schema
}

func (r *object[M, O]) Configure(_ context.Context, req resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	r.at, _ = req.ProviderData.(*installation)
}

func (r *object[M, O]) failed(d *diag.Diagnostics, doing string, err error) {
	d.AddError(fmt.Sprintf("The %s could not be %s", r.kind, doing), err.Error())
}

func (r *object[M, O]) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	r.save(ctx, req.Plan, req.Config, &resp.State, &resp.Diagnostics, true)
}

func (r *object[M, O]) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	r.save(ctx, req.Plan, req.Config, &resp.State, &resp.Diagnostics, false)
}

func (r *object[M, O]) save(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, state *tfsdk.State, d *diag.Diagnostics, create bool) {
	doing := map[bool]string{true: "created", false: "changed"}[create]
	var m M
	if d.Append(plan.Get(ctx, &m)...); d.HasError() {
		return
	}
	one, err := r.in(ctx, &m)
	var values map[string]string
	if err == nil && r.secrets != nil {
		values, err = r.secrets(ctx, config, &one)
	}
	if err != nil {
		r.failed(d, doing, err)
		return
	}
	name, id := setup.Name(r.kind, one), ""
	err = r.at.with(ctx, r.kind, name, func(a *setup.Applier) error {
		was, err := a.Now.Find(r.kind, name)
		if err != nil {
			return err
		}
		if create && was != nil && setup.Deletable(r.kind) {
			return fmt.Errorf("%q is there already. Take it over with: terraform import dcraft_%s.NAME %q", name, r.name, name)
		}
		if create && was != nil && r.kind != setup.KindModule {
			d.AddWarning(fmt.Sprintf("The %s %s was there already", r.kind, name), "It follows this configuration now.")
		}
		if !create && was == nil {
			return fmt.Errorf("%q is not there any more. Run terraform plan again", name)
		}
		a.Env = func(name string) (string, bool) { v, ok := values[name]; return v, ok }
		err = a.Save(ctx, r.kind, one, true)
		if id = r.id(a.Now, name); err != nil && create && was == nil && id != name {
			// It exists, but something after that failed, such as its start. Terraform has to know it.
			d.Append(r.remember(ctx, plan, state, id)...)
		}
		r.at.changed(r.kind, name, one, err)
		return err
	})
	if err != nil {
		r.failed(d, doing, err)
		return
	}
	if id == name && r.kind == setup.KindPolicy { // the installation has to be asked for it
		err = r.at.with(ctx, r.kind, name, func(a *setup.Applier) error { id = r.id(a.Now, name); return nil })
		if err != nil {
			r.failed(d, "read", err)
		}
	}
	d.Append(r.remember(ctx, plan, state, id)...)
}

// id must stay the same for the life of a resource. A comparison gets a new one with every change.
func (r *object[M, O]) id(now *setup.State, name string) string {
	if r.kind == setup.KindComparison {
		return name
	}
	return now.ID(r.kind, name)
}

// remember stores exactly what was planned.
func (r *object[M, O]) remember(ctx context.Context, plan tfsdk.Plan, state *tfsdk.State, id string) diag.Diagnostics {
	state.Raw = plan.Raw
	return state.SetAttribute(ctx, path.Root("id"), id)
}

func (r *object[M, O]) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m M
	if resp.Diagnostics.Append(req.State.Get(ctx, &m)...); resp.Diagnostics.HasError() {
		return
	}
	one, err := r.in(ctx, &m)
	if err != nil {
		r.failed(&resp.Diagnostics, "read", err)
		return
	}
	name, gone := setup.Name(r.kind, one), false
	followed := one
	err = r.at.with(ctx, r.kind, name, func(a *setup.Applier) error {
		now, err := a.Now.Find(r.kind, name)
		if err != nil || now == nil {
			gone = err == nil
			return err
		}
		got, err := setup.Follow(any(one), now)
		if err == nil {
			followed = got.(O)
		}
		return err
	})
	switch {
	case err != nil:
		r.failed(&resp.Diagnostics, "read", err)
	case gone:
		resp.State.RemoveResource(ctx)
	case !setup.Same(one, followed):
		if err := r.out(followed, &m); err != nil {
			r.failed(&resp.Diagnostics, "read", err)
			return
		}
		resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
	}
}

func (r *object[M, O]) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m M
	if resp.Diagnostics.Append(req.State.Get(ctx, &m)...); resp.Diagnostics.HasError() {
		return
	}
	one, err := r.in(ctx, &m)
	if err != nil {
		r.failed(&resp.Diagnostics, "deleted", err)
		return
	}
	name := setup.Name(r.kind, one)
	if !setup.Deletable(r.kind) {
		resp.Diagnostics.AddWarning(fmt.Sprintf("The %s %s stays in the installation", r.kind, name),
			"DCraft can change it, but not delete it. Terraform only forgets it. Change it on the page of the installation when it should no longer apply.")
		return
	}
	err = r.at.with(ctx, r.kind, name, func(a *setup.Applier) error {
		err := a.Remove(ctx, r.kind, name)
		r.at.changed(r.kind, name, nil, err)
		return err
	})
	if err != nil {
		r.failed(&resp.Diagnostics, "deleted", err)
	}
}

func (r *object[M, O]) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	var m M
	id := ""
	err := r.at.with(ctx, r.kind, req.ID, func(a *setup.Applier) error {
		now, err := a.Now.Find(r.kind, req.ID)
		if err != nil {
			return err
		}
		if now == nil {
			return fmt.Errorf("there is no %s %q. There are: %s", r.kind, req.ID, a.Now.Names(r.kind))
		}
		id = r.id(a.Now, req.ID)
		return r.out(setup.Open(now).(O), &m)
	})
	if err != nil {
		r.failed(&resp.Diagnostics, "imported", err)
		return
	}
	// The field ID of every model is called the same.
	reflect.ValueOf(&m).Elem().FieldByName("ID").Set(reflect.ValueOf(text(id)))
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}
