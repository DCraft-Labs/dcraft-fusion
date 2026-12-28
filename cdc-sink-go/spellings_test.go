package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

const spellingsTable = "../platform-go/internal/person/testdata/spellings.json"

type spelling struct {
	Why, Type, Person string
	Value             json.RawMessage
	Same              bool
}

func sharedSpellings(t *testing.T) (all []spelling) {
	t.Helper()
	raw, err := os.ReadFile(spellingsTable)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &all); err != nil || len(all) < 40 {
		t.Fatal(len(all), err)
	}
	return all
}

// keeper is a Suppressor with one erased person in the table d.t, whose column has one declared type.
func keeper(typ, person string) *Suppressor {
	key := []byte(strings.Repeat("k", 32))
	var h personHash
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(normalizePerson(person)))
	mac.Sum(h[:0])
	col := SourceColumn{Name: "Who", Type: typ}
	if p, scale := 38, 2; typ == "decimal" {
		col.Precision, col.Scale = &p, &scale
	}
	return &Suppressor{key: key, conn: "c", http: &http.Client{Timeout: time.Second}, step: time.Second, onError: func(error) {}, checked: map[*TableBatch]string{}, held: map[heldKey]int{},
		columns: &schemas{byID: map[int64][]SourceColumn{5: {{Name: "id", Type: "long"}, col}}},
		list:    &peopleList{until: time.Now().Add(time.Hour), tables: map[string]*tablePeople{"d.t": {field: "who", signature: "x", people: map[personHash]struct{}{h: {}}}}}}
}

// What the lake erases by, it also keeps out: rows, delete marks and dead letters.
func TestSpellings(t *testing.T) {
	quiet := &alerts{open: map[string]*alert{}}
	for _, c := range sharedSpellings(t) {
		s, value := keeper(c.Type, c.Person), string(c.Value)
		how, err := s.kindOf(5, "who", ofAny)
		if err != nil {
			t.Fatal(err)
		}
		message := `{"schema_id":5,"events":[{"op":"INSERT","pk":{"id":1},"after":{"id":1,"who":` + value + `}}]}`
		row, off := `{"id":1,"who":`+value+`}`, 0
		tb := &TableBatch{Schema: "D", Table: "T", PrimaryKeys: []string{"id"}, Raws: []string{row}, Events: []Event{{Op: 'I', Snap: true, Off: int32(off), End: int32(len(row))}}}
		if s.filterTable(s.list, tb, how); (len(tb.Events) == 0) != c.Same {
			t.Errorf("row: %s: want %v", c.Why, c.Same)
		}
		byKey := &TableBatch{Schema: "D", Table: "T", PrimaryKeys: []string{"who"}, Raws: []string{value}, Events: []Event{{Op: 'D', PKEnd: int32(len(value))}}}
		if s.filterTable(s.list, byKey, how); (len(byKey.Events) == 0) != c.Same {
			t.Errorf("delete mark: %s: want %v", c.Why, c.Same)
		}
		letters := scrub(s, quiet, []deadLetter{{table: "D.T", message: message}})
		if (len(letters) == 0) != c.Same {
			t.Errorf("letter: %s: want %v", c.Why, c.Same)
		}
		if letters = scrub(s, quiet, []deadLetter{{message: message}}); c.Same && len(letters) != 0 {
			t.Errorf("letter without a table: %s", c.Why)
		}
	}
}

func TestKindOfAColumn(t *testing.T) {
	s := keeper("binary", "x")
	s.columns.cp = &controlPlane{base: "http://127.0.0.1:1", http: s.http} // it does not answer
	for _, c := range []struct {
		schema int64
		field  string
		want   valueKind
	}{{0, "who", ofText}, {5, "WHO", ofBytes}, {5, "id", ofNumbers}, {5, "nested.who", ofText}} {
		if got, err := s.kindOf(c.schema, c.field, ofAny); got != c.want || err != nil {
			t.Errorf("%+v: %v, %v", c, got, err)
		}
	}
	if _, err := s.kindOf(6, "who", ofAny); err == nil {
		t.Error("without the declared types nothing may be written")
	}
}
