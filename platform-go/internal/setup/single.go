package setup

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// The kinds of objects, for programs that handle each on its own, such as the Terraform provider.
const (
	KindSource      = kindSource
	KindDestination = kindDestination
	KindConnection  = kindConnection
	KindModule      = kindModule
	KindPolicy      = kindPolicy
	KindRule        = kindRule
	KindTag         = kindTag
	KindComparison  = kindComparison
)

// only makes an installation of a single object. Its name is the one that plans use.
func only(kind string, one any) (*Installation, string) {
	in := &Installation{}
	switch o := one.(type) {
	case System:
		if kind == kindSource {
			in.Sources = []System{o}
		} else {
			in.Destinations = []System{o}
		}
		return in, o.Name
	case Connection:
		in.Connections = []Connection{o}
		return in, o.Name
	case Module:
		in.Modules = []Module{o}
		return in, o.Module
	case Policy:
		in.Policies = []Policy{o}
		return in, o.Module + "/" + o.Name
	case TableRule:
		o.Table = strings.ToLower(o.Table)
		in.TableRules = []TableRule{o}
		return in, o.key()
	case Tag:
		o.Table = strings.ToLower(o.Table)
		in.Tags = []Tag{o}
		return in, o.Table + "." + o.Column
	case Comparison:
		o.Table = strings.ToLower(o.Table)
		in.Comparisons = []Comparison{o}
		return in, o.key()
	}
	panic(fmt.Sprintf("setup: %T is no object", one)) // a mistake in this program
}

// Name is what an object is called in plans.
func Name(kind string, one any) string {
	_, name := only(kind, one)
	return name
}

// Find returns an object of the installation, or nil when it is not there.
func (s *State) Find(kind, name string) (any, error) {
	if kind == kindComparison && s.noComparisons != "" {
		return nil, errors.New("comparisons cannot be read: " + s.noComparisons)
	}
	for _, one := range s.list(kind) {
		if Name(kind, one) == name {
			return one, nil
		}
	}
	return nil, nil
}

func (s *State) list(kind string) (out []any) {
	switch kind {
	case kindSource:
		return anys(s.Sources)
	case kindDestination:
		return anys(s.Destinations)
	case kindConnection:
		return anys(s.Connections)
	case kindModule:
		return anys(s.Modules)
	case kindPolicy:
		return anys(s.Policies)
	case kindRule:
		return anys(s.TableRules)
	case kindTag:
		return anys(s.Tags)
	case kindComparison:
		return anys(s.Comparisons)
	}
	return nil
}

func anys[T any](list []T) []any {
	out := make([]any, len(list))
	for i, one := range list {
		out[i] = one
	}
	return out
}

// ID is the id of an object, or its name for the kinds that have none.
func (s *State) ID(kind, name string) string {
	if id := s.ids[kind+"/"+name]; id != "" {
		return id
	}
	return name
}

// SecretAt finds a secret that stands in settings itself. It returns its place, never the value.
func (s *State) SecretAt(kind, typeName string, settings map[string]any) string {
	var known map[string]bool
	if s != nil {
		known = s.secrets[kind+"/"+typeName]
	}
	return clearSecret(plain(settings), known, "")
}

// Save makes one object as it is given and touches nothing else. Tables that a connection does not
// name are no longer copied. With secrets every secret is sent again.
func (a *Applier) Save(ctx context.Context, kind string, one any, secrets bool) error {
	in, name := only(kind, one)
	if err := errors.Join(in.faults()...); err != nil {
		return err
	}
	p, err := Compare(in, a.Now, Options{Delete: true, Secrets: secrets, Env: a.Env})
	if err != nil {
		return err
	}
	if kind == kindComparison && a.Now.noComparisons != "" {
		return errors.New("comparisons cannot be changed: " + a.Now.noComparisons)
	}
	if c, ok := one.(Connection); ok && c.Tables == nil { // not managed here
		p.keepTables()
	}
	p.keep(kind, name)
	return a.Apply(ctx, p)
}

// keep leaves only the changes of one object.
func (p *Plan) keep(kind, name string) {
	p.Changes = slices.DeleteFunc(p.Changes, func(c Change) bool { return c.Kind != kind || c.Name != name })
}

func (p *Plan) keepTables() {
	for i := range p.Changes {
		p.Changes[i].Fields = slices.DeleteFunc(p.Changes[i].Fields, func(d Diff) bool { return strings.HasPrefix(d.Field, "table ") && d.New == nil })
	}
}

// Remove deletes one object. A connection that runs is paused first.
func (a *Applier) Remove(ctx context.Context, kind, name string) error {
	was, err := a.Now.Find(kind, name)
	if err != nil || was == nil {
		return err
	}
	if !Deletable(kind) {
		return fmt.Errorf("a %s cannot be deleted", kind)
	}
	if kind == kindConnection && a.Now.status[name] == "active" {
		if err := a.C.Pause(ctx, a.Now.ids[kind+"/"+name]); err != nil {
			return err
		}
	}
	return a.Apply(ctx, &Plan{Changes: []Change{{Kind: kind, Name: name, Action: Delete, was: was}}})
}

// Deletable says whether the installation can delete objects of a kind.
func Deletable(kind string) bool { return kind != kindTag && kind != kindRule && kind != kindModule }

// Follow returns what somebody wrote down, with the values of the installation where they are not the
// same. What was not written down stays out, as in a plan.
func Follow(was, now any) (any, error) {
	switch w := was.(type) {
	case System:
		n := now.(System)
		w.Type = n.Type
		w.Settings, _ = follow(plainMap(w.Settings), n.Settings).(map[string]any)
		return w, nil
	case Connection:
		return followConnection(w, now.(Connection)), nil
	case Module:
		return followed(w, now, "options")
	case Policy:
		return followed(w, now)
	case TableRule:
		return followed(w, now, "upkeep")
	case Tag:
		return followed(w, now)
	case Comparison:
		return followed(w, now)
	}
	return nil, fmt.Errorf("%T is no object", was)
}

func follow(w, n any) any {
	wm, ok1 := w.(map[string]any)
	nm, ok2 := n.(map[string]any)
	switch {
	case empty(w) && empty(n) || same(w, n):
		return w
	case ok1 && ok2:
		out := map[string]any{}
		for k, one := range wm {
			if _, there := nm[k]; !there && !empty(one) {
				continue // it was taken away
			}
			out[k] = follow(one, nm[k])
		}
		return out
	}
	return n
}

// followed is for the small kinds. The settings named in optional are not looked at when they were left out.
func followed[T any](was T, now any, optional ...string) (out T, err error) {
	w, _ := plain(was).(map[string]any)
	n, _ := plain(now).(map[string]any)
	for _, k := range sortedKeys(union(w, n)) {
		if _, given := w[k]; !given && slices.Contains(optional, k) {
			continue
		}
		if k == "table_ref" && strings.EqualFold(str(w[k]), str(n[k])) {
			continue
		}
		if w[k] = follow(w[k], n[k]); w[k] == nil {
			delete(w, k)
		}
	}
	return out, convert(w, &out)
}

func followConnection(w, n Connection) Connection {
	w.Source, w.Destination = n.Source, n.Destination
	if w.State != "" && !(w.State == Paused && n.State == Draft) {
		w.State = n.State
	}
	if w.Mode != nil && modeOf(w.Mode) != modeOf(n.Mode) {
		m := modeOf(n.Mode)
		w.Mode = &m
	}
	if w.Resources != nil {
		w.Resources, _ = follow(plainMap(w.Resources), n.Resources).(map[string]any)
	}
	if w.Tables == nil {
		return w
	}
	var tables []Table
	for _, p := range pairTables(w.Tables, n.Tables) {
		switch {
		case p.now < 0:
		case p.want < 0:
			tables = append(tables, n.Tables[p.now])
		default:
			t, now := w.Tables[p.want], n.Tables[p.now]
			for _, d := range tableDiff(t, now) {
				switch d.Field[strings.LastIndex(d.Field, ".")+1:] {
				case "to_schema":
					t.ToSchema = now.ToSchema
				case "to_table":
					t.ToTable = now.ToTable
				case "keys":
					t.Keys = now.Keys
				case "cursor":
					t.Cursor = now.Cursor
				case "columns":
					t.Columns = now.Columns
				case "rename":
					t.Rename = now.Rename
				case "steps":
					t.Steps = now.Steps
				case "off":
					t.Off = now.Off
				}
			}
			tables = append(tables, t)
		}
	}
	w.Tables = tables
	return w
}

// Open returns an object without its secrets, for somebody who takes it over as it is.
func Open(one any) any {
	if s, ok := one.(System); ok {
		s.Settings, _ = withoutSecrets(plainMap(s.Settings), "").(map[string]any)
		return s
	}
	return one
}

func withoutSecrets(v any, path string) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	out := map[string]any{}
	for k, one := range m {
		at := join(path, k)
		if _, inner := one.(map[string]any); inner {
			one = withoutSecrets(one, at)
		}
		if !empty(one) && !isHidden(one) && !hidesIn(one) && clearSecret(one, nil, at) == "" {
			out[k] = one
		}
	}
	return out
}

func hidesIn(v any) bool {
	list, ok := v.([]any)
	return ok && slices.ContainsFunc(list, func(one any) bool {
		if m, ok := one.(map[string]any); ok {
			return slices.ContainsFunc(sortedKeys(m), func(k string) bool { return isHidden(m[k]) || hidesIn(m[k]) })
		}
		return isHidden(one)
	})
}

// Note keeps the state usable after a change of one object, so that not everything has to be read again.
func (s *State) Note(kind string, one any) {
	name := Name(kind, one)
	switch o := one.(type) {
	case System:
		list := &s.Destinations
		if kind == kindSource {
			list = &s.Sources
		}
		*list = append(slices.DeleteFunc(*list, func(x System) bool { return x.Name == name }), o)
	case Connection:
		s.Connections = append(slices.DeleteFunc(s.Connections, func(x Connection) bool { return x.Name == name }), o)
	}
}

// Names lists the objects of a kind, for a message.
func (s *State) Names(kind string) string {
	var out []string
	for _, one := range s.list(kind) {
		out = append(out, Name(kind, one))
	}
	if len(out) == 0 {
		return "none"
	}
	if len(out) > 20 {
		out = append(out[:20], "…")
	}
	return strings.Join(out, ", ")
}

// Same says whether two objects have the same settings.
func Same(a, b any) bool { return reflect.DeepEqual(plain(a), plain(b)) }
