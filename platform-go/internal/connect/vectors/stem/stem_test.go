package stem

import "testing"

func TestForms(t *testing.T) {
	for _, same := range [][]string{{"rechnung", "rechnungen"}, {"haus", "häuser", "hauses", "häusern", "haeuser"}, {"straße", "strassen", "straßen"},
		{"kündigung", "kündigungen"}, {"möglich", "möglichkeit", "möglichkeiten"}, {"lehrerin", "lehrerinnen"}} {
		for _, w := range same {
			if German(w) != German(same[0]) {
				t.Errorf("%s is %s, but %s is %s", w, German(w), same[0], German(same[0]))
			}
		}
	}
	for _, same := range [][]string{{"invoice", "invoices", "invoiced", "invoicing"}, {"party", "parties"}, {"negotiate", "negotiation", "negotiating"},
		{"hop", "hopped", "hopping"}, {"organize", "organization"}, {"die", "dying"}} {
		for _, w := range same {
			if English(w) != English(same[0]) {
				t.Errorf("%s is %s, but %s is %s", w, English(w), same[0], English(same[0]))
			}
		}
	}
	if English("news") == English("new") || German("frei") == German("frage") {
		t.Error("different words became one")
	}
	for _, odd := range []string{"", "a", "é", "x1", "ß", "ä", "日本", "eee", "yyy", "\xff"} { // must not stop anything
		_, _ = English(odd), German(odd)
	}
}
