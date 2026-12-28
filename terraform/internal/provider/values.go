package provider

import (
	"fmt"
	"math/big"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// plain turns a value of Terraform into one of Go. An empty one becomes nil.
func plain(v attr.Value) (any, error) {
	if v == nil || v.IsNull() {
		return nil, nil
	}
	if v.IsUnknown() {
		return nil, fmt.Errorf("a value is not known yet")
	}
	switch v := v.(type) {
	case types.Dynamic:
		return plain(v.UnderlyingValue())
	case types.String:
		return v.ValueString(), nil
	case types.Bool:
		return v.ValueBool(), nil
	case types.Number:
		return number(v.ValueBigFloat())
	case types.Int64:
		return v.ValueInt64(), nil
	case types.Float64:
		return v.ValueFloat64(), nil
	case types.Object:
		return plainMap(v.Attributes())
	case types.Map:
		return plainMap(v.Elements())
	case types.List:
		return plainList(v.Elements())
	case types.Set:
		return plainList(v.Elements())
	case types.Tuple:
		return plainList(v.Elements())
	}
	return nil, fmt.Errorf("values of the type %T cannot be used here", v)
}

func number(f *big.Float) (any, error) {
	if n, exact := f.Int64(); exact == big.Exact {
		return n, nil
	}
	if out, _ := f.Float64(); !f.IsInt() {
		return out, nil
	}
	return nil, fmt.Errorf("the number %s is too large", f.Text('f', 0))
}

func plainMap(in map[string]attr.Value) (any, error) {
	out := make(map[string]any, len(in))
	for k, one := range in {
		v, err := plain(one)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
		if v != nil {
			out[k] = v
		}
	}
	return out, nil
}

func plainList(in []attr.Value) (any, error) {
	out := make([]any, len(in))
	for i, one := range in {
		v, err := plain(one)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// settingsOf reads a dynamic attribute that must be an object. nil means that it was left out.
func settingsOf(name string, v types.Dynamic) (map[string]any, error) {
	got, err := plain(v)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if got == nil {
		return nil, nil
	}
	m, ok := got.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an object: { name = value }", name)
	}
	return m, nil
}

// dynamic is the way back.
func dynamic(m map[string]any) types.Dynamic {
	if m == nil {
		return types.DynamicNull()
	}
	return types.DynamicValue(value(m))
}

func value(v any) attr.Value {
	switch v := v.(type) {
	case nil:
		return types.StringNull()
	case string:
		return types.StringValue(v)
	case bool:
		return types.BoolValue(v)
	case int64:
		return types.NumberValue(new(big.Float).SetInt64(v))
	case float64:
		return types.NumberValue(big.NewFloat(v))
	case []any:
		kinds, list := make([]attr.Type, len(v)), make([]attr.Value, len(v))
		for i, one := range v {
			list[i] = value(one)
			kinds[i] = list[i].Type(nil)
		}
		return types.TupleValueMust(kinds, list)
	case map[string]any:
		kinds, all := map[string]attr.Type{}, map[string]attr.Value{}
		for k, one := range v {
			if one != nil {
				all[k] = value(one)
				kinds[k] = all[k].Type(nil)
			}
		}
		return types.ObjectValueMust(kinds, all)
	}
	return types.StringValue(fmt.Sprint(v))
}

func text(s string) types.String {
	if s == "" {
		return types.StringNull()
	}
	return types.StringValue(s)
}

func whole(n int) types.Int64 {
	if n == 0 {
		return types.Int64Null()
	}
	return types.Int64Value(int64(n))
}

func yes(b bool) types.Bool {
	if !b {
		return types.BoolNull()
	}
	return types.BoolValue(true)
}

// variable finds a place that refers to a variable, which only the files of the command-line tool know.
func variable(v any, at string) string {
	switch v := v.(type) {
	case string:
		if strings.HasPrefix(v, "${") && strings.HasSuffix(v, "}") {
			return at
		}
	case []any:
		for i, one := range v {
			if found := variable(one, fmt.Sprintf("%s[%d]", at, i)); found != "" {
				return found
			}
		}
	case map[string]any:
		for _, k := range names(v) {
			if found := variable(v[k], strings.TrimPrefix(at+"."+k, ".")); found != "" {
				return found
			}
		}
	}
	return ""
}

func names[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// known is plain without the values that are not known yet.
func known(v attr.Value) any {
	if v == nil || v.IsNull() || v.IsUnknown() {
		return nil
	}
	var inner map[string]attr.Value
	switch v := v.(type) {
	case types.Dynamic:
		return known(v.UnderlyingValue())
	case types.Object:
		inner = v.Attributes()
	case types.Map:
		inner = v.Elements()
	case types.Tuple:
		return knownList(v.Elements())
	case types.List:
		return knownList(v.Elements())
	default:
		out, _ := plain(v)
		return out
	}
	out := map[string]any{}
	for k, one := range inner {
		if got := known(one); got != nil {
			out[k] = got
		}
	}
	return out
}

func knownList(in []attr.Value) []any {
	out := make([]any, len(in))
	for i, one := range in {
		out[i] = known(one)
	}
	return out
}
