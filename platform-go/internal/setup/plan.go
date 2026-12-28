package setup

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// Change is one thing that apply would do.
type Change struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Action string `json:"action"` // create, change or delete
	Fields []Diff `json:"fields,omitempty"`
	Note   string `json:"note,omitempty"`

	wanted any
	was    any
}

type Diff struct {
	Field string `json:"field"`
	Old   any    `json:"old"`
	New   any    `json:"new"`
}

const (
	Create = "create"
	Modify = "change"
	Delete = "delete"
)

// Plan is what is different between the files and the installation.
type Plan struct {
	Changes []Change `json:"changes"`
	// Notes are differences that apply leaves alone.
	Notes []string `json:"notes,omitempty"`
}

// Options of a comparison between files and installation.
type Options struct {
	Delete  bool // also take away what has no file
	Secrets bool // send every secret again, also of systems that are there
	Env     func(string) (string, bool)
}

// Compare says what has to change. It reads the environment only to see whether the values are there.
func Compare(want *Installation, now *State, o Options) (*Plan, error) {
	if err := now.refuseClear(want); err != nil {
		return nil, err
	}
	b := &builder{o: o, now: now, plan: &Plan{Changes: []Change{}}, env: &resolver{env: o.Env, missing: map[string]bool{}}}
	b.systems(kindSource, want.Sources, now.Sources)
	b.systems(kindDestination, want.Destinations, now.Destinations)
	b.connections(want, now)
	for i := range want.Tags {
		want.Tags[i].Table = strings.ToLower(want.Tags[i].Table)
	}
	for i := range want.TableRules {
		want.TableRules[i].Table = strings.ToLower(want.TableRules[i].Table)
	}
	for i := range want.Comparisons {
		want.Comparisons[i].Table = strings.ToLower(want.Comparisons[i].Table)
	}
	if want.Tags != nil {
		each(b, kindTag, want.Tags, now.Tags, func(t Tag) string { return t.Table + "." + t.Column })
	}
	if want.TableRules != nil {
		each(b, kindRule, want.TableRules, now.TableRules, TableRule.key)
	}
	if want.Policies != nil {
		each(b, kindPolicy, want.Policies, now.Policies, func(p Policy) string { return p.Module + "/" + p.Name })
	}
	if want.Modules != nil {
		each(b, kindModule, want.Modules, now.Modules, func(m Module) string { return m.Module })
	}
	if now.noComparisons != "" && len(want.Comparisons) > 0 {
		b.plan.Notes = append(b.plan.Notes, "comparisons are left alone: "+now.noComparisons+". Run this again when that has changed")
	} else if want.Comparisons != nil {
		each(b, kindComparison, want.Comparisons, now.Comparisons, Comparison.key)
	}
	if err := b.env.err(); err != nil {
		return nil, err
	}
	b.order()
	return b.plan, nil
}

type builder struct {
	o    Options
	now  *State
	plan *Plan
	env  *resolver
}

// order puts deletes last, in the opposite order of the rest: a connection goes before its source.
func (b *builder) order() {
	var gone []Change
	b.plan.Changes = slices.DeleteFunc(b.plan.Changes, func(c Change) bool {
		if c.Action == Delete {
			gone = append(gone, c)
		}
		return c.Action == Delete
	})
	slices.Reverse(gone)
	b.plan.Changes = append(b.plan.Changes, gone...)
}

func (b *builder) add(c Change) { b.plan.Changes = append(b.plan.Changes, c) }

func (b *builder) extra(kind, name string, was any) {
	if kind == kindTag || kind == kindRule {
		b.plan.Notes = append(b.plan.Notes, fmt.Sprintf("the %s %s is not in the files. It stays: the installation can change one, but not delete it", kind, name))
		return
	}
	if b.o.Delete {
		c := Change{Kind: kind, Name: name, Action: Delete, was: was}
		if old, ok := was.(Connection); ok && b.now.status[old.Name] == "active" {
			c.Note = "it is running. Pause it before it is deleted"
		}
		b.add(c)
		return
	}
	b.plan.Notes = append(b.plan.Notes, fmt.Sprintf("the %s %s has no file. It stays; --delete would take it away", kind, name))
}

// refuseClear stops when a file holds a secret itself.
func (s *State) refuseClear(want *Installation) error {
	for kind, list := range map[string][]System{kindSource: want.Sources, kindDestination: want.Destinations} {
		for _, one := range list {
			if at := clearSecret(plain(one.Settings), s.secrets[kind+"/"+one.Type], ""); at != "" {
				return fmt.Errorf("the file of the %s %q holds a secret in %s. Take it out, change it at the system, and write ${NAME_OF_A_VARIABLE} instead", kind, one.Name, at)
			}
		}
	}
	return nil
}

func (b *builder) systems(kind string, want, now []System) {
	if want == nil {
		return
	}
	there := map[string]System{}
	for _, s := range now {
		there[s.Name] = s
	}
	for _, w := range want {
		w.Settings = plainMap(w.Settings)
		was, ok := there[w.Name]
		delete(there, w.Name)
		if !ok {
			b.env.value(w.Settings)
			b.add(Change{Kind: kind, Name: w.Name, Action: Create, wanted: w})
			continue
		}
		c := Change{Kind: kind, Name: w.Name, Action: Modify, wanted: w, was: was}
		if w.Type != was.Type {
			c.Note = fmt.Sprintf("the type cannot change from %s to %s: use another name", was.Type, w.Type)
			c.Fields = []Diff{{"type", was.Type, w.Type}}
			b.add(c)
			continue
		}
		b.settings(&c.Fields, "", w.Settings, was.Settings)
		if len(c.Fields) > 0 {
			b.add(c)
		}
	}
	for _, name := range sortedKeys(there) {
		b.extra(kind, name, there[name])
	}
}

// settings compares what the file has. What only the installation has stays.
func (b *builder) settings(out *[]Diff, path string, want, now map[string]any) {
	for _, k := range sortedKeys(want) {
		at := join(path, k)
		w, n := want[k], now[k]
		if wm, ok := w.(map[string]any); ok {
			nm, _ := n.(map[string]any)
			b.settings(out, at, wm, nm)
			continue
		}
		if _, known := leftOut[k]; n == nil && known && isReference(w) {
			n = hidden // answers leave these out, so nobody can say whether one is stored
		}
		if isReference(w) {
			if isHidden(n) {
				if b.o.Secrets {
					b.env.value(w)
					*out = append(*out, Diff{at, "(secret)", w})
				}
				continue
			}
			if value := b.env.value(w); value == nil || value == n {
				continue
			}
			*out = append(*out, Diff{at, n, w})
			continue
		}
		if !(empty(w) && empty(n)) && !reflect.DeepEqual(w, n) {
			*out = append(*out, Diff{at, n, w})
		}
	}
}

func (b *builder) connections(want *Installation, now *State) {
	if want.Connections == nil {
		return
	}
	known := func(list, there []System, name string) bool {
		has := func(s System) bool { return s.Name == name }
		return slices.ContainsFunc(list, has) || slices.ContainsFunc(there, has)
	}
	there := map[string]Connection{}
	for _, c := range now.Connections {
		there[c.Name] = c
	}
	for _, w := range want.Connections {
		w.Resources = plainMap(w.Resources)
		note := ""
		if !known(want.Sources, now.Sources, w.Source) {
			note = fmt.Sprintf("there is no source %q", w.Source)
		} else if !known(want.Destinations, now.Destinations, w.Destination) {
			note = fmt.Sprintf("there is no destination %q", w.Destination)
		}
		was, ok := there[w.Name]
		delete(there, w.Name)
		if !ok {
			b.add(Change{Kind: kindConnection, Name: w.Name, Action: Create, Note: note, wanted: w})
			continue
		}
		c := Change{Kind: kindConnection, Name: w.Name, Action: Modify, wanted: w, was: was, Note: note}
		if w.Source != was.Source || w.Destination != was.Destination {
			c.Note = "the source and the destination of a connection cannot change: use another name"
			c.Fields = append(c.Fields, Diff{"source", was.Source, w.Source}, Diff{"destination", was.Destination, w.Destination})
		}
		// A new connection that must not run stays a draft, so paused and draft are both "does not run".
		if w.State != "" && w.State != was.State && !(w.State == Paused && was.State == Draft) {
			if w.State == Draft {
				c.Note = "a connection that was started cannot be a draft again"
			}
			c.Fields = append(c.Fields, Diff{"state", was.State, w.State})
		}
		if w.Mode != nil && modeOf(w.Mode) != modeOf(was.Mode) {
			c.Fields = append(c.Fields, Diff{"mode", modeOf(was.Mode), modeOf(w.Mode)})
		}
		b.settings(&c.Fields, "resources", w.Resources, was.Resources)
		for _, p := range pairTables(w.Tables, was.Tables) {
			switch {
			case p.now < 0:
				c.Fields = append(c.Fields, Diff{"table " + w.Tables[p.want].Source(), nil, "copy it"})
			case p.want < 0 && b.o.Delete:
				c.Fields = append(c.Fields, Diff{"table " + was.Tables[p.now].Source(), "is copied", nil})
			case p.want < 0:
				b.plan.Notes = append(b.plan.Notes, fmt.Sprintf("the table %s of the connection %s is not in its file. It stays; --delete would take it away",
					was.Tables[p.now].Source(), w.Name))
			default:
				c.Fields = append(c.Fields, tableDiff(w.Tables[p.want], was.Tables[p.now])...)
			}
		}
		if len(c.Fields) > 0 {
			b.add(c)
		}
	}
	for _, name := range sortedKeys(there) {
		b.extra(kindConnection, name, there[name])
	}
}

func modeOf(m *Mode) Mode {
	out := Mode{Copy: "follow", OnBreakingChange: "continue"}
	if m != nil {
		out = *m
		if out.Copy == "" {
			out.Copy = "follow"
		}
		if out.OnBreakingChange == "" {
			out.OnBreakingChange = "continue"
		}
	}
	return out
}

type pair struct{ want, now int }

// pairTables finds the table of the installation for each table of the file: the one with the same
// place in the destination, or else the only one left with the same source.
func pairTables(want, now []Table) []pair {
	var out []pair
	used, found := make([]bool, len(now)), make([]int, len(want))
	for i, w := range want {
		found[i] = -1
		for j, n := range now {
			if !used[j] && w.Source() == n.Source() && w.ToTable == n.ToTable && w.ToSchema == n.ToSchema {
				found[i], used[j] = j, true
				break
			}
		}
	}
	for i, w := range want {
		for j, n := range now {
			if found[i] < 0 && !used[j] && w.Source() == n.Source() {
				found[i], used[j] = j, true
			}
		}
		out = append(out, pair{i, found[i]})
	}
	for j := range now {
		if !used[j] {
			out = append(out, pair{-1, j})
		}
	}
	return out
}

// tableDiff compares two tables. A place in the destination that the file leaves out stays as it is.
func tableDiff(w, n Table) (out []Diff) {
	at := "table " + w.Source() + "."
	add := func(field string, old, new any) { out = append(out, Diff{at + field, old, new}) }
	if w.ToSchema != "" && w.ToSchema != n.ToSchema {
		add("to_schema", n.ToSchema, w.ToSchema)
	}
	if w.ToTable != "" && w.ToTable != n.ToTable {
		add("to_table", n.ToTable, w.ToTable)
	}
	if len(w.Keys) > 0 && !slices.Equal(w.Keys, n.Keys) {
		add("keys", n.Keys, w.Keys)
	}
	if w.Cursor != "" && w.Cursor != n.Cursor {
		add("cursor", n.Cursor, w.Cursor)
	}
	if !slices.Equal(sorted(w.Columns), sorted(n.Columns)) {
		add("columns", n.Columns, w.Columns)
	}
	if a, b := noSame(w.Rename), noSame(n.Rename); !reflect.DeepEqual(a, b) {
		add("rename", b, a)
	}
	if a, b := steps(w.Steps), steps(n.Steps); !reflect.DeepEqual(a, b) {
		add("steps", b, a)
	}
	if w.Off != n.Off {
		add("off", n.Off, w.Off)
	}
	return out
}

func sorted(list []string) []string { return slices.Sorted(slices.Values(list)) }

// each compares the small kinds, which are always written as a whole.
func each[T any](b *builder, kind string, want, now []T, key func(T) string) {
	there := map[string]T{}
	for _, n := range now {
		there[key(n)] = n
	}
	seen := map[string]bool{}
	for _, w := range want {
		name := key(w)
		if seen[name] {
			b.plan.Notes = append(b.plan.Notes, fmt.Sprintf("the %s %s is in the files twice; the last one counts", kind, name))
		}
		seen[name] = true
		was, ok := there[name]
		if !ok {
			b.add(Change{Kind: kind, Name: name, Action: Create, wanted: w})
			continue
		}
		var fields []Diff
		a, _ := plain(w).(map[string]any)
		n, _ := plain(was).(map[string]any)
		for _, k := range sortedKeys(union(a, n)) {
			if _, given := a[k]; !given && (k == "options" || k == "upkeep") {
				continue // left out: stays as it is
			}
			if !(empty(a[k]) && empty(n[k])) && !same(a[k], n[k]) {
				fields = append(fields, Diff{k, n[k], a[k]})
			}
		}
		if len(fields) > 0 {
			b.add(Change{Kind: kind, Name: name, Action: Modify, Fields: fields, wanted: w, was: was})
		}
	}
	for _, name := range sortedKeys(there) {
		if !seen[name] && kind != kindModule {
			b.extra(kind, name, there[name])
		}
	}
}

// same compares two values. A setting that a file leaves out inside an object is no difference
// when the installation has filled in an empty one or its own default.
func same(want, now any) bool {
	w, ok1 := want.(map[string]any)
	n, ok2 := now.(map[string]any)
	if !ok1 || !ok2 {
		return reflect.DeepEqual(want, now)
	}
	for k := range w {
		if !(empty(w[k]) && empty(n[k])) && !same(w[k], n[k]) {
			return false
		}
	}
	return true
}

func union(a, b map[string]any) map[string]any {
	out := map[string]any{}
	for k := range a {
		out[k] = nil
	}
	for k := range b {
		out[k] = nil
	}
	return out
}

func (p *Plan) Empty() bool { return len(p.Changes) == 0 }

// Blocked are the changes that cannot be made at all.
func (p *Plan) Blocked() (out []string) {
	for _, c := range p.Changes {
		if c.Note != "" {
			out = append(out, fmt.Sprintf("%s %s: %s", c.Kind, c.Name, c.Note))
		}
	}
	return out
}

func (c Change) String() string {
	sign := map[string]string{Create: "+", Modify: "~", Delete: "-"}[c.Action]
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s %s", sign, c.Kind, c.Name)
	if c.Note != "" {
		fmt.Fprintf(&b, "\n    ! %s", c.Note)
	}
	for _, f := range c.Fields {
		fmt.Fprintf(&b, "\n    %s: %s -> %s", f.Field, short(f.Old), short(f.New))
	}
	return b.String()
}

func short(v any) string {
	if empty(v) && v != false {
		return "(nothing)"
	}
	if s, ok := v.(string); ok {
		return s
	}
	raw, err := jsonOf(v)
	if err != nil {
		return "?"
	}
	if len(raw) > 200 {
		return string(raw[:200]) + "…"
	}
	return string(raw)
}
