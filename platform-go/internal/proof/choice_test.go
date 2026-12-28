package proof

import (
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
)

func fieldsNamed(names ...string) (out []arrow.Field) {
	for _, n := range names {
		out = append(out, arrow.Field{Name: n, Type: arrow.BinaryTypes.String})
	}
	return out
}

// Columns that are left out on purpose are named as such, and renamed ones are compared with their source column.
func TestPlanKnowsTheChoiceOfColumns(t *testing.T) {
	source := []sourceColumn{{name: "id"}, {name: "mail"}, {name: "ssn"}, {name: "city"}, {name: "later"}}
	c := &choice{Columns: []string{"id", "mail", "city"}, Renames: map[string]string{"mail": "email"}}
	// ssn and mail are in the lake from an earlier choice; city never arrived
	p, err := newPlan(fieldsNamed("id", "email", "mail", "ssn"), source, []string{"id"}, nil, c)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(p.names(), ","); got != "id,email" || p.columns[1].src.name != "mail" {
		t.Fatalf("compared %s, email with %s", got, p.columns[1].src.name)
	}
	why := map[string]string{}
	for _, s := range p.skipped {
		if why[s.Column] != "" {
			t.Fatalf("%s is reported twice", s.Column)
		}
		why[s.Column] = s.Reason
	}
	want := map[string]string{"mail": leftOut, "ssn": leftOut, "later": leftOut, "city": "the lake has no such column"}
	if len(why) != len(want) {
		t.Fatalf("skipped %v", why)
	}
	for column, reason := range want {
		if why[column] != reason {
			t.Fatalf("%s: %q, want %q", column, why[column], reason)
		}
	}
}

func TestNoChoiceComparesEverything(t *testing.T) {
	p, err := newPlan(fieldsNamed("id", "mail"), []sourceColumn{{name: "id"}, {name: "mail"}}, []string{"id"}, nil, nil)
	if err != nil || len(p.columns) != 2 || len(p.skipped) != 0 {
		t.Fatalf("%v %+v", err, p)
	}
}
