package connect

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/keys"
)

func TestPersonColumnsAreStoredEncrypted(t *testing.T) {
	withdrawn := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if withdrawn {
			http.Error(w, `{"detail":"the customer's key was withdrawn"}`, http.StatusConflict)
			return
		}
		var in struct{ People []string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		all := make([]map[string]any, len(in.People))
		for i, p := range in.People {
			id, key := sha256.Sum256([]byte("id"+p)), sha256.Sum256([]byte("key"+p))
			all[i] = map[string]any{"id": hex.EncodeToString(id[:16]), "key": key[:]}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"valid_for_seconds": 600, "hash_key": bytes.Repeat([]byte{7}, 32), "keys": all})
	}))
	defer srv.Close()
	d := &delivery{w: &Writer{Key: testKey}, keys: newKeys(cp.New(srv.URL, "x"), "c")}
	open := func(person string, v any) string {
		sum := PersonHash(testKey, person)
		id, key := sha256.Sum256([]byte("id"+sum)), sha256.Sum256([]byte("key"+sum))
		k, _ := keys.NewKey(id[:16], key[:])
		text, err := k.Open(v.(string))
		if err != nil {
			t.Fatalf("%v: %v", v, err)
		}
		return text
	}
	arriving := &Target{Schema: "D", Name: "T", Keys: []string{"id"}, Columns: []Column{{Name: "id", Type: Long}, {Name: "Mail", Type: String},
		{Name: "age", Type: Int}, {Name: "home", Type: Struct}, {Name: "city", Type: String}, {Name: Misfits, Type: String}}}
	plan := &keys.Plan{Person: "mail", Columns: []string{"mail", "age", "home", Misfits}, Hashed: []string{"mail"}}
	one := &table{Target: arriving, seal: plan}
	if err := one.compile(nil); err != nil {
		t.Fatal(err)
	}
	if got := one.out.Columns; len(got) != 7 || got[2].Type != String || got[4] != arriving.Columns[4] || got[6].Name != "Mail_hash" || arriving.Columns[2].Type != Int {
		t.Fatalf("stored columns %v", got)
	}
	rows := []Row{
		{Key: []any{int64(1)}, Values: []any{int64(1), " Anna@x.test", int64(41), json.RawMessage(`{"a":1}`), "Pune", `{"age":"old"}`}},
		{Key: []any{int64(2)}, Delete: true},
		{Key: []any{int64(3)}, Values: []any{int64(3), nil, int64(5), nil, nil, nil}},
	}
	got, err := d.transform(context.Background(), one, rows)
	if err != nil {
		t.Fatal(err)
	}
	v := got[0].Values
	if open("anna@x.test", v[1]) != " Anna@x.test" || open("anna@x.test", v[2]) != "41" || open("anna@x.test", v[3]) != `{"a":1}` || v[4] != "Pune" ||
		open("anna@x.test", v[5]) != `{"age":"old"}` {
		t.Errorf("row 1: %v", v)
	}
	if v[6] != keys.HashWith(bytes.Repeat([]byte{7}, 32), PersonHash(testKey, "anna@x.test")) {
		t.Errorf("hash: %v", v[6])
	}
	if !got[1].Delete || got[2].Values[1] != nil || got[2].Values[6] != nil || !strings.HasPrefix(got[2].Values[2].(string), keys.Prefix) {
		t.Errorf("rows 2 and 3: %v", got[1:])
	}
	if rows[0].Values[4] != "Pune" || rows[0].Values[2] != int64(41) {
		t.Error("the rows that came in were changed")
	}

	withdrawn, d.keys = true, newKeys(cp.New(srv.URL, "x"), "c")
	if _, err := d.transform(context.Background(), one, rows); err == nil || !strings.Contains(err.Error(), "withdrawn") {
		t.Errorf("without a key: %v", err)
	}
	for name, bad := range map[string]*keys.Plan{"key column": {Person: "mail", Columns: []string{"ID"}}, "of its own": {Person: "mail", Columns: []string{"city"}, Hashed: []string{"city"}}} {
		cols := append([]Column{{Name: "city_hash", Type: String}}, arriving.Columns...)
		if err := (&table{Target: &Target{Schema: "D", Name: "T", Keys: arriving.Keys, Columns: cols}, seal: bad}).compile(nil); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
