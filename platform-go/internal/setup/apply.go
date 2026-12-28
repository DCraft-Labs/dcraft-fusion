package setup

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// Applier makes the changes of a plan, in an order in which rules are there before rows move.
type Applier struct {
	C   *Client
	Now *State
	Env func(string) (string, bool)
	// Say is told about every finished step.
	Say func(string)
	// Agree is asked when a check found something that a person has to decide. Without it the change is refused.
	Agree func(table string, found []Finding) bool

	starts []func(context.Context) error
}

var rank = map[string]int{kindTag: 0, kindPolicy: 1, kindModule: 2, kindSource: 3, kindDestination: 4, kindRule: 5, kindConnection: 6, kindComparison: 8}

func (a *Applier) order(c Change) int {
	if c.Action == Delete {
		return 100 - rank[c.Kind]
	}
	if r, ok := c.wanted.(TableRule); ok && r.Connection != "" && a.Now.ids[kindConnection+"/"+r.Connection] == "" {
		return 7 // its connection is made in this run
	}
	return rank[c.Kind]
}

// Apply makes the changes and stops at the first that fails. What was done stays done: a new plan
// shows the rest.
func (a *Applier) Apply(ctx context.Context, p *Plan) error {
	if blocked := p.Blocked(); len(blocked) > 0 {
		return errors.New(strings.Join(blocked, "\n"))
	}
	changes := slices.Clone(p.Changes)
	slices.SortStableFunc(changes, func(x, y Change) int { return a.order(x) - a.order(y) })
	a.starts = nil
	for i, c := range changes {
		if c.Action == Delete && (i == 0 || changes[i-1].Action != Delete) {
			if err := a.start(ctx); err != nil {
				return err
			}
		}
		if err := a.one(ctx, c); err != nil {
			return fmt.Errorf("%s %s: %w", c.Kind, c.Name, err)
		}
		a.say(c.String())
	}
	return a.start(ctx)
}

func (a *Applier) start(ctx context.Context) error {
	for _, f := range a.starts {
		if err := f(ctx); err != nil {
			return err
		}
	}
	a.starts = nil
	return nil
}

func (a *Applier) say(text string) {
	if a.Say != nil {
		a.Say(text)
	}
}

func (a *Applier) one(ctx context.Context, c Change) error {
	id := a.Now.ids[c.Kind+"/"+c.Name]
	if c.Action == Delete {
		return a.delete(ctx, c, id)
	}
	switch w := c.wanted.(type) {
	case System:
		return a.system(ctx, c, w, id)
	case Connection:
		if c.Action == Create {
			return a.newConnection(ctx, w)
		}
		return a.connection(ctx, w, c.was.(Connection), c.Fields, id)
	case Tag:
		return a.C.Do(ctx, http.MethodPut, "/platform/tags", w, nil)
	case TableRule:
		return a.rule(ctx, w, c.was)
	case Module:
		options := map[string]any{}
		if was, ok := c.was.(Module); ok {
			options = merged(was.Options, w.Options)
		}
		return a.C.Do(ctx, http.MethodPut, "/platform/modules/"+w.Module, map[string]any{"enabled": w.Enabled, "options": options}, nil)
	case Policy:
		if w.Scope == nil {
			w.Scope = map[string]any{}
		}
		if c.Action == Create {
			return a.C.Do(ctx, http.MethodPost, "/platform/policies", w, nil)
		}
		return a.C.Do(ctx, http.MethodPut, "/platform/policies/"+id, w, nil)
	case Comparison:
		return a.comparison(ctx, c, w, id)
	}
	return fmt.Errorf("nobody knows how to change a %s", c.Kind)
}

func (a *Applier) delete(ctx context.Context, c Change, id string) error {
	switch c.Kind {
	case kindSource, kindDestination, kindConnection:
		return a.C.Do(ctx, http.MethodDelete, "/"+c.Kind+"s/"+id, nil, nil)
	case kindPolicy:
		return a.C.Do(ctx, http.MethodDelete, "/platform/policies/"+id, nil, nil)
	case kindComparison:
		return a.C.Do(ctx, http.MethodDelete, "/proofs/schedules/"+id, nil, nil)
	}
	return fmt.Errorf("a %s cannot be deleted", c.Kind)
}

func (a *Applier) values(m map[string]any) (map[string]any, error) {
	r := &resolver{env: a.Env, missing: map[string]bool{}}
	out, _ := r.value(m).(map[string]any)
	if out == nil {
		out = map[string]any{}
	}
	return out, r.err()
}

// system creates or changes a source or a destination. Of a change only what is different is sent,
// so that a secret stays stored and is not needed again.
func (a *Applier) system(ctx context.Context, c Change, w System, id string) error {
	send := w.Settings
	if c.Action == Modify {
		send = map[string]any{}
		for _, f := range c.Fields {
			top, _, _ := strings.Cut(f.Field, ".")
			send[top] = w.Settings[top]
			if inner, ok := w.Settings[top].(map[string]any); ok {
				send[top] = withoutKept(inner, top, c.Fields)
			}
		}
	}
	settings, err := a.values(send)
	if err != nil {
		return err
	}
	id, err = a.C.SaveSystem(ctx, a.Now.types[c.Kind+"/"+w.Type], c.Kind, id, System{w.Name, w.Type, settings})
	a.Now.ids[c.Kind+"/"+w.Name] = id
	return err
}

// withoutKept leaves out the references whose value is stored already.
func withoutKept(m map[string]any, path string, fields []Diff) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		at := join(path, k)
		if inner, ok := v.(map[string]any); ok {
			out[k] = withoutKept(inner, at, fields)
			continue
		}
		if isReference(v) && !slices.ContainsFunc(fields, func(f Diff) bool { return f.Field == at }) {
			continue
		}
		out[k] = v
	}
	return out
}

// SaveSystem creates a source or destination, or changes it when id is given. form is the type's
// settings form, or nil for the types with settings of their own. It returns the id.
func (c *Client) SaveSystem(ctx context.Context, form *Connector, kind, id string, s System) (string, error) {
	var got map[string]any
	if form != nil {
		body := map[string]any{"settings": s.Settings}
		if id != "" {
			return id, c.Do(ctx, http.MethodPatch, "/connect/"+kind+"s/"+id, body, nil)
		}
		body["name"], body["connector_type"] = s.Name, s.Type
		err := c.Do(ctx, http.MethodPost, "/connect/"+kind+"s", body, &got)
		return str(got["id"]), err
	}
	body := map[string]any{}
	for k, v := range s.Settings {
		if k != "config" && k != "password" && !slices.Contains(ownColumns, k) {
			return "", fmt.Errorf("the type %s has no setting %q. Settings of its own belong under config", s.Type, k)
		}
		body[k] = v
	}
	if id != "" {
		return id, c.Do(ctx, http.MethodPatch, "/"+kind+"s/"+id, body, nil)
	}
	def, version, err := c.definition(ctx, kind, s.Type)
	if err != nil {
		return "", err
	}
	body[kind+"_name"], body["connector_definition_id"], body["connector_version"] = s.Name, def, version
	err = c.Do(ctx, http.MethodPost, "/"+kind+"s", body, &got)
	return str(got[kind+"_id"]), err
}

func (c *Client) definition(ctx context.Context, kind, name string) (id, version string, err error) {
	list, err := pages[map[string]any](ctx, c, "/connector-definitions?category="+kind, "connectors")
	if err != nil {
		return "", "", err
	}
	var known []string
	for _, d := range list {
		kindOf := strings.ToLower(str(d["connector_type"]))
		if kindOf == strings.ToLower(name) {
			return str(d["connector_id"]), str(d["latest_version"]), nil
		}
		known = append(known, kindOf)
	}
	slices.Sort(known)
	return "", "", fmt.Errorf("this installation has no %s of the type %q. It has: %s", kind, name, strings.Join(slices.Compact(known), ", "))
}

func (a *Applier) newConnection(ctx context.Context, w Connection) error {
	body := map[string]any{"connection_name": w.Name, "source_id": a.Now.ids[kindSource+"/"+w.Source],
		"destination_id": a.Now.ids[kindDestination+"/"+w.Destination], "sync_type": "CDC", "sync_mode": "cdc", "status": "draft"}
	if len(w.Resources) > 0 {
		body["resource_limits"] = w.Resources
	}
	streams := make([]map[string]any, len(w.Tables))
	for i, t := range w.Tables {
		streams[i] = t.body()
	}
	body["streams"] = streams
	var got struct {
		ID string `json:"connection_id"`
	}
	if err := a.C.Do(ctx, http.MethodPost, "/connections", body, &got); err != nil {
		return err
	}
	a.Now.ids[kindConnection+"/"+w.Name] = got.ID
	if w.Mode != nil {
		if err := a.C.Do(ctx, http.MethodPut, "/capture/connections/"+got.ID+"/mode", modeOf(w.Mode), nil); err != nil {
			return err
		}
	}
	if w.State == Running {
		a.startLater(w.Name, got.ID, "draft")
	}
	return nil
}

func (a *Applier) startLater(name, id, status string) {
	a.starts = append(a.starts, func(ctx context.Context) error {
		if err := a.C.Start(ctx, id, status); err != nil {
			return fmt.Errorf("connection %s was saved but does not run: %w", name, err)
		}
		a.say("> connection " + name + " runs")
		return nil
	})
}

func (t Table) body() map[string]any {
	to := t.ToTable
	if to == "" {
		to = t.Table
	}
	out := map[string]any{"stream_name": t.Source(), "source_table_name": t.Table, "source_schema_name": t.Schema, "destination_table_name": to,
		"primary_keys": list0(t.Keys), "is_enabled": !t.Off, "column_mapping": map0(t.Rename)}
	if t.ToSchema != "" {
		out["destination_schema_name"] = t.ToSchema
	}
	if t.Cursor != "" {
		out["cursor_field"] = t.Cursor
	}
	if len(t.Columns) > 0 {
		out["selected_columns"] = t.Columns
	}
	if len(t.Steps) > 0 {
		out["transform_steps"] = t.Steps
	}
	return out
}

func list0(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}

func map0(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

func (a *Applier) connection(ctx context.Context, w, was Connection, fields []Diff, id string) error {
	changed := func(name string) bool {
		return slices.ContainsFunc(fields, func(f Diff) bool { return f.Field == name || strings.HasPrefix(f.Field, name+".") })
	}
	if changed("state") && w.State == Paused { // first, so that the rest changes while nothing runs
		if err := a.C.Pause(ctx, id); err != nil {
			return err
		}
	}
	if changed("resources") {
		if err := a.C.Do(ctx, http.MethodPatch, "/connections/"+id, map[string]any{"resource_limits": merged(was.Resources, w.Resources)}, nil); err != nil {
			return err
		}
	}
	if changed("mode") {
		if err := a.C.Do(ctx, http.MethodPut, "/capture/connections/"+id+"/mode", modeOf(w.Mode), nil); err != nil {
			return err
		}
	}
	for _, p := range pairTables(w.Tables, was.Tables) {
		var err error
		switch {
		case p.now < 0:
			err = a.saveTable(ctx, id, "", w.Tables[p.want].body())
		case p.want < 0:
			// Only when the plan said so: without --delete there is a note instead of a field.
			if gone := was.Tables[p.now]; slices.ContainsFunc(fields, func(f Diff) bool { return f.Field == "table "+gone.Source() && f.New == nil }) {
				err = a.C.Do(ctx, http.MethodDelete, "/connections/"+id+"/streams/"+a.Now.tables[fmt.Sprintf("%s/%d", id, p.now)], nil, nil)
			}
		default:
			if body := changedFields(w.Tables[p.want], was.Tables[p.now]); len(body) > 0 {
				err = a.saveTable(ctx, id, a.Now.tables[fmt.Sprintf("%s/%d", id, p.now)], body)
			}
		}
		if err != nil {
			return err
		}
	}
	if changed("state") && w.State == Running {
		a.startLater(w.Name, id, a.Now.status[w.Name])
	}
	return nil
}

func changedFields(w, n Table) map[string]any {
	whole, out := w.body(), map[string]any{}
	names := map[string]string{"to_schema": "destination_schema_name", "to_table": "destination_table_name", "keys": "primary_keys",
		"cursor": "cursor_field", "columns": "selected_columns", "rename": "column_mapping", "steps": "transform_steps", "off": "is_enabled"}
	for _, d := range tableDiff(w, n) {
		field := names[d.Field[strings.LastIndex(d.Field, ".")+1:]]
		out[field] = whole[field] // null: all columns, or no steps
	}
	return out
}

// Start lets a connection run. status is what the control plane says about it now.
func (c *Client) Start(ctx context.Context, id, status string) error {
	if status == "paused" {
		return c.Do(ctx, http.MethodPost, "/connections/"+id+"/resume", nil, nil)
	}
	return c.Do(ctx, http.MethodPost, "/connections/"+id+"/activate", map[string]any{"validate_first": true}, nil)
}

func (c *Client) Pause(ctx context.Context, id string) error {
	return c.Do(ctx, http.MethodPost, "/connections/"+id+"/pause", nil, nil)
}
