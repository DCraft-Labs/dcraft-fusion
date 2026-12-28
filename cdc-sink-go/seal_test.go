package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/iceberg-go/table"

	"cdcsink/keys"
)

const sealTestKey = "a test key of at least 32 characters"

// testSealing answers for the control plane: a key per person, made from the hash.
func testSealing(withdrawn *bool) *sealing {
	return &sealing{personKey: []byte(sealTestKey), keys: keys.New(func(_ context.Context, people []string) (*keys.Answer, error) {
		if *withdrawn {
			return nil, errors.New("the customer's key was withdrawn")
		}
		all := make([]map[string]any, len(people))
		for i, p := range people {
			id, key := sha256.Sum256([]byte("id"+p)), sha256.Sum256([]byte("key"+p))
			all[i] = map[string]any{"id": hex.EncodeToString(id[:16]), "key": key[:]}
		}
		raw, _ := json.Marshal(map[string]any{"valid_for_seconds": 600, "hash_key": bytes.Repeat([]byte{7}, 32), "keys": all})
		out := &keys.Answer{}
		return out, json.Unmarshal(raw, out)
	})}
}

func (s *sealing) hashOf(person string) string {
	h := hmac.New(sha256.New, s.personKey)
	h.Write([]byte(normalizePerson(person)))
	return hex.EncodeToString(h.Sum(nil))
}

func openTest(t *testing.T, person, sealed string) string {
	t.Helper()
	sum := (&sealing{personKey: []byte(sealTestKey)}).hashOf(person)
	id, key := sha256.Sum256([]byte("id"+sum)), sha256.Sum256([]byte("key"+sum))
	k, err := keys.NewKey(id[:16], key[:])
	if err != nil {
		t.Fatal(err)
	}
	text, err := k.Open(sealed)
	if err != nil {
		t.Fatalf("%q cannot be read with the key of %s: %v", sealed, person, err)
	}
	return text
}

func sealedRows(t *testing.T, w *Writer) map[string]map[string]string {
	t.Helper()
	tbl, err := w.cat.LoadTable(t.Context(), table.Identifier{"s", "people"})
	if err != nil {
		t.Fatal(err)
	}
	_, recs, err := tbl.Scan().ToArrowRecords(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]string{}
	for rec, err := range recs {
		if err != nil {
			t.Fatal(err)
		}
		for i := range int(rec.NumRows()) {
			row := map[string]string{}
			for c, f := range rec.Schema().Fields() {
				if !rec.Column(c).IsNull(i) {
					if s, ok := rec.Column(c).(*array.String); ok {
						row[f.Name] = s.Value(i)
					} else {
						row[f.Name] = rec.Column(c).ValueStr(i)
					}
				}
			}
			out[row["id"]] = row
		}
	}
	return out
}

func TestPersonColumnsAreStoredEncrypted(t *testing.T) {
	for _, steps := range []string{`[]`, `[{"type":"string_op","column":"mail","operation":"trim"}]`} {
		dir, withdrawn := t.TempDir(), false
		w := v3Writer(t, dir, 1)
		w.version, w.seal = 2, testSealing(&withdrawn)
		w.settings.History = map[string]History{"s.people": {"beside", 1}} // its files are in dir too
		plan := &keys.Plan{Person: "mail", Columns: []string{"mail", "name", "age", "missing"}, Hashed: []string{"mail"}}
		send := func(events string) error {
			b := newBatch()
			if err := b.Add("1-1", `{"format":2,"type":"cdc_transform","dest_schema":"s","dest_table":"people","primary_keys":["id"],"epoch":1,
				"safe_pos":[1,0,0],"transform_steps":`+steps+`,"events":[`+events+`]}`); err != nil {
				t.Fatal(err)
			}
			b.Tables["s.people"].Seal = plan
			w.useHistory(b)
			out, err := w.Prepare(t.Context(), b.Tables["s.people"], NewTransformer)
			if err != nil {
				return err
			}
			if r := b.Tables["s.people"].Rejected; len(r) > 0 {
				t.Fatalf("rejected: %+v", r)
			}
			for _, p := range out {
				if _, err := w.Commit(t.Context(), p, Mark{Epoch: 1, Pos: Pos{1, 2, 3}}); err != nil {
					t.Fatal(err)
				}
			}
			return nil
		}
		must := func(events string) {
			t.Helper()
			if err := send(events); err != nil {
				t.Fatal(err)
			}
		}
		must(`{"op":"INSERT","pk":{"id":1},"pos":[1,1,0],"after":{"id":1,"mail":"Anna@canary.test","name":"Anna Canary","age":41,"city":"Pune"}},
			{"op":"INSERT","pk":{"id":2},"pos":[1,2,0],"after":{"id":2,"mail":"anna@canary.test","name":null,"age":null,"city":"Goa"}},
			{"op":"INSERT","pk":{"id":3},"pos":[1,3,0],"after":{"id":3,"mail":null,"name":"Nobody Canary","age":5,"city":null}}`)
		must(`{"op":"UPDATE","pk":{"id":1},"pos":[1,4,0],"after":{"id":1,"mail":"anna@canary.test","name":"Anna Newcanary","age":42,"city":"Pune"}},
			{"op":"INSERT","pk":{"id":4},"pos":[1,5,0],"after":{"id":4,"mail":"bert@canary.test","name":"Bert","age":7,"city":"Pune"}}`)
		must(`{"op":"DELETE","pk":{"id":2},"pos":[1,6,0]}`)

		changes, err := w.cat.LoadTable(t.Context(), table.Identifier{"s", "people_changes"})
		if err != nil {
			t.Fatal(err)
		}
		if n := changes.CurrentSnapshot().Summary.Properties["total-records"]; n != "6" {
			t.Errorf("%s changes are kept, want 6", n)
		}
		_, recs, err := changes.Scan().ToArrowRecords(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for rec, err := range recs {
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"mail", "name", "age"} {
				col := rec.Column(rec.Schema().FieldIndices(name)[0])
				for i := range int(rec.NumRows()) {
					if !col.IsNull(i) && !strings.HasPrefix(col.ValueStr(i), keys.Prefix) {
						t.Errorf("steps %s: %s of a kept change is not encrypted", steps, name)
					}
				}
			}
		}

		rows := sealedRows(t, w)
		if len(rows) != 3 || rows["1"]["city"] != "Pune" {
			t.Fatalf("rows: %v", rows)
		}
		one := rows["1"]
		if got := openTest(t, "anna@canary.test", one["name"]); got != "Anna Newcanary" {
			t.Errorf("name: %q", got)
		}
		if got := openTest(t, "anna@canary.test", one["age"]); got != "42" {
			t.Errorf("age: %q", got)
		}
		if want := keys.HashWith(bytes.Repeat([]byte{7}, 32), w.seal.hashOf("Anna@Canary.test")); one["mail_hash"] != want || rows["4"]["mail_hash"] == want {
			t.Errorf("mail_hash: %q", one["mail_hash"])
		}
		if rows["3"]["mail_hash"] != "" || rows["3"]["mail"] != "" || !strings.HasPrefix(rows["3"]["name"], keys.Prefix) {
			t.Errorf("a row without a person: %v", rows["3"])
		}
		// No file of the table holds a value, also not the bounds in its metadata.
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				raw, _ := os.ReadFile(path)
				if strings.Contains(strings.ToLower(string(raw)), "canary") {
					t.Errorf("%s holds a value in clear", filepath.Base(path))
				}
			}
			return nil
		})

		withdrawn = true
		if err := send(`{"op":"INSERT","pk":{"id":9},"pos":[1,7,0],"after":{"id":9,"mail":"new@canary.test","name":"New"}}`); err == nil ||
			!strings.Contains(err.Error(), "withdrawn") || len(sealedRows(t, w)) != 3 {
			t.Errorf("without a key: %v", err)
		}
		withdrawn, plan = false, &keys.Plan{Person: "mail", Columns: []string{"id"}}
		if err := send(`{"op":"INSERT","pk":{"id":9},"pos":[1,7,0],"after":{"id":9,"mail":"new@canary.test"}}`); err == nil || !strings.Contains(err.Error(), "key column") {
			t.Errorf("an encrypted key column: %v", err)
		}
	}
}

// The rows of a child table would hold the same values in clear.
func TestNoChildTableIsMadeFromEncryptedColumns(t *testing.T) {
	withdrawn := false
	w := v3Writer(t, t.TempDir(), 1)
	w.version, w.seal = 2, testSealing(&withdrawn)
	b := newBatch()
	if err := b.Add("1-1", `{"format":2,"type":"cdc_transform","dest_schema":"s","dest_table":"people","primary_keys":["id"],"epoch":1,"safe_pos":[1,0,0],
		"transform_steps":[{"type":"json_flatten_child","column":"mails","child_table":"mails","parent_pk":"id"}],
		"events":[{"op":"INSERT","pk":{"id":1},"pos":[1,1,0],"after":{"id":1,"mail":"anna@canary.test","mails":"[\"anna@canary.test\"]"}}]}`); err != nil {
		t.Fatal(err)
	}
	b.Tables["s.people"].Seal = &keys.Plan{Person: "mail", Columns: []string{"mail"}, Hashed: []string{"mail"}}
	if _, err := w.Prepare(t.Context(), b.Tables["s.people"], NewTransformer); err == nil || !strings.Contains(err.Error(), "child table") || strings.Contains(err.Error(), "canary") {
		t.Fatalf("a child table in clear: %v", err)
	}
}

// The plan comes with the do-not-load list. A batch that was prepared with another plan is prepared again.
func TestTheSealPlanFollowsTheList(t *testing.T) {
	s := keeper("string", "x")
	s.list.sealed = map[string]*keys.Plan{"d.new": {Person: "mail", Columns: []string{"mail"}}}
	tb := &TableBatch{Schema: "D", Table: "New"}
	all := map[string]*TableBatch{"D.New": tb}
	s.Filter(all)
	if tb.Seal == nil || tb.Seal.Person != "mail" {
		t.Fatal("the plan did not reach the batch")
	}
	if err := s.BeforeCommit(all); err != nil {
		t.Fatal(err)
	}
	s.list = &peopleList{until: time.Now().Add(time.Hour), sealed: map[string]*keys.Plan{"d.new": {Person: "mail", Columns: []string{"mail", "name"}}}}
	if err := s.BeforeCommit(all); !errors.Is(err, errRefiltered) || len(tb.Seal.Columns) != 2 {
		t.Errorf("a batch of an older plan was let through: %v", err)
	}
}
