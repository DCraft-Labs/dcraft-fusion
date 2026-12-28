package kafka

import (
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

// Schemas 1 (Debezium in Avro, with a reference by name) and 2 (Protobuf, with a reference).
const (
	avroText = `{"type":"record","name":"Envelope","namespace":"db.t","fields":[
	 {"name":"before","type":["null",{"type":"record","name":"Value","fields":[
	   {"name":"id","type":"long"},
	   {"name":"amount","type":["null",{"type":"bytes","logicalType":"decimal","precision":9,"scale":2}]},
	   {"name":"at","type":{"type":"long","connect.name":"io.debezium.time.Timestamp"}},
	   {"name":"day","type":{"type":"int","logicalType":"date"}},
	   {"name":"raw","type":"bytes"}]}]},
	 {"name":"after","type":["null","Value"]},
	 {"name":"source","type":{"type":"record","name":"Source","fields":[{"name":"ts_ms","type":"long"}]}},
	 {"name":"op","type":"string"}]}`
	protoText1 = `syntax = "proto3"; package shop; import "shop/kind.proto"; import "google/protobuf/timestamp.proto"; import "confluent/type/decimal.proto";
	 message Other { string x = 1; }
	 message Order { int64 id = 1; Kind kind = 2; optional string note = 3; uint64 big = 4; google.protobuf.Timestamp at = 5; confluent.type.Decimal price = 6; repeated int32 parts = 7; }`
	protoText2 = `syntax = "proto3"; package shop; enum Kind { UNKNOWN = 0; FAST = 1; }`
)

func registrySource(t *testing.T) *source {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, pass, _ := r.BasicAuth(); user != "u" || pass != "p" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var out any
		switch {
		case strings.HasSuffix(r.URL.Path, "/schemas/ids/1"):
			out = map[string]any{"schema": avroText}
		case strings.HasSuffix(r.URL.Path, "/schemas/ids/2"):
			out = map[string]any{"schema": protoText1, "schemaType": "PROTOBUF", "references": []any{map[string]any{"name": "shop/kind.proto", "subject": "kind", "version": 1}}}
		case strings.Contains(r.URL.Path, "/subjects/kind/versions/1"):
			out = map[string]any{"subject": "kind", "id": 3, "version": 1, "schema": protoText2, "schemaType": "PROTOBUF"}
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	o := &options{debezium: true, registry: srv.URL, registryUser: "u", registryPassword: "p"}
	reg, err := openRegistry(o)
	if err != nil {
		t.Fatal(err)
	}
	return &source{o: o, registry: reg}
}

func withID(id uint32, rest []byte) string {
	return string(append(binary.BigEndian.AppendUint32([]byte{0}, id), rest...))
}

func TestAvro(t *testing.T) {
	s, l := registrySource(t), &layout{}
	var b []byte
	b = append(b, 0, 2)                       // before: null; after: Value
	b = append(b, 14)                         // id 7
	b = append(b, 2, 4, 0x07, 0xc6)           // amount 19.90
	b = binary.AppendVarint(b, 1529507596945) // at
	b = append(b, 1)                          // day -1
	b = append(b, 2, 0xff)                    // raw
	b = append(b, 154, 1, 2, 'u')             // source.ts_ms 77, op u
	got := change(t, l, s, `{"id":7}`, withID(1, b))
	want := `["UPDATE",{"id":7},{"amount":"19.90","at":"2018-06-20T15:13:16.945","day":"1969-12-31","id":7,"raw":"/w=="},77]`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if got := change(t, l, s, `{"id":7}`, withID(1, b[:5])); !strings.Contains(got, "does not match its Avro schema") {
		t.Fatal(got)
	}
	if got := change(t, l, s, `{"id":7}`, withID(9, b)); !strings.Contains(got, "schema 9") {
		t.Fatal(got)
	}
}

func TestProtobuf(t *testing.T) {
	s, l := registrySource(t), &layout{}
	b := []byte{2, 2} // message index [1]: one entry, the second message
	b = protowire.AppendVarint(protowire.AppendTag(b, 1, protowire.VarintType), 5)
	b = protowire.AppendVarint(protowire.AppendTag(b, 2, protowire.VarintType), 1)
	b = protowire.AppendVarint(protowire.AppendTag(b, 4, protowire.VarintType), 1<<64-1)
	b = protowire.AppendBytes(protowire.AppendTag(b, 5, protowire.BytesType), protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 1529507596))
	price := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), []byte{7, 0xc6})
	price = protowire.AppendVarint(protowire.AppendTag(price, 3, protowire.VarintType), 2)
	b = protowire.AppendBytes(protowire.AppendTag(b, 6, protowire.BytesType), price)
	b = protowire.AppendBytes(protowire.AppendTag(b, 7, protowire.BytesType), []byte{1, 2})
	got := change(t, l, s, "k", withID(2, b))
	want := `["INSERT",{"_key":"k"},{"_key":"k","at":"2018-06-20T15:13:16Z","big":"18446744073709551615","id":5,"kind":"FAST","note":null,"parts":[1,2],"price":"19.90"},5]`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}
