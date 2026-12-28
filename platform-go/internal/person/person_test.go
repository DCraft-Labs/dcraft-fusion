package person

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"slices"
	"testing"
)

// The table is shared by everything that recognises a person: see the comment of the package.
func TestSpellings(t *testing.T) {
	raw, err := os.ReadFile("testdata/spellings.json")
	if err != nil {
		t.Fatal(err)
	}
	var all []struct {
		Why, Type, Person string
		Value             json.RawMessage
		Same              bool
	}
	if err := json.Unmarshal(raw, &all); err != nil || len(all) < 40 {
		t.Fatal(len(all), err)
	}
	for _, c := range all {
		text := string(c.Value)
		_ = json.Unmarshal(c.Value, &text)
		var got []string
		switch c.Type {
		case "string":
			got = Text(text)
		case "binary":
			b, err := base64.StdEncoding.DecodeString(text)
			if err != nil {
				t.Fatal(err)
			}
			got = Bytes(b)
		default:
			got = Number(text)
		}
		if slices.Contains(got, Normal(c.Person)) != c.Same {
			t.Errorf("%s: %q, asked for %q, want %v", c.Why, got, Normal(c.Person), c.Same)
		}
	}
}

func TestPlainNumber(t *testing.T) {
	for in, want := range map[string]string{"7": "7", "7.0": "7", "+007.10": "7.1", "-0.0": "0", "1e3": "1000", "1.5E-3": "0.0015", "12e-1": "1.2", "0": "0",
		"100": "100", "1.": "1", ".5": "", "": "", "-": "", "+-7": "", "1e999": "", "0x7": "", "nan": "", "7 ": "", "1e": "", "1.2.3": ""} {
		if got, ok := PlainNumber(in); got != want || ok != (want != "") {
			t.Errorf("%q gives %q, %v", in, got, ok)
		}
	}
}
