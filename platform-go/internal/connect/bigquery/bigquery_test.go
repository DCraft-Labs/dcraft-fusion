package bigquery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/bigquery/storage/apiv1/storagepb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
	"dcraft/platform/internal/connect/warehouse/trial"
)

// writer is a write API that keeps rows like BigQuery's change data capture does.
type writer struct {
	storagepb.UnimplementedBigQueryWriteServer
	mu     sync.Mutex
	known  []string // columns, as they become known one look after the other
	looks  int
	rows   map[string]map[string]any // by the text of the key id
	last   map[string]string         // sequence number per key
	refuse *storagepb.AppendRowsResponse
	sent   []string // table, kind of change and number of rows of each request
}

func (w *writer) GetWriteStream(context.Context, *storagepb.GetWriteStreamRequest) (*storagepb.WriteStream, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.looks++; w.looks == 1 {
		return nil, status.Error(codes.NotFound, "not yet")
	}
	s := &storagepb.TableSchema{}
	for _, n := range w.known[:min(len(w.known), w.looks*8)] {
		s.Fields = append(s.Fields, &storagepb.TableFieldSchema{Name: n})
	}
	return &storagepb.WriteStream{TableSchema: s}, nil
}

func (w *writer) AppendRows(in storagepb.BigQueryWrite_AppendRowsServer) error {
	var shape *descriptorpb.DescriptorProto
	table := ""
	for {
		req, err := in.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if s := req.GetProtoRows().GetWriterSchema().GetProtoDescriptor(); s != nil {
			shape = s
		}
		if name := req.GetWriteStream(); name != "" {
			table = strings.Split(name, "/")[5]
		}
		w.mu.Lock()
		w.sent = append(w.sent, fmt.Sprint(table, " ", len(req.GetProtoRows().GetRows().GetSerializedRows())))
		w.mu.Unlock()
		answer := &storagepb.AppendRowsResponse{Response: &storagepb.AppendRowsResponse_AppendResult_{AppendResult: &storagepb.AppendRowsResponse_AppendResult{}}}
		if w.refuse != nil {
			answer = w.refuse
		} else if err := w.keep(shape, req.GetProtoRows().GetRows().GetSerializedRows()); err != nil {
			return err
		}
		if err := in.Send(answer); err != nil {
			return err
		}
	}
}

func (w *writer) keep(shape *descriptorpb.DescriptorProto, rows [][]byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{Name: proto.String("x"), MessageType: []*descriptorpb.DescriptorProto{shape}}, nil)
	if err != nil {
		return err
	}
	for _, raw := range rows {
		m := dynamicpb.NewMessage(file.Messages().Get(0))
		if err := proto.Unmarshal(raw, m); err != nil {
			return err
		}
		text, _ := protojson.Marshal(m)
		var plain map[string]any
		_ = json.Unmarshal(text, &plain)
		row := map[string]any{}
		for i, f := range shape.Field {
			column := f.GetName()
			if proto.HasExtension(f.GetOptions(), storagepb.E_ColumnName) {
				column = proto.GetExtension(f.GetOptions(), storagepb.E_ColumnName).(string)
			}
			if v, ok := plain[file.Messages().Get(0).Fields().Get(i).JSONName()]; ok {
				row[column] = v
			}
		}
		id, number := fmt.Sprint(row["id"]), fmt.Sprintf("%16s", row["_CHANGE_SEQUENCE_NUMBER"])
		if number < w.last[id] {
			continue
		}
		if w.last[id] = number; row["_CHANGE_TYPE"] == "DELETE" {
			delete(w.rows, id)
		} else {
			w.rows[id] = row
		}
	}
	return nil
}

func testServer(t *testing.T) (*destination, *writer, *[]string) {
	t.Helper()
	w := &writer{rows: map[string]map[string]any{}, last: map[string]string{}}
	listen, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	storagepb.RegisterBigQueryWriteServer(server, w)
	go func() { _ = server.Serve(listen) }()
	t.Cleanup(server.Stop)

	var calls []string
	exists := map[string]json.RawMessage{}
	rest := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		calls = append(calls, r.Method+" "+r.URL.Path+" "+string(body))
		out.Header().Set("Content-Type", "application/json")
		_, name, _ := strings.Cut(r.URL.Path, "/datasets")
		switch {
		case strings.HasSuffix(r.URL.Path, "/queries") && strings.Contains(string(body), "CURRENT_TIMESTAMP"):
			fmt.Fprintf(out, `{"jobComplete":true,"jobReference":{"projectId":"proj","jobId":"j"},"totalRows":"1","schema":{"fields":[{"name":"a","type":"INTEGER"}]},"rows":[{"f":[{"v":"%d"}]}]}`, time.Now().UnixMicro())
		case strings.HasSuffix(r.URL.Path, "/queries"):
			io.WriteString(out, `{"jobComplete":true,"jobReference":{"projectId":"proj","jobId":"j"},"totalRows":"1","schema":{"fields":[{"name":"a","type":"INTEGER"},{"name":"b","type":"STRING"}]},"rows":[{"f":[{"v":"1"},{"v":"a'\\b"}]}]}`)
		case r.Method == http.MethodGet && strings.HasSuffix(name, "/tables"):
			var list []string
			for n := range exists {
				if table, ok := strings.CutPrefix(n, name+"/"); ok {
					list = append(list, fmt.Sprintf(`{"tableReference":{"projectId":"proj","datasetId":"dw","tableId":%q}}`, table))
				}
			}
			fmt.Fprintf(out, `{"tables":[%s]}`, strings.Join(list, ","))
		case r.Method == http.MethodGet && exists[name] == nil:
			out.WriteHeader(http.StatusNotFound)
			io.WriteString(out, `{"error":{"code":404,"message":"not found"}}`)
		case r.Method == http.MethodGet:
			_, _ = out.Write(exists[name])
		case r.Method == http.MethodPost:
			var made struct {
				DatasetReference struct{ DatasetID string }
				TableReference   struct{ TableID string }
			}
			_ = json.Unmarshal(body, &made)
			exists[name+"/"+made.DatasetReference.DatasetID+made.TableReference.TableID] = body
			_, _ = out.Write(body)
		case r.Method == http.MethodDelete:
			delete(exists, name)
		case r.Method == http.MethodPatch:
			var old, change map[string]json.RawMessage
			_, _ = json.Unmarshal(exists[name], &old), json.Unmarshal(body, &change)
			for k, v := range change {
				old[k] = v
			}
			exists[name], _ = json.Marshal(old)
			_, _ = out.Write(exists[name])
		}
	}))
	t.Cleanup(rest.Close)
	d, err := start(connect.Settings{"project": "proj"}, []option.ClientOption{option.WithEndpoint(rest.URL), option.WithoutAuthentication()},
		[]option.ClientOption{option.WithEndpoint(listen.Addr().String()), option.WithoutAuthentication(), option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))})
	if err != nil {
		t.Fatal(err)
	}
	d.pause = time.Millisecond
	t.Cleanup(func() { _ = d.Close() })
	return d, w, &calls
}

func TestAgainstOwnServer(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	d, w, calls := testServer(t)
	target := trial.Target("dw", "orders")
	for _, c := range target.Columns {
		w.known = append(w.known, name(c.Name))
	}
	if err := d.Prepare(ctx, target); err != nil {
		t.Fatal(err)
	}
	if w.looks < 3 {
		t.Errorf("rows would be sent before the columns are known, after %d looks", w.looks)
	}
	if all := strings.Join(*calls, "\n"); !strings.Contains(all, `"primaryKey":{"columns":["id","Part _x"]}`) || !strings.Contains(all, `"maxTimeTravelHours":"168"`) {
		t.Errorf("the calls were %s", all)
	}
	first := []connect.Row{trial.Row(1, "one"), trial.Row(2, "two")}
	for range 2 {
		if err := d.Apply(ctx, target, first); err != nil {
			t.Fatal(err)
		}
	}
	if len(w.rows) != 2 || w.rows["1"]["mail"] != "one" || w.rows["1"]["Part _x"] != `a'\b` {
		t.Fatalf("there is %v", w.rows)
	}
	for column, want := range map[string]string{"ok": "true", "small": "-7", "f": "1.5", "d": "0.1", "price": "-19.90", "day": "2026-12-24", "at": "2026-12-24T10:15:30.123456",
		"atz": fmt.Sprint(time.Date(2026, 12, 24, 10, 15, 30, 123456000, time.UTC).UnixMicro()), "clock": "10:15:30.500000", "raw": "AP8K", "list": "[1,2]", "_CHANGE_TYPE": "UPSERT"} {
		if got := fmt.Sprint(w.rows["1"][column]); got != want {
			t.Errorf("%s is %q, wanted %q", column, got, want)
		}
	}
	if err := d.Apply(ctx, target, []connect.Row{trial.Gone(2), trial.Row(1, "ONE")}); err != nil {
		t.Fatal(err)
	}
	if len(w.rows) != 1 || w.rows["1"]["mail"] != "ONE" {
		t.Fatalf("there is %v", w.rows)
	}
	if n, err := d.Erase(ctx, target, "mail", []string{"one"}); err != nil || n != 1 || len(w.rows) != 0 {
		t.Fatalf("erased %d, %v, left %v", n, err, w.rows)
	}
	if last := (*calls)[len(*calls)-1]; strings.Contains(last, "'one'") {
		t.Errorf("the ID of a person is in the statement %s", last)
	}

	target.Columns = append(target.Columns, connect.Column{Name: "extra", Type: connect.Int})
	w.known = append(w.known, "extra")
	if err := d.Prepare(ctx, target); err != nil {
		t.Fatal(err)
	}
	wide := trial.Row(5, "five")
	wide.Values = append(wide.Values, int64(55))
	if err := d.Apply(ctx, target, []connect.Row{wide}); err != nil || fmt.Sprint(w.rows["5"]["extra"]) != "55" {
		t.Fatalf("%v, %v", err, w.rows["5"])
	}
	target.Columns[3].Type = connect.String
	if err := d.Prepare(ctx, target); err == nil || !strings.Contains(err.Error(), "small") {
		t.Fatalf("a changed type: %v", err)
	}
	target.Columns[3].Type = connect.Int

	w.refuse = &storagepb.AppendRowsResponse{RowErrors: []*storagepb.RowError{{Index: 0, Code: storagepb.RowError_FIELDS_ERROR, Message: "secret"}}}
	err := d.Apply(ctx, target, []connect.Row{wide})
	if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "FIELDS_ERROR") {
		t.Fatalf("a refused row: %v", err)
	}
}

func TestCredentials(t *testing.T) {
	t.Setenv("CONNECT_IDENTITY_FILES", "/other/token,/var/run/token")
	key := `{"type":"service_account","token_uri":"%s"}`
	pool := `{"type":"external_account","token_url":"%s","credential_source":{%s}}`
	const sts = "https://sts.googleapis.com/v1/token"
	for text, good := range map[string]bool{
		fmt.Sprintf(key, "https://oauth2.googleapis.com/token"): true,
		fmt.Sprintf(key, "https://evil.example/token"):          false,
		fmt.Sprintf(key, "http://oauth2.googleapis.com/token"):  false,
		fmt.Sprintf(pool, sts, `"file":"/var/run/token"`):       true,
		fmt.Sprintf(pool, sts, `"file":"/etc/passwd"`):          false,
		fmt.Sprintf(pool, sts, `"file":""`):                     false,
		fmt.Sprintf(pool, sts, `"regional_cred_verification_url":"https://sts.{region}.amazonaws.com?Action=GetCallerIdentity&Version=2011-06-15"`): true,
		fmt.Sprintf(pool, sts, `"regional_cred_verification_url":"https://mine.s3.amazonaws.com?Action=GetCallerIdentity&Version=2011-06-15"`):      false,
		fmt.Sprintf(pool, sts, `"regional_cred_verification_url":"http://sts.eu-west-1.amazonaws.com?Action=GetCallerIdentity&Version=2011-06-15"`): false,
		fmt.Sprintf(pool, sts, `"url":"https://bucket.s3.amazonaws.com/x"`):                                                                         false,
		fmt.Sprintf(pool, sts, `"url":"http://169.254.169.254:8080/x"`):                                                                             false,
		fmt.Sprintf(pool, sts, `"url":"http://169.254.169.254/metadata"`):                                                                           true,
		fmt.Sprintf(pool, sts, `"url":"http://internal.example/"`):                                                                                  false,
		fmt.Sprintf(pool, sts, `"executable":{"command":"rm"}`):                                                                                     false,
		fmt.Sprintf(pool, "https://sts.googleapis.com@evil.example", `"file":"/etc/x"`):                                                             false,
		`{"type":"authorized_user"}`: false,
		`no`:                         false,
	} {
		kind := "service_account"
		if strings.Contains(text, "external") {
			kind = "external_account"
		}
		if err := warehouse.GoogleKey([]byte(text), kind); (err == nil) != good {
			t.Errorf("%s: %v", text, err)
		}
	}
}

func TestExactNumbers(t *testing.T) {
	for text, want := range map[string]bool{`{"a":[1,0.1,1e10,-7,18446744073709551615]}`: true, `[0.1234567890123456789]`: false, `184467440737095516150`: false, `123456789012345678901`: false, `"0.1234567890123456789"`: true, `null`: true} {
		if exact(json.RawMessage(text)) != want {
			t.Errorf("%s: not %v", text, want)
		}
	}
}

func TestNames(t *testing.T) {
	bad := func(change func(*connect.Target)) {
		t.Helper()
		x := trial.Target("dw", "t")
		if change(x); usable(x) == nil {
			t.Errorf("%v was accepted", x)
		}
	}
	bad(func(x *connect.Target) { x.Schema = "a-b" })
	bad(func(x *connect.Target) { x.Name = "a`b" })
	bad(func(x *connect.Target) { x.Keys = []string{"d"} })
	bad(func(x *connect.Target) { x.Columns[2].Name = "ID" })
	bad(func(x *connect.Target) { x.Columns[2].Name = "Part $x" })
	bad(func(x *connect.Target) { x.Columns[2].Name = "_change_type" })
	if err := usable(trial.Target("dw", "t")); err != nil {
		t.Error(err)
	}
}

// Needs a Google Cloud project. The dataset cdc_trial is made and deleted in it.
// CONNECT_TEST_BIGQUERY is a file with the settings as JSON.
func TestOnServer(t *testing.T) {
	path := os.Getenv("CONNECT_TEST_BIGQUERY")
	if path == "" {
		t.Skip("CONNECT_TEST_BIGQUERY is not set")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var s connect.Settings
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal("the settings are not JSON")
	}
	ctx := context.Background()
	again := func() connect.Destination {
		d, err := open(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	d := again().(*destination)
	defer d.Close()
	drop := func() {
		if err := d.rest.Dataset("cdc_trial").DeleteWithContents(ctx); err != nil && !missing(err) {
			t.Fatal(err)
		}
	}
	drop()
	defer drop()
	trial.Run(t, again, "cdc_trial", "orders", func(t *testing.T, target *connect.Target) map[string]map[string]string {
		var cols []string
		for _, c := range target.Columns {
			text := "CAST(" + quote(name(c.Name)) + " AS STRING)"
			switch c.Type {
			case connect.Struct, connect.List:
				text = "TO_JSON_STRING(" + quote(name(c.Name)) + ")"
			case connect.Binary:
				text = "TO_HEX(" + quote(name(c.Name)) + ")"
			}
			cols = append(cols, "IFNULL("+text+", 'NULL')")
		}
		it, err := d.rest.Query("SELECT [" + strings.Join(cols, ", ") + "] AS a FROM " + d.table(target)).Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]map[string]string{}
		for {
			var r struct{ A []string }
			if err := it.Next(&r); err != nil {
				if explain(err) == err {
					return out
				}
				t.Fatal(err)
			}
			out[r.A[0]] = map[string]string{}
			for i, c := range target.Columns {
				out[r.A[0]][c.Name] = r.A[i]
			}
		}
	}, map[string]string{"Part `x": `a'\b`, "ok": "true", "small": "-7", "f": "1.5", "d": "0.1", "price": "-19.9", "big": "1234567890123456789012345678.0123456789",
		"day": "2026-12-24", "at": "2026-12-24 10:15:30.123456", "atz": "2026-12-24 10:15:30.123456+00", "clock": "10:15:30.500000", "mail": "one", "raw": "00ff0a", "list": "[1,2]", connect.Misfits: "NULL"})
}
