package salesforce

import (
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"

	"dcraft/platform/internal/connect/appkit"
)

// plan says how to find out who may see the records of an object.
type plan struct {
	why       string // not empty: it cannot be found out, so nobody sees the records
	public    bool   // every internal user with the right to read the object sees all records
	share     string // the table of shares
	of, level string // its fields: the record and what the share gives
	by        string // the field of a record that holds the ID used in the table of shares
	object    string // where by is not Id: the object it leads to
	bosses    bool   // people above in the role hierarchy see what is below
}

func (p plan) mark() string {
	h := fnv.New64a()
	fmt.Fprintf(h, "%+v", p)
	return fmt.Sprintf("%x", h.Sum64())
}

const (
	tooMany       = 2_000_000 // shares of one object held in memory
	tooManyShares = "this object has more than 2000000 shares, which is more than this source can hold"
)

func (o *object) shareName() string {
	if n, custom := strings.CutSuffix(o.name, "__c"); custom {
		return n + "__Share"
	}
	return o.name + "Share"
}

// sharing makes the plan of every object.
func (g *source) sharing(ctx context.Context, objects []*object) (map[string]plan, error) {
	names := map[string]bool{}
	for _, o := range objects {
		names[o.name] = true
		if o.above != "" {
			names[o.above] = true
		}
	}
	models := map[string]string{}
	all := make([]string, 0, len(names))
	for n := range names {
		all = append(all, "'"+n+"'")
	}
	slices.Sort(all)
	for part := range slices.Chunk(all, 50) {
		err := g.query(ctx, "query", "SELECT QualifiedApiName, InternalSharingModel FROM EntityDefinition WHERE QualifiedApiName IN ("+strings.Join(part, ",")+")",
			func(rows []record) error {
				for _, r := range rows {
					models[r["QualifiedApiName"]] = r["InternalSharingModel"]
				}
				return nil
			})
		if err != nil {
			return nil, fmt.Errorf("the sharing models cannot be read: %w", err)
		}
	}
	limited, err := g.restricted(ctx)
	if err != nil && !appkit.Lasting(err) {
		return nil, err
	}
	out := map[string]plan{}
	for _, o := range objects {
		p := planOf(o, models)
		switch {
		case err != nil:
			p = plan{why: "this login cannot read whether restriction rules hide records (it needs \"Manage Sharing\" and \"View Setup and Configuration\")"}
		case limited[o.name] || p.by != "Id" && limited[p.object]:
			p = plan{why: "a restriction rule hides records of this object, and Salesforce does not tell which"}
		}
		out[o.name] = p
	}
	return out, nil
}

// restricted lists the objects with an active restriction rule. Scoping rules only change what
// is shown first, not what may be seen.
func (g *source) restricted(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	var rules []record
	const tooling = version + "/tooling/query?q=SELECT+Id,TargetEntity,EnforcementType+FROM+RestrictionRule"
	if err := g.pages(ctx, &question{address: tooling}, func(page []record) error { rules = append(rules, page...); return nil }); err != nil {
		return nil, err
	}
	for _, r := range rules {
		if r["EnforcementType"] == "Scoping" || !isID(r["Id"]) {
			continue
		}
		active := true
		if err := g.pages(ctx, &question{address: version + "/tooling/query?q=SELECT+Id,IsActive+FROM+RestrictionRule+WHERE+Id='" + r["Id"] + "'"}, func(page []record) error {
			active = page[0]["IsActive"] != "false"
			return nil
		}); err != nil {
			return nil, err
		}
		if active {
			out[r["TargetEntity"]] = true
		}
	}
	return out, nil
}

func planOf(o *object, models map[string]string) plan {
	switch m := models[o.name]; m {
	case "Read", "Edit", "ReadWrite", "ReadEditTransfer", "ReadWriteTransfer", "All", "FullAccess":
		return plan{public: true}
	case "None", "Private":
		if !o.shares {
			return plan{why: "Salesforce does not tell who may see the records of this object"}
		}
		p := shareTable(o.name)
		p.by = "Id"
		return p
	case "ControlledByParent":
		if o.master == "" || o.types[o.master].Name == "" {
			return plan{why: "the record that controls these records is not known"}
		}
		switch models[o.above] {
		case "None", "Private":
			p := shareTable(o.above)
			p.by, p.object = o.master, o.above
			return p
		case "Read", "Edit", "ReadWrite", "ReadEditTransfer", "ReadWriteTransfer", "All", "FullAccess":
			// A record without a parent is private, so the parent must be looked at.
			return plan{public: true, by: o.master, object: o.above}
		}
		return plan{why: "these records are controlled through more than one level"}
	}
	return plan{why: "the sharing model of this object is not known"}
}

func shareTable(object string) plan {
	if n, custom := strings.CutSuffix(object, "__c"); custom {
		// Whether people above see records of a custom object is a setting that cannot be read.
		return plan{share: n + "__Share", of: "ParentId", level: "AccessLevel"}
	}
	return plan{share: object + "Share", of: object + "Id", level: object + "AccessLevel", bosses: true}
}

func (g *source) name(kind, id string) string { return "salesforce/" + g.org + "/" + kind + "/" + id }

func (g *source) internal() string { return "salesforce/" + g.org + "/internal" }

// readers translates who a share is for.
func (r *reader) readers(p plan, who string) []string {
	if !isID(who) {
		return nil
	}
	switch who[:3] {
	case "005":
		out := []string{r.name("user", who)}
		if role := r.who.roles[who]; p.bosses && role != "" {
			out = append(out, r.name("above-role", role))
		}
		return out
	case "00G":
		if p.bosses {
			return []string{r.name("group", who), r.name("group-above", who)}
		}
		return []string{r.name("group", who)}
	}
	return nil
}

// access is the row for one record. by is the ID that its shares hang on, who has them.
// It names "everybody while the object is public" also when it is private now: principals says
// whether anybody matches that, so a change of the sharing model acts at once.
func (r *reader) access(o *object, p plan, id, by string, who []string) appkit.Access {
	a := appkit.Access{Table: o.name, ID: id, State: appkit.Known, LimitedTo: []string{r.name("object", o.name+"/read")}}
	if p.why != "" {
		a = appkit.Hidden(p.why)
		a.Table, a.ID = o.name, id
		return a
	}
	a.Readers = []string{r.name("object", o.name+"/all")}
	if p.by == "" || by != "" { // a record without the one that controls it is private
		a.Readers = append(a.Readers, r.name("object", o.name+"/public"))
	}
	if !p.public {
		for _, one := range who {
			a.Readers = append(a.Readers, r.readers(p, one)...)
		}
	}
	return a
}

func (r *reader) sendAccess(ctx context.Context, a appkit.Access) error {
	h := fnv.New64a()
	slices.Sort(a.Readers)
	fmt.Fprintln(h, slices.Compact(a.Readers), a.LimitedTo, a.State, a.Note)
	sum := h.Sum64()
	if r.st.Load == nil {
		if old, ok := r.sums[a.ID]; ok && old == sum {
			return nil
		}
	}
	if err := r.out.PutAccess(ctx, a); err != nil {
		return err
	}
	if r.st.Load == nil { // during a load, connections that were loaded before did not get this row
		r.sums[a.ID] = sum
	}
	return nil
}

func (p plan) fields() []string {
	if p.by == "" || p.by == "Id" {
		return []string{"Id"}
	}
	return []string{"Id", p.by}
}

// giver is the user or group that a share gives something to, or "" when it gives nothing.
func (p plan) giver(s record) string {
	if l := s[p.level]; l == "" || l == "None" || !isID(s["UserOrGroupId"]) {
		return ""
	}
	return s["UserOrGroupId"]
}
