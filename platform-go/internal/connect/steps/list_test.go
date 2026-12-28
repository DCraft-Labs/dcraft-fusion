package steps

import (
	"fmt"
	"os"
	"regexp"
	"testing"
)

// The control plane has lists of what this package can do, to refuse steps early. Every name in
// them must work here.
func TestListsOfTheControlPlane(t *testing.T) {
	raw, err := os.ReadFile("../../../../control-plane/app/connectors/steps.py")
	if err != nil {
		t.Skip("the control plane is not here")
	}
	list := func(name string) []string {
		found := regexp.MustCompile(`(?s)\n` + name + ` = frozenset\(\{(.*?)\}\)`).FindSubmatch(raw)
		if found == nil {
			t.Fatalf("there is no list %s", name)
		}
		var out []string
		for _, m := range regexp.MustCompile(`"([^"]+)"`).FindAllSubmatch(found[1], -1) {
			out = append(out, string(m[1]))
		}
		return out
	}
	works := func(step string) {
		t.Helper()
		if _, err := compile(t, step); err != nil {
			t.Errorf("%s: %v", step, err)
		}
	}
	types := list("STEP_TYPES")
	refusing := 2 // json_flatten_child and udf, which only give a better message
	if len(types) != len(builders)-refusing {
		t.Errorf("%d kinds of steps are listed, there are %d", len(types), len(builders)-refusing)
	}
	for _, kind := range types {
		if builders[kind] == nil {
			t.Errorf("the step %s does not exist", kind)
		}
	}
	casts := list("CAST_TYPES")
	if len(casts) != len(named) {
		t.Errorf("%d types are listed, there are %d", len(casts), len(named))
	}
	for _, name := range casts {
		works(fmt.Sprintf(`{"type":"cast","column":"mail","to_type":%q,"output_column":"o"}`, name))
	}
	for _, op := range list("TEXT_OPERATIONS") {
		works(fmt.Sprintf(`{"type":"string_op","column":"mail","operation":%q}`, op))
	}
	for _, op := range list("DATE_OPERATIONS") {
		works(fmt.Sprintf(`{"type":"date_op","column":"mail","operation":%q}`, op))
	}
	args := map[string]string{"coalesce": "mail, 'x'", "ifnull": "mail, 'x'", "nullif": "mail, 'x'", "replace": "mail, 'a', 'b'", "left": "mail, 1", "right": "mail, 1",
		"substring": "mail, 1, 2", "substr": "mail, 1, 2", "abs": "id", "round": "CAST(id AS double), 1", "floor": "CAST(id AS double)", "ceil": "CAST(id AS double)", "ceiling": "CAST(id AS double)",
		"year": "CAST(mail AS timestamp)", "month": "CAST(mail AS timestamp)", "day": "CAST(mail AS timestamp)", "hour": "CAST(mail AS timestamp)", "minute": "CAST(mail AS timestamp)"}
	for _, f := range list("FUNCTIONS") {
		arg := args[f]
		if arg == "" {
			arg = "mail"
		}
		works(fmt.Sprintf(`{"type":"expression","expression":"%s(%s)","output_column":"o"}`, f, arg))
	}
}
