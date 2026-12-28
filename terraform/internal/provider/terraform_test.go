package provider

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// terraform does what the program terraform does with a provider, over the same protocol, and checks
// what that program checks. Terraform itself is not needed.
type terraform struct {
	t       *testing.T
	server  tfprotov6.ProviderServer
	schemas map[string]*tfprotov6.Schema
	state   map[string]*held
}

type held struct {
	typeName string
	value    tftypes.Value
	private  []byte
}

type m = map[string]any

func start(t *testing.T, config m) *terraform {
	t.Helper()
	server, err := providerserver.NewProtocol6WithError(New("test")())()
	if err != nil {
		t.Fatal(err)
	}
	tf := &terraform{t: t, server: server, state: map[string]*held{}}
	ctx := context.Background()
	got, err := server.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if bad := errorsIn(got.Diagnostics); bad != "" {
		t.Fatal(bad)
	}
	tf.schemas = got.ResourceSchemas
	kind := got.Provider.ValueType()
	res, err := server.ConfigureProvider(ctx, &tfprotov6.ConfigureProviderRequest{Config: pack(t, kind, tf.make(config, kind))})
	if err != nil {
		t.Fatal(err)
	}
	if bad := errorsIn(res.Diagnostics); bad != "" {
		t.Fatal(bad)
	}
	return tf
}

func errorsIn(list []*tfprotov6.Diagnostic) string {
	var out []string
	for _, d := range list {
		if d.Severity == tfprotov6.DiagnosticSeverityError {
			out = append(out, d.Summary+": "+d.Detail)
		}
	}
	return strings.Join(out, "\n")
}

func pack(t *testing.T, kind tftypes.Type, v tftypes.Value) *tfprotov6.DynamicValue {
	t.Helper()
	out, err := tfprotov6.NewDynamicValue(kind, v)
	if err != nil {
		t.Fatal(err)
	}
	return &out
}

func open(t *testing.T, kind tftypes.Type, v *tfprotov6.DynamicValue) tftypes.Value {
	t.Helper()
	out, err := v.Unmarshal(kind)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// make writes a value as a configuration would.
func (tf *terraform) make(v any, kind tftypes.Type) tftypes.Value {
	tf.t.Helper()
	if kind.Is(tftypes.DynamicPseudoType) {
		if v == nil {
			return tftypes.NewValue(kind, nil)
		}
		return tf.make(v, typeOf(v))
	}
	if v == nil {
		return tftypes.NewValue(kind, nil)
	}
	switch k := kind.(type) {
	case tftypes.Object:
		in, out := v.(m), map[string]tftypes.Value{}
		for name, one := range k.AttributeTypes {
			out[name] = tf.make(in[name], one)
		}
		for name := range in {
			if k.AttributeTypes[name] == nil {
				tf.t.Fatalf("there is no attribute %s", name)
			}
		}
		return tftypes.NewValue(kind, out)
	case tftypes.Map:
		out := map[string]tftypes.Value{}
		for name, one := range v.(m) {
			out[name] = tf.make(one, k.ElementType)
		}
		return tftypes.NewValue(kind, out)
	case tftypes.List:
		out := []tftypes.Value{}
		for _, one := range v.([]any) {
			out = append(out, tf.make(one, k.ElementType))
		}
		return tftypes.NewValue(kind, out)
	case tftypes.Tuple:
		out := []tftypes.Value{}
		for i, one := range v.([]any) {
			out = append(out, tf.make(one, k.ElementTypes[i]))
		}
		return tftypes.NewValue(kind, out)
	}
	return tftypes.NewValue(kind, v)
}

func typeOf(v any) tftypes.Type {
	switch v := v.(type) {
	case string:
		return tftypes.String
	case bool:
		return tftypes.Bool
	case int, float64:
		return tftypes.Number
	case m:
		kinds := map[string]tftypes.Type{}
		for name, one := range v {
			kinds[name] = typeOf(one)
		}
		return tftypes.Object{AttributeTypes: kinds}
	case []any:
		var kinds []tftypes.Type
		for _, one := range v {
			kinds = append(kinds, typeOf(one))
		}
		return tftypes.Tuple{ElementTypes: kinds}
	}
	panic(fmt.Sprintf("%T", v))
}

func attributes(v tftypes.Value) map[string]tftypes.Value {
	out := map[string]tftypes.Value{}
	if v.IsNull() || !v.IsKnown() {
		return out
	}
	if err := v.As(&out); err != nil {
		panic(err)
	}
	return out
}

// plan returns the plan of one resource, or the errors. steps are the actions.
func (tf *terraform) plan(address string, config m) (planned, given tftypes.Value, private []byte, steps, failed string) {
	tf.t.Helper()
	ctx := context.Background()
	name, _, _ := strings.Cut(address, ".")
	schema := tf.schemas[name]
	kind := schema.ValueType()
	prior, had := tftypes.NewValue(kind, nil), tf.state[address]
	if had != nil {
		prior, private = had.value, had.private
	}
	proposed := tftypes.NewValue(kind, nil)
	given = proposed
	if config != nil {
		given = tf.make(config, kind)
		check, err := tf.server.ValidateResourceConfig(ctx, &tfprotov6.ValidateResourceConfigRequest{TypeName: name, Config: pack(tf.t, kind, given),
			ClientCapabilities: &tfprotov6.ValidateResourceConfigClientCapabilities{WriteOnlyAttributesAllowed: true}})
		if err != nil {
			tf.t.Fatal(err)
		}
		if bad := errorsIn(check.Diagnostics); bad != "" {
			return proposed, given, nil, "", bad
		}
		all := attributes(given)
		for _, a := range schema.Block.Attributes {
			if a.Computed && all[a.Name].IsNull() && had != nil {
				all[a.Name] = attributes(prior)[a.Name]
			}
			if a.WriteOnly { // Terraform keeps them out of plans
				all[a.Name] = tftypes.NewValue(a.ValueType(), nil)
			}
		}
		proposed = tftypes.NewValue(kind, all)
	}
	res, err := tf.server.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{TypeName: name, PriorState: pack(tf.t, kind, prior),
		ProposedNewState: pack(tf.t, kind, proposed), Config: pack(tf.t, kind, given), PriorPrivate: private})
	if err != nil {
		tf.t.Fatal(err)
	}
	if bad := errorsIn(res.Diagnostics); bad != "" {
		return proposed, given, nil, "", bad
	}
	planned = open(tf.t, kind, res.PlannedState)
	switch {
	case config == nil:
		steps = "delete"
	case had == nil:
		steps = "create"
	case len(res.RequiresReplace) > 0:
		steps = "replace"
	case planned.Equal(prior):
		steps = "nothing"
	default:
		steps = "update"
	}
	for _, a := range schema.Block.Attributes { // a provider must not plan something else than was written
		if config != nil && !a.Computed && !a.WriteOnly && !attributes(planned)[a.Name].Equal(attributes(given)[a.Name]) {
			tf.t.Fatalf("%s: the plan for %s is not what the configuration says", address, a.Name)
		}
	}
	return planned, given, res.PlannedPrivate, steps, ""
}

// apply brings one resource to its configuration and returns what was done, or the error.
func (tf *terraform) apply(address string, config m) (steps, failed string) {
	tf.t.Helper()
	planned, given, private, steps, failed := tf.plan(address, config)
	if failed != "" || steps == "nothing" {
		return steps, failed
	}
	if steps == "replace" {
		if _, bad := tf.apply(address, nil); bad != "" {
			return steps, bad
		}
		_, bad := tf.apply(address, config)
		return steps, bad
	}
	name, _, _ := strings.Cut(address, ".")
	kind := tf.schemas[name].ValueType()
	prior := tftypes.NewValue(kind, nil)
	if had := tf.state[address]; had != nil {
		prior = had.value
	}
	res, err := tf.server.ApplyResourceChange(context.Background(), &tfprotov6.ApplyResourceChangeRequest{TypeName: name, PriorState: pack(tf.t, kind, prior),
		PlannedState: pack(tf.t, kind, planned), Config: pack(tf.t, kind, given), PlannedPrivate: private})
	if err != nil {
		tf.t.Fatal(err)
	}
	state := open(tf.t, kind, res.NewState)
	if state.IsNull() {
		delete(tf.state, address)
	} else {
		tf.state[address] = &held{name, state, res.Private}
	}
	if bad := errorsIn(res.Diagnostics); bad != "" {
		return steps, bad
	}
	if config == nil {
		if !state.IsNull() {
			tf.t.Fatalf("%s is still in the state", address)
		}
		return steps, ""
	}
	after := attributes(state)
	for attribute, want := range attributes(planned) {
		if want.IsFullyKnown() && !after[attribute].Equal(want) {
			tf.t.Fatalf("%s: %s is not what was planned", address, attribute)
		}
		if !after[attribute].IsFullyKnown() {
			tf.t.Fatalf("%s: %s is still unknown", address, attribute)
		}
	}
	return steps, ""
}

// ok applies and then checks that reading and planning again finds nothing to do.
func (tf *terraform) ok(address string, config m, want string) {
	tf.t.Helper()
	steps, failed := tf.apply(address, config)
	if failed != "" || steps != want {
		tf.t.Fatalf("%s: %s, want %s. %s", address, steps, want, failed)
	}
	if config != nil {
		tf.refresh(address)
		if again := tf.next(address, config); again != "nothing" {
			tf.t.Fatalf("%s: after %s the next plan says %s:\n%s", address, steps, again, tf.state[address].value)
		}
	}
}

func (tf *terraform) next(address string, config m) string {
	tf.t.Helper()
	_, _, _, steps, failed := tf.plan(address, config)
	if failed != "" {
		tf.t.Fatal(failed)
	}
	return steps
}

func (tf *terraform) refresh(address string) {
	tf.t.Helper()
	had := tf.state[address]
	kind := tf.schemas[had.typeName].ValueType()
	res, err := tf.server.ReadResource(context.Background(), &tfprotov6.ReadResourceRequest{TypeName: had.typeName, CurrentState: pack(tf.t, kind, had.value), Private: had.private})
	if err != nil {
		tf.t.Fatal(err)
	}
	if bad := errorsIn(res.Diagnostics); bad != "" {
		tf.t.Fatal(bad)
	}
	if had.value = open(tf.t, kind, res.NewState); had.value.IsNull() {
		delete(tf.state, address)
	}
}

func (tf *terraform) load(address, id string) string {
	tf.t.Helper()
	name, _, _ := strings.Cut(address, ".")
	res, err := tf.server.ImportResourceState(context.Background(), &tfprotov6.ImportResourceStateRequest{TypeName: name, ID: id})
	if err != nil {
		tf.t.Fatal(err)
	}
	if bad := errorsIn(res.Diagnostics); bad != "" {
		return bad
	}
	one := res.ImportedResources[0]
	tf.state[address] = &held{name, open(tf.t, tf.schemas[name].ValueType(), one.State), one.Private}
	tf.refresh(address)
	return ""
}
