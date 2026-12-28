package residency

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

const (
	maxPlaceBody = 16 << 20
	maxCopies    = 5000
)

// Place is somewhere data is kept or sent: a destination, an embedding server, a model.
type Place struct {
	Name    string   `json:"name"`    // for the reason, such as `the destination "Reports"`
	Regions []string `json:"regions"` // what was typed and what was found. Every one must be allowed
}

// Copy is one table that is written to places.
type Copy struct {
	// Refs are the names of the same table: at the destination, at the source, and in other
	// destinations. What is known about a column under one name counts for all.
	Refs []string `json:"refs"`
	// Names are what a rule may call the table. Empty means Refs. A name that another table has too
	// belongs here and not in Refs: its tags are about the other table.
	Names   []string `json:"names"`
	Columns []string `json:"columns"` // null: not known
	Places  []Place  `json:"places"`
}

// Verdict is the answer about one copy.
type Verdict struct {
	contract.Answer
	Pause bool `json:"pause"` // an enforced rule wants running copies to stop
}

// LimitsCopies reports whether a rule says where data may be stored. A rule for certain people,
// agents or engines says only who may read it from where.
func LimitsCopies(p contract.Policy) bool {
	return p.Module == contract.ModuleResidency && slices.Contains(p.Scope.Subjects, "*") && len(p.Scope.Engines) == 0
}

// MayCopy decides whether a table may be written to all its places.
func MayCopy(s *policy.State, c Copy) Verdict {
	out := Verdict{Answer: contract.Answer{Decision: contract.Allow.String()}}
	names := c.Names
	if len(names) == 0 {
		names = c.Refs
	}
	for _, p := range s.Policies {
		if !LimitsCopies(p) || !slices.ContainsFunc(names, func(r string) bool { return policy.CoversTable(p.Scope, r) }) {
			continue
		}
		reason := breaks(s, p.Rule, c)
		if reason == "" {
			continue
		}
		ref := fmt.Sprintf("%s@%d", p.ID, p.Version)
		if p.Mode != contract.ModeEnforce {
			out.Watched = append(out.Watched, contract.Watched{Decision: contract.Deny.String(), Policy: ref, Reason: reason})
			continue
		}
		out.Pause = out.Pause || p.Rule.PauseRunning
		if out.Decision != contract.Deny.String() {
			out.Decision, out.Reason, out.Policy = contract.Deny.String(), reason, ref
		}
	}
	return out
}

func breaks(s *policy.State, rule contract.Rule, c Copy) string {
	var bad []string
	for _, p := range c.Places {
		if len(p.Regions) == 0 {
			bad = append(bad, "the region of "+p.Name+" is not known")
			continue
		}
		for _, region := range p.Regions {
			if !Allows(rule.AllowedRegions, region) {
				bad = append(bad, p.Name+" is in "+region)
				break
			}
		}
	}
	if len(bad) == 0 {
		return ""
	}
	tags := rule.Tags
	if len(tags) == 0 {
		tags = []string{"personal"}
	}
	hit := access.MatchCopies(s, tags, c.Refs, c.Columns)
	if hit.Empty() {
		return ""
	}
	name := "the table"
	if all := slices.Concat(c.Names, c.Refs); len(all) > 0 {
		name = all[0]
	}
	return strings.Join(bad, " and ") + ", allowed: " + strings.Join(rule.AllowedRegions, ", ") + ". " + name + ": " + hit.Reason()
}

// CountriesHandler says in which country each region is; "" when it is not known.
func CountriesHandler(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Regions []string `json:"regions"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	out := make(map[string]string, len(in.Regions))
	for _, region := range in.Regions {
		out[region] = Country(region)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"countries": out})
}

// AllowedHandler says for each region whether the patterns of a rule allow it. "" is allowed by nothing.
func AllowedHandler(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Patterns []string `json:"patterns"`
		Regions  []string `json:"regions"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	out := make(map[string]bool, len(in.Regions))
	for _, region := range in.Regions {
		out[region] = Allows(in.Patterns, region)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"allowed": out})
}

// PlacesHandler answers the control plane's questions about copies. It records nothing.
func PlacesHandler(e *policy.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			BankID *string `json:"bank_id"`
			Copies []Copy  `json:"copies"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPlaceBody)).Decode(&in); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		s := access.StateFor(w, e, in.BankID)
		if s == nil {
			return
		}
		if len(in.Copies) > maxCopies {
			http.Error(w, "too many questions", http.StatusRequestEntityTooLarge)
			return
		}
		answers := make([]Verdict, 0, len(in.Copies))
		for _, c := range in.Copies {
			for i := range c.Refs {
				c.Refs[i] = strings.ToLower(c.Refs[i])
			}
			answers = append(answers, MayCopy(s, c))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"etag": s.ETag, "answers": answers})
	}
}
