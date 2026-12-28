package vectors

import (
	"slices"
	"testing"
)

func TestSmallWords(t *testing.T) {
	both := []string{"german", "english"}
	for question, want := range map[string]string{"Wo ist die Rechnung?": "Rechnung?", "what is the total of AB-1234": "total AB-1234", "die der das": "die der das", "": ""} {
		if got := asked(question, both); got != want {
			t.Errorf("%q became %q, not %q", question, got, want)
		}
		if got := asked(question, nil); got != question {
			t.Errorf("without word forms %q became %q", question, got)
		}
	}
}

// What stores hold was made with these numbers. Another way to count would make old pieces unfindable.
func TestNumbersOfWordsStay(t *testing.T) {
	got := Weigh("Die Rechnung, die RECHNUNG", nil, 0)
	if !slices.Equal(got.Indices, []uint32{number("die"), number("rechnung")}) && !slices.Equal(got.Indices, []uint32{number("rechnung"), number("die")}) || number("rechnung") != 1356544797 {
		t.Fatalf("%+v %d", got, number("rechnung"))
	}
	forms := Weigh("Die Rechnungen", []string{"german"}, 0)
	if len(forms.Indices) != 2 || !slices.Contains(forms.Indices, number("german:rechnung")) || !slices.Contains(forms.Indices, number("rechnungen")) {
		t.Fatalf("with word forms: %+v", forms)
	}
	if cut := Weigh("a b c d e e e", nil, 2); len(cut.Indices) != 2 || !slices.Contains(cut.Indices, number("e")) {
		t.Fatalf("the most used words: %+v", cut)
	}
	if none := Weigh("die der", []string{"german"}, 0); len(none.Indices) != 0 {
		t.Fatalf("only small words: %+v", none)
	}
}
