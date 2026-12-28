package residency

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

// Routing sends a query to the engine in the region of its tables, and refuses one that would carry
// data of one region to an engine in another. It is off until somebody switches it on.
//
// A mask or a sum is worked out by the engine after it has read the values, so it cannot be a reason to
// read a table from elsewhere. What may be read from elsewhere are tables that already hold masked or
// summed data: a person names them, and every column that is read must be checked and without personal data.
type routing struct {
	of      *policy.State
	Mode    string   `json:"region_routing"` // off | watch | enforce
	Shared  []string `json:"shared_tables"`  // patterns such as "summary.*"
	Engines []struct {
		Engine string   `json:"engine"`
		Region string   `json:"region"`
		Serves []string `json:"serves"` // more regions it may read, written as in a rule
	} `json:"engines"`
}

var routings atomic.Pointer[routing]

func routingOf(s *policy.State) *routing {
	r := routings.Load()
	if r == nil || r.of != s {
		r = &routing{of: s}
		if raw := s.Options[contract.ModuleResidency]; len(raw) > 0 && json.Unmarshal(raw, r) != nil {
			r = &routing{of: s, Mode: r.Mode} // no engine and no shared table: refuse rather than guess
		}
		routings.Store(r)
	}
	return r
}

func (r *routing) on() bool { return r.Mode == contract.ModeWatch || r.Mode == contract.ModeEnforce }

// serves tells whether an engine may read tables of all these regions.
func (r *routing) serves(engine string, regions []string) bool {
	for _, e := range r.Engines {
		if !strings.EqualFold(strings.TrimSpace(e.Engine), engine) || strings.TrimSpace(e.Region) == "" {
			continue
		}
		return !slices.ContainsFunc(regions, func(region string) bool {
			return !sameRegion(e.Region, region) && !(len(e.Serves) > 0 && Allows(e.Serves, region))
		})
	}
	return false
}

func sameRegion(a, b string) bool { return plainRegion(a) == plainRegion(b) }

func plainRegion(name string) string {
	name = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), "_", "-")
	for _, cloud := range []string{"aws-", "azure-", "gcp-", "oci-"} {
		name = strings.TrimPrefix(name, cloud)
	}
	return name
}

// PlaceOf names the engine that runs a query when there may be several of one type: the group of the SQL
// gateway, such as "trino-eu". A group nobody set a region for counts as its type, as it always did,
// unless its name or the routing says that it is one of several.
func PlaceOf(s *policy.State, engine, group string) string {
	group = strings.ToLower(group)
	if group == "" || group == engine {
		return engine
	}
	if RegionOf(s, group) != "" || routingOf(s).on() || strings.HasPrefix(group, engine+"-") {
		return group
	}
	return engine
}

// Across says why this engine must not read the table, or "". enforced is false while it is only watched.
func Across(s *policy.State, place string, t contract.Table) (why string, enforced bool) {
	r := routingOf(s)
	if !r.on() {
		return "", false
	}
	enforced = r.Mode == contract.ModeEnforce
	regions := s.TableRegions[strings.ToLower(t.Ref)]
	if len(regions) == 0 {
		return "it is not known in which region " + t.Ref + " is stored", enforced
	}
	if r.serves(place, regions) {
		return "", enforced
	}
	why = t.Ref + " is stored in " + strings.Join(regions, " and ") + ", and the engine " + place + " " + engineRegionText(s, place) +
		". A query can read tables of one region only"
	if !r.shared(t.Ref) {
		return why, enforced
	}
	if t.Columns == nil {
		return why + ". Name the columns you need: from another region only checked columns can be read", enforced
	}
	for _, c := range t.Columns {
		tags, checked := s.Tags(t.Ref, c)
		if !checked || slices.ContainsFunc(tags, func(tag string) bool { return tag != "none" }) {
			return why + ". " + t.Ref + " may be read from elsewhere, but its column " + c + " holds personal data or was never checked", enforced
		}
	}
	return "", enforced
}

func engineRegionText(s *policy.State, place string) string {
	if region := RegionOf(s, place); region != "" {
		return "runs in " + region
	}
	return "has no region set"
}

func (r *routing) shared(ref string) bool {
	return slices.ContainsFunc(r.Shared, func(p string) bool { return strings.TrimSpace(p) != "" && policy.Match(strings.TrimSpace(p), ref) })
}

// Choose returns the first engine that may read all tables, apart from those that may be read from
// anywhere. It is empty when there is none, and why then says so.
func Choose(s *policy.State, engines, refs []string) (engine, why string) {
	r := routingOf(s)
	if !r.on() {
		return "", ""
	}
	where := map[string][]string{} // region -> tables
	var needed []string
	for _, ref := range refs {
		ref = strings.ToLower(ref)
		if r.shared(ref) {
			continue
		}
		regions := s.TableRegions[ref]
		if len(regions) == 0 {
			return "", "it is not known in which region " + ref + " is stored"
		}
		for _, region := range regions {
			where[region] = append(where[region], ref)
			if !slices.Contains(needed, region) {
				needed = append(needed, region)
			}
		}
	}
	if len(needed) == 0 {
		return "", ""
	}
	for _, e := range engines {
		if r.serves(strings.ToLower(e), needed) {
			return strings.ToLower(e), ""
		}
	}
	slices.Sort(needed)
	if len(needed) == 1 {
		return "", "there is no engine in " + needed[0] + ", where " + where[needed[0]][0] + " is stored"
	}
	var parts []string
	for _, region := range needed {
		parts = append(parts, where[region][0]+" is stored in "+region)
	}
	return "", strings.Join(parts, " and ") + ". Ask each region on its own, or use tables with masked or summed data that a person released for this"
}

// Engines lists the engines of one type that have a region, for a caller that only knows the type.
func Engines(s *policy.State, engine string) (out []string) {
	for _, e := range routingOf(s).Engines {
		if name := strings.ToLower(strings.TrimSpace(e.Engine)); name == engine || strings.HasPrefix(name, engine+"-") {
			out = append(out, name)
		}
	}
	return out
}

// Enforced tells whether a query over two regions is refused.
func Enforced(s *policy.State) bool { return routingOf(s).Mode == contract.ModeEnforce }

// RouteHandler tells the SQL gateway which engine gets a query. It decides nothing about access.
func RouteHandler(e *policy.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Engines []string `json:"engines"`
			Tables  []string `json:"tables"`
			Each    bool     `json:"each"` // one answer for every table, for the console
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		type choice struct {
			Engine string `json:"engine"`
			Reason string `json:"reason"`
		}
		var out struct {
			choice
			Tables map[string]choice `json:"tables,omitempty"`
		}
		if s := e.State(); s != nil && !in.Each {
			out.Engine, out.Reason = Choose(s, in.Engines, in.Tables)
		} else if s != nil {
			engines := in.Engines
			if len(engines) == 0 {
				engines = Engines(s, "trino")
			}
			out.Tables = make(map[string]choice, len(in.Tables))
			for _, ref := range in.Tables {
				engine, why := Choose(s, engines, []string{ref})
				out.Tables[ref] = choice{engine, why}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}
}
