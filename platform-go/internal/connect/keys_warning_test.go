package connect

import (
	"strings"
	"testing"
)

func TestOtherKeysThanTheSource(t *testing.T) {
	for _, c := range []struct {
		chosen, own string
		same        bool
	}{{"id", "id", true}, {"b,a", "a,b", true}, {"id", "", true}, {"id", "_file,_row", false}, {"a", "a,b", false}, {"a,b", "a", false}} {
		own := strings.FieldsFunc(c.own, func(r rune) bool { return r == ',' })
		if got := sameNames(strings.Split(c.chosen, ","), own); got != c.same {
			t.Errorf("%s and %s: %v", c.chosen, c.own, got)
		}
	}
	text := otherKeys([]string{"id"}, []string{"_file", "_row"})
	if !strings.Contains(text, "apart by id,") || !strings.Contains(text, "by _file, _row.") {
		t.Error(text)
	}
}
