package setup

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
)

// State is an installation as it is now, with the ids that changes need.
type State struct {
	Installation
	ids     map[string]string     // kind/name: id
	tables  map[string]string     // connection id/position in Tables: stream id
	status  map[string]string     // of connections, as the control plane says it
	types   map[string]*Connector // category/type of the systems with their own settings form
	secrets map[string]map[string]bool

	noComparisons string // why they cannot be read
}

// Connector is a type of system whose settings are fields of a form.
type Connector struct {
	Type     string `json:"connector_type"`
	Category string `json:"category"`
	Name     string `json:"name"`
	Fields   []struct {
		Key     string `json:"key"`
		Secret  bool   `json:"secret"`
		Managed bool   `json:"managed"`
	} `json:"fields"`
}

const (
	kindSource      = "source"
	kindDestination = "destination"
	kindConnection  = "connection"
	kindModule      = "module"
	kindPolicy      = "policy"
	kindRule        = "table rule"
	kindTag         = "column tag"
	kindComparison  = "comparison"
	pageSize        = 100
)

// Secrets of destinations that answers leave out completely, and the setting that shows that there is one.
var leftOut = map[string]string{"aws_secret_access_key": "aws_access_key_id", "s3_secret_access_key": "s3_access_key_id",
	"catalog_credential": "catalog_oauth_uri", "gcp_credentials_json": "gcp_project_id", "sql_catalog_uri": "",
	"aws_session_token": "", "s3_session_token": "", "catalog_oauth_token": "", "password": ""}

// Settings that the systems with columns of their own have beside config.
var ownColumns = []string{"host", "port", "database_name", "schema_name", "username", "ssl_enabled", "ssl_config", "ssh_config",
	"bucket_name", "region", "path_prefix", "output_format", "compression"}

// Notes that the installation keeps for itself inside config.
var notSettings = map[string]bool{"write_permissions_validated": true, "assigned_worker_id": true, "moved_at": true, "old_streams": true, "password_encrypted": true}

func pages[T any](ctx context.Context, c *Client, path, field string) ([]T, error) {
	var out []T
	for page := 1; ; page++ {
		got := map[string]any{}
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		if err := c.Do(ctx, http.MethodGet, fmt.Sprintf("%s%spage=%d&page_size=%d", path, sep, page, pageSize), nil, &got); err != nil {
			return nil, err
		}
		var part []T
		if err := convert(got[field], &part); err != nil {
			return nil, err
		}
		out = append(out, part...)
		if len(part) < pageSize {
			return out, nil
		}
	}
}

type systemRow struct {
	ID       string
	Name     string
	Type     string
	settings map[string]any
}

// Systems lists the sources or the destinations.
func (c *Client) Systems(ctx context.Context, kind string) ([]System, map[string]string, error) {
	rows, err := c.systems(ctx, kind)
	if err != nil {
		return nil, nil, err
	}
	out, ids := make([]System, len(rows)), map[string]string{}
	for i, r := range rows {
		out[i], ids[r.Name] = System{Name: r.Name, Type: r.Type, Settings: r.settings}, r.ID
	}
	return out, ids, nil
}

func (c *Client) systems(ctx context.Context, kind string) ([]systemRow, error) {
	raw, err := pages[map[string]any](ctx, c, "/"+kind+"s", kind+"s")
	if err != nil {
		return nil, err
	}
	out := make([]systemRow, 0, len(raw))
	for _, r := range raw {
		one := systemRow{ID: str(r[kind+"_id"]), Name: str(r[kind+"_name"]), Type: strings.ToLower(str(r["connector_definition_type"]))}
		if def, ok := r["connector_definition"].(map[string]any); ok && one.Type == "" {
			one.Type = strings.ToLower(str(def["connector_type"]))
		}
		config, _ := r["config"].(map[string]any)
		if full, ok := r["connection_config"].(map[string]any); ok {
			config = full
		}
		if form, ok := config["connect"].(map[string]any); ok {
			one.settings = plainMap(form)
		} else {
			one.settings = columnSettings(kind, r, config)
		}
		out = append(out, one)
	}
	slices.SortFunc(out, func(a, b systemRow) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func columnSettings(kind string, row, config map[string]any) map[string]any {
	out, rest := map[string]any{}, map[string]any{}
	for _, k := range ownColumns {
		if v := row[k]; !empty(v) {
			out[k] = plain(v)
		}
	}
	if port, ok := out["port"]; ok && fmt.Sprint(port) == "0" {
		delete(out, "port")
	}
	for k, v := range config {
		if !notSettings[k] && !empty(v) && !slices.Contains(ownColumns, k) {
			rest[k] = plain(v)
		} else if _, set := out[k]; !set && !empty(v) && slices.Contains(ownColumns, k) {
			out[k] = plain(v)
		}
	}
	if kind == kindSource || str(row["username"]) != "" {
		if str(out["username"]) != "" {
			out["password"] = hidden
		}
	}
	if kind == kindDestination {
		for secret, sign := range leftOut {
			if _, shown := rest[secret]; !shown && sign != "" && !empty(rest[sign]) {
				rest[secret] = hidden
			}
		}
		if rest["catalog_type"] == "sql" {
			rest["sql_catalog_uri"] = hidden
		}
	}
	if len(rest) > 0 {
		out["config"] = rest
	}
	return out
}

func empty(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case bool:
		return !v
	case map[string]any:
		return len(v) == 0
	case []any:
		return len(v) == 0
	}
	return false
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func convert(in, out any) error {
	raw, err := jsonOf(in)
	if err != nil {
		return err
	}
	return parse(raw, out)
}

func (c *Client) connectors(ctx context.Context) (map[string]*Connector, error) {
	var list []*Connector
	if err := c.Do(ctx, http.MethodGet, "/connect/types", nil, &list); err != nil {
		return nil, err
	}
	out := make(map[string]*Connector, len(list))
	for _, one := range list {
		out[one.Category+"/"+one.Type] = one
	}
	return out, nil
}

type connectionRow struct {
	ID            string         `json:"connection_id"`
	Name          string         `json:"connection_name"`
	SourceID      string         `json:"source_id"`
	DestinationID string         `json:"destination_id"`
	Status        string         `json:"status"`
	Limits        map[string]any `json:"resource_limits"`
}

type streamRow struct {
	ID       string            `json:"stream_id"`
	Schema   string            `json:"source_schema_name"`
	Table    string            `json:"source_table_name"`
	ToSchema string            `json:"destination_schema_name"`
	ToTable  string            `json:"destination_table_name"`
	Keys     []string          `json:"primary_keys"`
	Cursor   string            `json:"cursor_field"`
	Columns  []string          `json:"selected_columns"`
	Rename   map[string]string `json:"column_mapping"`
	Steps    map[string]any    `json:"transform_overrides"`
	Enabled  bool              `json:"is_enabled"`
}

// Read asks for everything that the files can hold.
func Read(ctx context.Context, c *Client) (*State, error) {
	s := &State{ids: map[string]string{}, tables: map[string]string{}, status: map[string]string{}, secrets: map[string]map[string]bool{}}
	var err error
	if s.types, err = c.connectors(ctx); err != nil {
		return nil, fmt.Errorf("types of systems: %w", err)
	}
	for key, one := range s.types {
		s.secrets[key] = map[string]bool{}
		for _, f := range one.Fields {
			if f.Secret {
				s.secrets[key][f.Key] = true
			}
		}
	}
	names := map[string]string{} // id: name
	for _, kind := range []string{kindSource, kindDestination} {
		list, ids, err := c.Systems(ctx, kind)
		if err != nil {
			return nil, fmt.Errorf("%ss: %w", kind, err)
		}
		if len(ids) != len(list) { // only for somebody who sees several customers
			return nil, fmt.Errorf("two %ss have the same name. Sign in as a user of one customer", kind)
		}
		for name, id := range ids {
			s.ids[kind+"/"+name], names[id] = id, name
		}
		if kind == kindSource {
			s.Sources = list
		} else {
			s.Destinations = list
		}
	}
	if err := s.connections(ctx, c, names); err != nil {
		return nil, fmt.Errorf("connections: %w", err)
	}
	if err := s.others(ctx, c, names); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *State) connections(ctx context.Context, c *Client, names map[string]string) error {
	rows, err := pages[connectionRow](ctx, c, "/connections", "connections")
	if err != nil {
		return err
	}
	slices.SortFunc(rows, func(a, b connectionRow) int { return strings.Compare(a.Name, b.Name) })
	s.Connections = []Connection{}
	for _, r := range rows {
		if s.ids[kindConnection+"/"+r.Name] != "" {
			return fmt.Errorf("two connections have the name %q. Sign in as a user of one customer", r.Name)
		}
		one := Connection{Name: r.Name, Source: names[r.SourceID], Destination: names[r.DestinationID], State: state(r.Status)}
		if len(r.Limits) > 0 {
			one.Resources = plainMap(r.Limits)
		}
		var mode Mode
		if err := c.Do(ctx, http.MethodGet, "/capture/connections/"+r.ID+"/mode", nil, &mode); err != nil {
			return fmt.Errorf("%s: %w", r.Name, err)
		}
		if mode != (Mode{Copy: "follow", OnBreakingChange: "continue"}) {
			one.Mode = &mode
		}
		for page := 1; ; page++ {
			var part []streamRow
			if err := c.Do(ctx, http.MethodGet, fmt.Sprintf("/connections/%s/streams?page=%d&page_size=%d", r.ID, page, pageSize), nil, &part); err != nil {
				return fmt.Errorf("%s: %w", r.Name, err)
			}
			for _, t := range part {
				s.tables[fmt.Sprintf("%s/%d", r.ID, len(one.Tables))] = t.ID
				one.Tables = append(one.Tables, Table{Schema: t.Schema, Table: t.Table, ToSchema: t.ToSchema, ToTable: t.ToTable, Keys: t.Keys,
					Cursor: t.Cursor, Columns: t.Columns, Rename: noSame(t.Rename), Steps: steps(t.Steps), Off: !t.Enabled})
			}
			if len(part) < pageSize {
				break
			}
		}
		s.ids[kindConnection+"/"+r.Name], names[r.ID], s.status[r.Name] = r.ID, r.Name, r.Status
		s.Connections = append(s.Connections, one)
	}
	return nil
}

func state(status string) string {
	switch status {
	case "draft":
		return Draft
	case "active", "completed": // a copy that was made once is done
		return Running
	}
	return Paused
}

func noSame(m map[string]string) map[string]string {
	m = maps.Clone(m)
	maps.DeleteFunc(m, func(k, v string) bool { return k == v })
	if len(m) == 0 {
		return nil
	}
	return m
}

// steps without any step are the same as none.
func steps(m map[string]any) map[string]any {
	if list, ok := m["transforms"].([]any); len(m) == 0 || len(m) == 1 && ok && len(list) == 0 {
		return nil
	}
	return plainMap(m)
}

func (s *State) others(ctx context.Context, c *Client, names map[string]string) error {
	get := func(path, what string, out any) error {
		if err := c.Do(ctx, http.MethodGet, path, nil, out); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		return nil
	}
	if err := get("/platform/modules", "modules", &s.Modules); err != nil {
		return err
	}
	for i := range s.Modules {
		s.Modules[i].Options = plainMap(s.Modules[i].Options)
	}
	var policies []struct {
		ID string `json:"policy_id"`
		Policy
	}
	if err := get("/platform/policies", "policies", &policies); err != nil {
		return err
	}
	s.Policies = []Policy{}
	for _, p := range policies {
		p.Scope, p.Rule = noEmpty(p.Scope), plainMap(p.Rule)
		s.Policies, s.ids[kindPolicy+"/"+p.Module+"/"+p.Name] = append(s.Policies, p.Policy), p.ID
	}
	var rules []struct {
		TableRule
		ConnectionID  string `json:"connection_id"`
		DestinationID string `json:"destination_id"`
	}
	if err := get("/platform/table-rules", "table rules", &rules); err != nil {
		return err
	}
	s.TableRules = []TableRule{}
	for _, r := range rules {
		r.Upkeep = plainMap(r.Upkeep)
		r.Connection, r.Destination = names[r.ConnectionID], names[r.DestinationID]
		if r.ConnectionID != "" && r.Connection == "" || r.DestinationID != "" && r.Destination == "" {
			continue // of something that was deleted
		}
		s.TableRules = append(s.TableRules, r.TableRule)
	}
	if err := get("/platform/tags?confirmed=true", "column tags", &s.Tags); err != nil {
		return err
	}
	var plans []struct {
		ID         string         `json:"proof_schedule_id"`
		Connection string         `json:"connection_name"`
		Table      string         `json:"table_ref"`
		Options    map[string]any `json:"options"`
		Every      int            `json:"every_hours"`
		Enabled    bool           `json:"enabled"`
	}
	if err := get("/proofs/schedules", "comparisons", &plans); IsStatus(err, http.StatusConflict) {
		s.noComparisons = err.Error() // their module is off
		return nil
	} else if err != nil {
		return err
	}
	s.Comparisons = []Comparison{}
	for _, p := range plans {
		one := Comparison{Connection: p.Connection, Table: p.Table, EveryHours: p.Every, Off: !p.Enabled}
		one.Repair, _ = p.Options["repair"].(bool)
		if recent, ok := p.Options["recent"].(map[string]any); ok {
			one.Recent = plainMap(recent)
		}
		if other, ok := p.Options["other"].(map[string]any); ok {
			one.Other = noEmpty(other)
			one.Other["destination"] = names[str(other["destination_id"])]
			delete(one.Other, "destination_id")
		}
		s.ids[kindComparison+"/"+one.key()] = p.ID
		s.Comparisons = append(s.Comparisons, one)
	}
	return nil
}

func noEmpty(m map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		if !empty(v) {
			out[k] = plain(v)
		}
	}
	return out
}

func (c Comparison) key() string { return c.Connection + "/" + c.Table + variant(c) }

func variant(c Comparison) string {
	out := ""
	if len(c.Recent) > 0 {
		out += "/recent"
	}
	if len(c.Other) > 0 {
		out += "/" + str(c.Other["table"])
	}
	return out
}

// key of a rule is its table: there is one for each.
func (r TableRule) key() string { return r.Table }
