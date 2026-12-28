package mainframe

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

func layoutOf(t *testing.T, copybook, rules string) *Layout {
	t.Helper()
	all, err := Layouts(copybook, rules, "IBM037", []string{"t"})
	if err != nil {
		t.Fatal(err)
	}
	return all["t"]
}

func read(t *testing.T, l *Layout, hexText string) string {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(hexText, " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	row, err := l.Row(b, &Tally{})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(row)
	return string(raw)
}

func TestValues(t *testing.T) {
	for _, c := range []struct{ field, bytes, want string }{
		{"PIC X(5)", "c8c5d3d3d6", `"HELLO"`},
		{"PIC X(5)", "c8c5404040", `"HE"`},
		{"PIC X(5)", "0000000000", `null`},
		{"PIC X(3)", "ffffff", `null`},
		{"PIC X(3)", "c800c5", `"H E"`},
		{"PIC ZZ9.99", "40f14bf5f0", `null`}, // one byte short: the record ends there
		{"PIC ZZ9.99", "4040f14bf5f0", `"  1.50"`},
		{"PIC 9(4)", "f0f0f4f2", `42`},
		{"PIC S9(4)", "f0f0f4d2", `-42`},
		{"PIC S9(4)", "f0f0f4c2", `42`},
		{"PIC S9(3)V99", "f0f1f2f3d4", `"-12.34"`},
		{"PIC S9(3) SIGN LEADING", "d1f2f3", `-123`},
		{"PIC S9(3) SIGN IS TRAILING SEPARATE CHARACTER", "f1f2f360", `-123`},
		{"PIC S9(3) SIGN LEADING SEPARATE", "4ef1f2f3", `123`},
		{"PIC 9(3)", "404040", `null`},
		{"PIC 9(3)", "c8c5d3", `"hex:c8c5d3"`},
		{"PIC S9(5)V99 COMP-3", "1234567c", `"12345.67"`},
		{"PIC S9(5)V99 COMP-3", "1234567d", `"-12345.67"`},
		{"PIC S9(5)V99 COMP-3", "0000000d", `"0.00"`},
		{"PIC 9(4) PACKED-DECIMAL", "01234f", `1234`},
		{"PIC S9(3) COMP-3", "4040", `null`},
		{"PIC S9(3) COMP-3", "1234", `"hex:1234"`},
		{"PIC S9(31) COMP-3", "1234567890123456789012345678901d", `"-1234567890123456789012345678901"`},
		{"PIC S9(4) COMP", "ffd6", `-42`},
		{"PIC 9(4) COMP-5", "ffff", `65535`},
		{"PIC S9(9) BINARY", "0000002a", `42`},
		{"PIC S9(7)V99 COMP-4", "ffffff85", `"-1.23"`},
		{"PIC S9(18) COMP", "8000000000000000", `-9223372036854775808`},
		{"PIC 9(18) COMP-5", "ffffffffffffffff", `"18446744073709551615"`},
		{"PIC 99PPP", "f1f2", `12000`},
		{"PIC VPP99", "f1f2", `"0.0012"`},
		{"COMP-1", "c276a000", `-118.625`},
		{"COMP-1", "00000000", `0`},
		{"COMP-2", "4110000000000000", `1`},
		{"PIC N(2) USAGE NATIONAL", "004100e4", `"Aä"`},
	} {
		l := layoutOf(t, "01 R.\n 05 F "+c.field+".", "")
		if got := read(t, l, c.bytes); got != `{"f":`+c.want+`}` {
			t.Errorf("%s of %s: got %s, want %s", c.field, c.bytes, got, c.want)
		}
	}
}

func TestPages(t *testing.T) {
	for page, want := range map[string]string{"IBM037": "¤[]", "IBM1140": "€[]", "IBM273": "¤¬|", "IBM1141": "€¬|", "IBM500": "¤¬|", "IBM1148": "€¬|"} {
		all, err := Layouts("01 A PIC X(3).", "", page, []string{"t"})
		if err != nil {
			t.Fatal(err)
		}
		if got := read(t, all["t"], "9fbabb"); got != `{"a":"`+want+`"}` {
			t.Errorf("%s: %s", page, got)
		}
	}
	if _, err := Layouts("01 A PIC X.", "", "UTF-9", []string{"t"}); err == nil {
		t.Error("an unknown code page was taken")
	}
}

// With sequence numbers, comments, text after column 72, names for values, and lines that go on.
const fixedBook = `000100* CUSTOMER MASTER                                                 V1
000200 01  CUSTOMER-REC.                                                CUST0001
000300     05  CUST-ID             PIC 9(4).                            CUST0002
000400     05  CUST-TYPE           PIC X.                               CUST0003
000500         88  IS-PERSON       VALUE 'P'.                           CUST0004
000600         88  IS-FIRM         VALUE 'F' 'G'.                       CUST0005
000700     05  DETAIL              PIC X(6).                            CUST0006
000800     05  PERSON REDEFINES DETAIL.                                 CUST0007
000900         10  BORN            PIC 9(4).                            CUST0008
001000         10  FILLER          PIC X(2).                            CUST0009
001100     05  FIRM REDEFINES DETAIL.                                   CUST0010
001200         10  STAFF           PIC S9(7)                            CUST0011
001300                             COMP-3 VALUE ZERO.                   CUST0012
001400         10  FILLER          PIC X(2).                            CUST0013
001500     05  PHONE OCCURS 2 TIMES INDEXED BY PX.                      CUST0014
001600         10  KIND            PIC X.                               CUST0015
001700         10  CODES           PIC 9 OCCURS 2.                      CUST0016
`

func TestViewsAndTables(t *testing.T) {
	l := layoutOf(t, fixedBook, "t: PERSON when CUST-TYPE = P\nt: FIRM when CUST-TYPE = 'F', 'G'")
	if l.Size() != 17 {
		t.Fatalf("the record has %d bytes, want 17", l.Size())
	}
	var names []string
	for _, c := range l.Columns() {
		names = append(names, c.Name+" "+c.Type)
	}
	if got := strings.Join(names, ","); got != "cust_id int,cust_type string,detail string,born int,staff int,phone list" {
		t.Fatal(got)
	}
	person := "f0f0f0f7 d7 f1f9f8f04040 c8f1f2 e6f3f4"
	if got := read(t, l, person); got != `{"born":1980,"cust_id":7,"cust_type":"P","detail":"1980","phone":[{"codes":[1,2],"kind":"H"},{"codes":[3,4],"kind":"W"}],"staff":null}` {
		t.Error(got)
	}
	firm := "f0f0f0f8 c6 0000120c4040 404040 404040"
	if got := read(t, l, firm); got != `{"born":null,"cust_id":8,"cust_type":"F","detail":null,"phone":[{"codes":[null,null],"kind":""},{"codes":[null,null],"kind":""}],"staff":120}` {
		t.Error(got)
	}
	// Without rules both views are tried, and what cannot be right stays empty.
	l = layoutOf(t, fixedBook, "")
	if got := read(t, l, firm); !strings.Contains(got, `"born":null`) || !strings.Contains(got, `"staff":120`) {
		t.Error(got)
	}
}

func TestRecordsOfSeveralKinds(t *testing.T) {
	l := layoutOf(t, "01 HEAD.\n 05 TYP PIC 9(2).\n 05 DAY PIC 9(4).\n01 LINE.\n 05 TYP PIC 9(2).\n 05 AMOUNT PIC S9(3)V99 COMP-3.\n 05 NOTE PIC X(3).",
		"t: HEAD when TYP = 01\nt: LINE when TYP = 02")
	if l.Size() != 8 {
		t.Fatal(l.Size())
	}
	if got := read(t, l, "f0f1 f1f2f2f4 4040"); got != `{"amount":null,"day":1224,"head_typ":1,"line_typ":null,"note":null}` {
		t.Error(got)
	}
	if got := read(t, l, "f0f2 01995c c1c2c3"); got != `{"amount":"19.95","day":null,"head_typ":null,"line_typ":2,"note":"ABC"}` {
		t.Error(got)
	}
}

func TestDependingOn(t *testing.T) {
	l := layoutOf(t, "01 R.\n 05 N PIC 99.\n 05 ITEMS OCCURS 0 TO 3 TIMES DEPENDING ON N.\n  10 A PIC X.\n  10 B PIC 9.\n 05 LAST-ONE PIC X.", "")
	if got := read(t, l, "f0f2 c1f1 c2f2 e9"); got != `{"items":[{"a":"A","b":1},{"a":"B","b":2}],"last_one":"Z","n":2}` {
		t.Error(got)
	}
	if got := read(t, l, "f0f0 e9"); got != `{"items":[],"last_one":"Z","n":0}` {
		t.Error(got)
	}
	if _, err := l.Row([]byte{0xf0, 0xf9, 0xc1}, &Tally{}); err == nil || !strings.Contains(err.Error(), "allows 0 to 3") {
		t.Error(err)
	}
}

// The bytes were written by the codecs of Python, not by this package.
func TestAgainstAnotherProgram(t *testing.T) {
	const file = "f0f0f0f1d4d093938599404040400001250dfffffffff0f0f0f2c7996aa18540437cdc409999999c00000000f0f0f0f34a9987859940b54040400000001c00000001"
	all, err := Layouts("01 R.\n 05 ID PIC 9(4).\n 05 NAME PIC X(10).\n 05 AMOUNT PIC S9(5)V99 COMP-3.\n 05 DIFF PIC S9(9) COMP.", "", "IBM273", []string{"t"})
	if err != nil {
		t.Fatal(err)
	}
	size := all["t"].Size() * 2
	for i, want := range []string{`{"amount":"-12.50","diff":-1,"id":1,"name":"Müller"}`, `{"amount":"99999.99","diff":0,"id":2,"name":"Größe {§}"}`, `{"amount":"0.01","diff":1,"id":3,"name":"Ärger @"}`} {
		if got := read(t, all["t"], file[i*size:(i+1)*size]); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}

// A form removes the spaces before the first line. What stands after column 72 is still no part of it.
func TestFirstLineWithoutSpaces(t *testing.T) {
	book := "01  R.                                                           CUST0001\n" +
		"      * NOTE\n" +
		"           05 A                PIC X.                                   CUST0002"
	if got := read(t, layoutOf(t, book, ""), "c1"); got != `{"a":"A"}` {
		t.Error(got)
	}
}

func TestSameNames(t *testing.T) {
	l := layoutOf(t, "01 R.\n 05 HOME.\n  10 CITY PIC X.\n 05 WORK.\n  10 CITY PIC X.", "")
	if got := read(t, l, "c1c2"); got != `{"home_city":"A","work_city":"B"}` {
		t.Error(got)
	}
}

func TestCopybookMistakes(t *testing.T) {
	for book, want := range map[string]string{
		"":                                   "has no copybook",
		"01 A PIC X(3)":                      "no period",
		"01 A PIC Q.":                        "cannot be read",
		"01 A.":                              "neither a picture",
		"01 A PIC X SYNC.":                   "SYNCHRONIZED",
		"COPY CUSTOMER.":                     "Put its text here",
		"01 R.\n 05 A PIC X.\n 05 A PIC X.":  "two fields are called",
		"01 R.\n 05 A PIC X.\n  10 B PIC X.": "nothing can lie below",
		"01 R.\n 05 A PIC X.\n 03 B PIC X.":  "does not fit",
		"01 R.\n 05 A PIC X.\n 05 B REDEFINES C PIC X.":    "does not stand before",
		"01 R.\n 05 A PIC X.\n 05 B REDEFINES A PIC XX.":   "is longer than",
		"01 R.\n 05 A PIC X OCCURS 1 TO 5 DEPENDING ON N.": "exactly one field",
		"01 A PIC 9P(40).":     "more than 38 digits",
		"01 A PIC X(9999999).": "not possible",
		"01 FILLER PIC X.":     "no field has a name",
		"01 R.\n 05 A OCCURS 9999.\n  10 B OCCURS 9999.\n   15 C PIC X.": "more than",
		"[other]\n01 A PIC X.": "there is no table other",
	} {
		_, err := Layouts(book, "", "", []string{"t"})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", book, err, want)
		}
	}
	for rule, want := range map[string]string{
		"PERSON when CUST-TYPE = P":     "name of a table",
		"t: PERSON if CUST-TYPE = P":    "cannot be read",
		"t: CUST-ID when CUST-TYPE = P": "no field with REDEFINES",
		"t: PERSON when NOTHING = P":    "is not there",
		"t: PERSON when KIND = P":       "no single place",
	} {
		_, err := Layouts(fixedBook, rule, "", []string{"t"})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", rule, err, want)
		}
	}
}

func TestRecordsInFiles(t *testing.T) {
	l := layoutOf(t, "01 A PIC X(3).", "")
	all := func(how string, length int, file string) (out []string, err error) {
		b, _ := hex.DecodeString(strings.ReplaceAll(file, " ", ""))
		r, err := l.Records(bytes.NewReader(b), how, length)
		if err != nil {
			return nil, err
		}
		for {
			rec, err := r.Next()
			if err == io.EOF {
				return out, nil
			}
			if err != nil {
				return out, err
			}
			out = append(out, hex.EncodeToString(rec))
		}
	}
	for _, c := range []struct {
		how    string
		length int
		file   string
		want   string
		fails  string
	}{
		{Fixed, 0, "c1c2c3 c4c5c6", "c1c2c3,c4c5c6", ""},
		{Fixed, 4, "c1c2c340 c4c5c640", "c1c2c340,c4c5c640", ""},
		{Fixed, 2, "", "", "records of 3 bytes"},
		{Fixed, 0, "c1c2c3 c4", "c1c2c3", "ends inside record 2"},
		{Variable, 0, "00070000 c1c2c3 00050000 c4", "c1c2c3,c4", ""},
		{Variable, 0, "00070000 c1c2", "", "ends inside record 1"},
		{Variable, 0, "c1c2c3c4 c5", "", "makes no sense"},
		{Variable, 0, "00070100 c1c2c3", "", "spanned"},
		{Blocks, 0, "00100000 00070000 c1c2c3 00050000 c4 00090000 00050000 c5", "c1c2c3,c4,c5", ""},
		{Blocks, 0, "80000009 00050000 c5", "c5", ""},
		{Blocks, 0, "00090000 00070000 c1c2c3", "", "makes no sense"},
	} {
		out, err := all(c.how, c.length, c.file)
		if got := strings.Join(out, ","); got != c.want {
			t.Errorf("%s %s: got %s, want %s", c.how, c.file, got, c.want)
		}
		if c.fails == "" && err != nil || c.fails != "" && (err == nil || !strings.Contains(err.Error(), c.fails)) {
			t.Errorf("%s %s: got %v, want %q", c.how, c.file, err, c.fails)
		}
		if wrong := (Wrong{}); err != nil && !errors.As(err, &wrong) {
			t.Errorf("%v is not marked as final", err)
		}
	}
}

// Whatever a person types or a file holds, reading ends with an answer.
func FuzzCopybook(f *testing.F) {
	f.Add(fixedBook, []byte{0xf0, 0xf1})
	f.Add("01 R.\n 05 N PIC 9.\n 05 A OCCURS 1 TO 3 DEPENDING ON N PIC S9(3) COMP-3.", []byte{0xf2, 0x12, 0x3c, 0x45, 0x6d})
	f.Fuzz(func(t *testing.T, book string, record []byte) {
		all, err := Layouts(book, "", "", []string{"t"})
		if err != nil {
			return
		}
		_ = all["t"].Columns()
		if row, err := all["t"].Row(record, &Tally{}); err == nil {
			if _, err := json.Marshal(row); err != nil {
				t.Fatal(err)
			}
		}
	})
}
