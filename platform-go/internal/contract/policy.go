package contract

import (
	"encoding/json"
	"time"
)

// Modules that decide on queries.
const (
	ModuleCost      = "cost"
	ModuleAccess    = "access"
	ModuleResidency = "residency"
)

// Policy modes.
const (
	ModeOff     = "off"
	ModeWatch   = "watch"
	ModeEnforce = "enforce"
)

// Effect is what a rule does. A larger value is stricter.
type Effect int

const (
	Allow Effect = iota
	Mask
	Filter
	Deny
)

func (e Effect) String() string { return [...]string{"allow", "mask", "filter", "deny"}[e] }

// Table is a table a query reads. Columns is nil when the caller could not tell: treat as all.
type Table struct {
	Ref     string   `json:"ref"` // lower-case schema.table
	Columns []string `json:"columns"`
}

// Question is asked before a query or tool call runs.
type Question struct {
	Who        string         `json:"who"`          // subject from the verified token
	OnBehalfOf string         `json:"on_behalf_of"` // person behind an agent, if known
	Roles      []string       `json:"roles"`
	Action     string         `json:"action"` // query | tool
	Engine     string         `json:"engine"`
	SQL        string         `json:"sql,omitempty"`
	Tables     []Table        `json:"tables"`
	Tool       string         `json:"tool,omitempty"` // server/tool
	Args       map[string]any `json:"args,omitempty"`
	Region     string         `json:"destination_region"`
	// Place is the engine itself when several have one type, such as "trino-eu". Empty: Engine names it.
	Place string `json:"place,omitempty"`
}

// ColumnMask and RowFilter change a query instead of blocking it.
type ColumnMask struct {
	Table  string `json:"table"`
	Column string `json:"column"`
	Type   string `json:"type"`
}

type RowFilter struct {
	Table      string `json:"table"`
	Expression string `json:"expression"`
}

// Finding is what one policy says about one question.
type Finding struct {
	Effect   Effect
	Masks    []ColumnMask
	Filters  []RowFilter
	Reason   string
	Bytes    int64
	USD      float64
	PolicyID string // filled in by the engine
	Version  int
	Module   string
	Mode     string
}

// Answer is the combined result. Decision holds only what is enforced; Watched lists what
// watch-mode policies would have done.
type Answer struct {
	Decision string       `json:"decision"`
	Masks    []ColumnMask `json:"masks,omitempty"`
	Filters  []RowFilter  `json:"row_filters,omitempty"`
	Reason   string       `json:"reason,omitempty"`
	Policy   string       `json:"policy,omitempty"` // id@version
	Watched  []Watched    `json:"watched,omitempty"`
}

type Watched struct {
	Decision string `json:"decision"`
	Policy   string `json:"policy"`
	Reason   string `json:"reason"`
}

// Bundle is what the control plane sends to the policy service.
type Bundle struct {
	ETag     string   `json:"etag"`
	BankID   *string  `json:"bank_id"`
	Policies []Policy `json:"policies"`
	// Options holds the settings of each module that is switched on, as the console saved them.
	Options map[string]json.RawMessage `json:"options"`
	Tables  map[string]TableInfo       `json:"tables"`
	Users   []User                     `json:"users"`
	Agents  []Agent                    `json:"agents"`
	// DisabledAgents are the subjects of agents that were switched off. They are apart from Agents,
	// so that an older policy service does not take them for active ones.
	DisabledAgents []string `json:"disabled_agents"`
	// Directory is null when no directory such as Okta or Entra is in use.
	Directory *Directory `json:"directory"`
	// Tools holds what a person said about the tools seen so far, by "<server>/<tool>". Only while they are checked.
	Tools map[string]ToolPin `json:"tools"`
	// TableRegions says where tables are stored, by "schema.table". Only while queries are routed by region.
	TableRegions map[string][]string `json:"table_regions"`
}

// ToolPin is the definition of a tool that may be used, as a hash, and the last other one that was seen.
type ToolPin struct {
	State    string `json:"state"` // approved | waiting | refused
	Approved string `json:"approved"`
	Seen     string `json:"seen"`
}

// Directory says who is in which group. While there is one, the groups in a person's token do
// not count.
type Directory struct {
	People map[string][]string `json:"people"` // address -> groups, all in lower case
}

type Policy struct {
	ID      string `json:"id"`
	Version int    `json:"version"`
	Module  string `json:"module"`
	Name    string `json:"name"`
	Mode    string `json:"mode"`
	Scope   Scope  `json:"scope"`
	Rule    Rule   `json:"rule"`
}

type Scope struct {
	Subjects []string `json:"subjects"`
	Tables   []string `json:"tables"`
	Tools    []string `json:"tools"`
	Engines  []string `json:"engines"`
}

// Rule joins the three rule shapes of app/schemas/platform.py; each module reads its own fields.
type Rule struct {
	// cost
	MaxBytesPerQuery         *int64   `json:"max_bytes_per_query"`
	MaxUSDPerQuery           *float64 `json:"max_usd_per_query"`
	DailyUSDBudget           *float64 `json:"daily_usd_budget"`
	RequireFilterOverBytes   *int64   `json:"require_filter_over_bytes"`
	BlockSelectStarOverBytes *int64   `json:"block_select_star_over_bytes"`
	MonthlyUSDBudget         *float64 `json:"monthly_usd_budget"`
	BudgetShared             bool     `json:"budget_shared"` // one budget for everyone the rule covers
	MaxRepeats               *int     `json:"max_repeats"`   // runs of nearly the same query by one caller
	RepeatMinutes            int      `json:"repeat_minutes"`
	BlockUnsure              bool     `json:"block_unsure"` // judge by the most a query could read
	// access and residency
	Effect         string   `json:"effect"`
	Tags           []string `json:"tags"`
	Columns        []string `json:"columns"`
	MaskType       string   `json:"mask_type"`
	RowFilter      string   `json:"row_filter"`
	AllowedRegions []string `json:"allowed_regions"` // names, "country:<code>" or "area:<name>"
	PauseRunning   bool     `json:"pause_running"`   // residency: stop connections that break the rule
}

type TableInfo struct {
	Region string              `json:"region"`
	Tags   map[string][]string `json:"tags"` // column -> tags; an absent column was never checked
	Stats  *TableStats         `json:"stats"`
}

type TableStats struct {
	Rows             *int64           `json:"rows"`
	Bytes            *int64           `json:"bytes"`
	ColumnBytes      map[string]int64 `json:"column_bytes"`
	PartitionColumns []string         `json:"partition_columns"`
	MeasuredAt       time.Time        `json:"measured_at"`
}

type User struct {
	ID       string   `json:"id"`
	Username string   `json:"username"`
	Email    string   `json:"email"`
	Roles    []string `json:"roles"`
}

type Agent struct {
	ID      string `json:"id"`
	Subject string `json:"subject"`
	Name    string `json:"name"`
	Owner   string `json:"owner"`
}
