package warehouse

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
)

func ptr(n int) *int { return &n }

func TestUnscaled(t *testing.T) {
	for text, want := range map[string]string{"19.90": "1990", "-0.05": "-5", "+7": "700", "1e2": "10000", "1.5E-1": "15", "0.000": "0",
		"0e999": "0", "12.3400": "1234", "99999.99": "9999999", "100000": "", "0.001": "", "": "", "-": "", "1.": "100", ".5": "50", "1e99999": "", "abc": "", "1-2": "", "NaN": ""} {
		got, err := Unscaled(text, 7, 2)
		if want == "" {
			if err == nil {
				t.Errorf("%q was accepted as %v", text, got)
			}
		} else if err != nil || got.String() != want {
			t.Errorf("%q is %v, %v", text, got, err)
		}
	}
}

func TestFit(t *testing.T) {
	day := func(s string) time.Time { d, _ := time.Parse("2006-01-02", s); return d }
	l := Limits{MinDate: day("1900-01-01"), MaxDate: day("2299-12-31"), MinTime: day("1900-01-01"), MaxTime: day("2262-01-01"), Precision: 38, Scale: 38, NoSpecial: true}
	target := &connect.Target{Schema: "s", Name: "t", Keys: []string{"id"}, Columns: []connect.Column{{Name: "id", Type: "long"}, {Name: "price", Type: "decimal", Precision: ptr(5), Scale: ptr(2)},
		{Name: "day", Type: "date"}, {Name: "d", Type: "double"}, {Name: connect.Misfits, Type: "string"}}}
	in := []connect.Row{
		{Key: []any{int64(1)}, Values: []any{int64(1), "19.90", day("2026-12-24"), 1.5, nil}},
		{Key: []any{int64(2)}, Values: []any{int64(2), "1000.00", day("9999-12-31"), math.NaN(), `{"other":7}`}},
		{Key: []any{int64(3)}, Delete: true}}
	out, err := l.Fit(target, in)
	if err != nil {
		t.Fatal(err)
	}
	if out[0].Values[1] != "19.90" || out[0].Values[4] != nil || !out[2].Delete {
		t.Fatalf("got %v", out)
	}
	if v := out[1].Values; v[1] != nil || v[2] != nil || v[3] != nil || v[4] != `{"d":"NaN","day":"9999-12-31","other":7,"price":"1000.00"}` {
		t.Fatalf("got %v", v)
	}
	if in[1].Values[1] != "1000.00" {
		t.Fatal("the rows that came in were changed")
	}
	target.Keys = []string{"price"}
	_, err = l.Fit(target, []connect.Row{{Key: []any{"123456"}, Delete: true}})
	if err == nil || strings.Contains(err.Error(), "123456") {
		t.Fatalf("got %v", err)
	}
}

func TestClock(t *testing.T) {
	for text, want := range map[string]int64{"00:00:00": 0, "10:15:30.5": 36930500000, "23:59:59.123456": 86399123456, "07:05": 25500000000, "24:00:00": -1, "-01:00:00": -1, "838:59:59": -1, "": -1} {
		if got, err := Clock(text); err != nil && want >= 0 || err == nil && got != want {
			t.Errorf("%q is %d, %v", text, got, err)
		}
	}
}

func TestVersionsGoUp(t *testing.T) {
	var v Versions
	first := v.Next()
	v.After(first + 1e12) // an earlier run had a clock that was ahead
	a, b := v.Next(), v.Next()
	if a <= first+1e12 || b <= a {
		t.Fatal(first, a, b)
	}
}

func TestVersionsOfAnotherClock(t *testing.T) {
	var v Versions
	v.Clock(5_000_000)
	if a, b := v.Next(), v.Next(); a < 5_000_000 || a > 6_000_000 || b <= a {
		t.Fatal(a, b)
	}
}

func TestHashes(t *testing.T) {
	h := Hashes([]string{" A@b.C ", "a@b.c", "", "x"})
	if len(h) != 2 || h[0] != Hashes([]string{"a@b.c"})[0] {
		t.Fatal(h)
	}
	if _, err := Column(&connect.Target{}, "x"); err == nil || errors.Unwrap(err) == nil {
		t.Fatal("a missing column must be an error")
	}
}
