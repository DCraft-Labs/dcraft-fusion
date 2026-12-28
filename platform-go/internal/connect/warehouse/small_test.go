package warehouse

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"dcraft/platform/internal/connect"
)

func TestSmallIsLikeUnscaled(t *testing.T) {
	texts := []string{"", "-", ".", "-.", "1.", ".5", "-.5", "+1", "--1", "1-", "1.2.3", "0", "-0", "00012", "1e2", " 1", "99.99", "100", "-100", "0.001", "0.010",
		"999999999999999999", "9999999999999999999", "123456789012345678.1", "0.123456789012345678", "0.1234567890123456789"}
	for range 20_000 {
		digits := fmt.Sprint(rand.Int64N(tens[1+rand.IntN(18)]))
		at := rand.IntN(len(digits) + 1)
		texts = append(texts, strings.Repeat("-", rand.IntN(2))+digits[:at]+strings.Repeat(".", rand.IntN(2))+digits[at:])
	}
	used := 0
	for _, text := range texts {
		p := 1 + rand.IntN(38)
		s := rand.IntN(p + 1)
		n, ok := Small(text, p, s)
		if !ok {
			continue
		}
		used++
		if want, err := slowly(text, p, s); err != nil || !want.IsInt64() || want.Int64() != n {
			t.Fatalf("%q as decimal(%d, %d): %d, but %v %v", text, p, s, n, want, err)
		}
	}
	if used < 5000 {
		t.Errorf("only %d of %d were read", used, len(texts))
	}
	if n, ok := Small("-12.5", 12, 2); !ok || n != -1250 {
		t.Error(n, ok)
	}
}

// Many rows are looked at on several processors. The result is the same as one by one.
func TestFitManyRows(t *testing.T) {
	target := &connect.Target{Schema: "s", Name: "t", Keys: []string{"id"}, Columns: []connect.Column{{Name: "id", Type: connect.Int}, {Name: "x", Type: connect.String}, {Name: connect.Misfits, Type: connect.String}}}
	l := Limits{Text: 30}
	rows := make([]connect.Row, 5000)
	for i := range rows {
		rows[i] = connect.Row{Key: []any{int64(i)}, Values: []any{int64(i), strings.Repeat("x", i%40), nil}}
	}
	rows = append(rows, connect.Row{Key: []any{int64(1)}, Delete: true})
	got, err := l.Fit(target, rows)
	if err == nil {
		t.Fatal("31 to 39 letters fit nowhere, also not in "+connect.Misfits, len(got))
	}
	for i := range rows[:5000] {
		rows[i].Values[1] = strings.Repeat("x", i%31)
	}
	rows[4000].Key[0], rows[100].Key[0] = int64(1)<<40, nil
	if _, err := l.Fit(target, rows); err == nil || !strings.Contains(err.Error(), "key column id") {
		t.Fatal(err)
	}
	rows[4000].Key[0], rows[100].Key[0] = int64(4000), int64(100)
	rows[777].Values[0] = int64(1) << 40
	before := slices.Clone(rows[777].Values)
	if got, err = l.Fit(target, rows); err != nil || len(got) != len(rows) {
		t.Fatal(err)
	}
	for i := range got {
		if i == 777 {
			if got[i].Values[0] != nil || got[i].Values[2] != `{"id":1099511627776}` || !slices.Equal(rows[i].Values, before) {
				t.Error(got[i], rows[i])
			}
		} else if !slices.Equal(got[i].Values, rows[i].Values) || got[i].Delete != rows[i].Delete || got[i].Key[0] != rows[i].Key[0] {
			t.Fatal(i, got[i], rows[i])
		}
	}
}
