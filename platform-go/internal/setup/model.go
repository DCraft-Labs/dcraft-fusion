package setup

// System is a source or a destination. A secret in Settings is a reference to an environment
// variable, ${NAME}, never the value.
type System struct {
	Name     string         `yaml:"name" json:"name"`
	Type     string         `yaml:"type" json:"type"`
	Settings map[string]any `yaml:"settings,omitempty" json:"settings,omitempty"`
}

// States of a connection in a file. An empty one leaves it as it is.
const (
	Running = "running"
	Paused  = "paused"
	Draft   = "draft"
)

type Connection struct {
	Name        string         `yaml:"name" json:"name"`
	Source      string         `yaml:"source" json:"source"`
	Destination string         `yaml:"destination" json:"destination"`
	State       string         `yaml:"state,omitempty" json:"state,omitempty"`
	Mode        *Mode          `yaml:"mode,omitempty" json:"mode,omitempty"`
	Resources   map[string]any `yaml:"resources,omitempty" json:"resources,omitempty"`
	Tables      []Table        `yaml:"tables,omitempty" json:"tables,omitempty"`
}

type Mode struct {
	Copy             string `yaml:"copy" json:"copy_mode"` // follow, once or changes
	RepeatMinutes    int    `yaml:"repeat_minutes,omitempty" json:"repeat_minutes,omitempty"`
	OnBreakingChange string `yaml:"on_breaking_change,omitempty" json:"on_breaking_change,omitempty"`
}

type Table struct {
	Schema   string            `yaml:"schema,omitempty" json:"schema,omitempty"`
	Table    string            `yaml:"table" json:"table"`
	ToSchema string            `yaml:"to_schema,omitempty" json:"to_schema,omitempty"`
	ToTable  string            `yaml:"to_table,omitempty" json:"to_table,omitempty"`
	Keys     []string          `yaml:"keys,omitempty" json:"keys,omitempty"`
	Cursor   string            `yaml:"cursor,omitempty" json:"cursor,omitempty"`
	Columns  []string          `yaml:"columns,omitempty" json:"columns,omitempty"` // empty: all
	Rename   map[string]string `yaml:"rename,omitempty" json:"rename,omitempty"`
	Steps    map[string]any    `yaml:"steps,omitempty" json:"steps,omitempty"`
	Off      bool              `yaml:"off,omitempty" json:"off,omitempty"`
}

func (t Table) Source() string {
	if t.Schema == "" {
		return t.Table
	}
	return t.Schema + "." + t.Table
}

type Module struct {
	Module  string         `yaml:"module" json:"module"`
	Enabled bool           `yaml:"enabled" json:"enabled"`
	Options map[string]any `yaml:"options,omitempty" json:"options,omitempty"`
}

type Policy struct {
	Module string         `yaml:"module" json:"module"`
	Name   string         `yaml:"name" json:"name"`
	Mode   string         `yaml:"mode" json:"mode"`
	Scope  map[string]any `yaml:"scope,omitempty" json:"scope,omitempty"`
	Rule   map[string]any `yaml:"rule" json:"rule"`
}

type TableRule struct {
	Table         string         `yaml:"table" json:"table_ref"`
	Connection    string         `yaml:"connection,omitempty" json:"connection,omitempty"`
	Destination   string         `yaml:"destination,omitempty" json:"destination,omitempty"`
	PersonKey     string         `yaml:"person_key,omitempty" json:"person_key,omitempty"`
	Region        string         `yaml:"region,omitempty" json:"region,omitempty"`
	RetentionDays int            `yaml:"retention_days,omitempty" json:"retention_days,omitempty"`
	Upkeep        map[string]any `yaml:"upkeep,omitempty" json:"upkeep,omitempty"`
}

type Tag struct {
	Table  string `yaml:"table" json:"table_ref"`
	Column string `yaml:"column" json:"column_name"`
	Tag    string `yaml:"tag" json:"tag"`
	Kind   string `yaml:"kind,omitempty" json:"kind,omitempty"`
}

type Comparison struct {
	Connection string         `yaml:"connection" json:"connection"`
	Table      string         `yaml:"table" json:"table_ref"`
	EveryHours int            `yaml:"every_hours" json:"every_hours"`
	Repair     bool           `yaml:"repair,omitempty" json:"repair,omitempty"`
	Recent     map[string]any `yaml:"recent,omitempty" json:"recent,omitempty"`
	Other      map[string]any `yaml:"other,omitempty" json:"other,omitempty"`
	Off        bool           `yaml:"off,omitempty" json:"off,omitempty"`
}

// Installation is what the files hold. A part that is nil has no file and is left alone.
type Installation struct {
	Sources      []System
	Destinations []System
	Connections  []Connection
	Modules      []Module
	Policies     []Policy
	TableRules   []TableRule
	Tags         []Tag
	Comparisons  []Comparison
}

// NotIncluded is said wherever people could think that the files hold everything.
const NotIncluded = "users, roles, customers, single sign-on, alert rules and channels, data contracts, legal holds, erasures, retention limits, directories, " +
	"AI agents and AI search, table limits, residency regions, licences and the settings of the Helm chart"
