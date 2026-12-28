package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/structpb"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/access/extmcp"
	"dcraft/platform/internal/access/toolguard"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cost"
	"dcraft/platform/internal/policy"
	"dcraft/platform/internal/residency"
)

func testEngine(rules ...contract.Policy) *policy.Engine {
	e := policy.NewEngine(time.Hour)
	cost.Register(e)
	access.Register(e)
	residency.Register(e)
	for i := range rules {
		rules[i].ID, rules[i].Module, rules[i].Mode = string(rune('a'+i)), contract.ModuleAccess, contract.ModeEnforce
		rules[i].Scope.Subjects = []string{"*"}
	}
	e.Load(contract.Bundle{Policies: rules, Users: []contract.User{{ID: "1", Username: "ana"}}, Agents: []contract.Agent{{Subject: "bot"}},
		Tables: map[string]contract.TableInfo{"lake.people": {Tags: map[string][]string{"mail": {"personal"}, "city": {"none"}}}}})
	return e
}

func gatewayClient(t *testing.T, e *policy.Engine, guard *toolguard.Guard) extmcp.ExtMcpClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(survivePanics, gatewayToken("right")))
	extmcp.RegisterExtMcpServer(srv, &extMCP{guard: guard})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///x", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return extmcp.NewExtMcpClient(conn)
}

func TestToolGateway(t *testing.T) {
	e := testEngine(contract.Policy{Scope: contract.Scope{Tools: []string{"db/drop"}}, Rule: contract.Rule{Effect: "deny"}},
		contract.Policy{Scope: contract.Scope{Tools: []string{"*"}}, Rule: contract.Rule{Effect: "mask", Tags: []string{"personal"}}})
	client := gatewayClient(t, e, &toolguard.Guard{Engine: e})
	with := func(token ...string) context.Context {
		ctx := context.Background()
		for _, x := range token {
			ctx = metadata.AppendToOutgoingContext(ctx, "authorization", x)
		}
		return ctx
	}
	who, _ := structpb.NewStruct(map[string]any{"sub": "ana", "azp": "bot"})
	request := func(tool string) *extmcp.McpRequest {
		return &extmcp.McpRequest{ServiceNames: []string{"db"}, Method: "tools/call", MetadataContext: who, McpRequest: []byte(`{"name":"` + tool + `"}`)}
	}
	for _, tokens := range [][]string{nil, {"Bearer wrong"}, {"right"}, {"bearer right"}, {"Bearer right", "Bearer right"}, {"Bearer "}} {
		if _, err := client.CheckRequest(with(tokens...), request("read")); err == nil {
			t.Errorf("token %q was accepted", tokens)
		}
	}
	ctx := with("Bearer right")
	res, err := client.CheckRequest(ctx, request("drop"))
	if err != nil || res.GetError().GetCode() != extmcp.AuthorizationError_PERMISSION_DENIED {
		t.Fatalf("%v %v", res, err)
	}
	nobody := request("read")
	nobody.MetadataContext = nil
	if res, err = client.CheckRequest(ctx, nobody); err != nil || res.GetError() == nil {
		t.Fatalf("nobody: %v %v", res, err)
	}
	res, err = client.CheckRequest(ctx, request("read"))
	if err != nil || res.GetPass() == nil || res.GetMetadata().GetFields()["granted"] == nil {
		t.Fatalf("%v %v", res, err)
	}
	meta, _ := structpb.NewStruct(map[string]any{"sub": "ana", "azp": "bot", "granted": res.GetMetadata().AsMap()["granted"]})
	answer := &extmcp.McpResponse{ServiceNames: []string{"db"}, Method: "tools/call", MetadataContext: meta, McpResponse: []byte(`{"a":"ana.b@example.com"}`)}
	out, err := client.CheckResponse(ctx, answer)
	if err != nil || string(out.GetMutated()) != `{"a":"[removed]"}` {
		t.Fatalf("%v %v", out, err)
	}
	answer.MetadataContext = who // without the checked call
	if out, err = client.CheckResponse(ctx, answer); err != nil || out.GetError() == nil {
		t.Fatalf("%v %v", out, err)
	}
	broken := gatewayClient(t, e, nil) // a bug in the check
	if _, err = broken.CheckRequest(ctx, request("read")); err == nil {
		t.Error("a crash must refuse the call")
	}
}

func TestSQLGateway(t *testing.T) {
	h := routes(testEngine(contract.Policy{Scope: contract.Scope{Tables: []string{"lake.people"}}, Rule: contract.Rule{Effect: "mask", Columns: []string{"mail"}}}), "right")
	post := func(token, body string) (int, string) {
		r := httptest.NewRequest("POST", "/v1/data/queryflux/access", strings.NewReader(body))
		r.Header.Set("Authorization", token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	ask := func(who, operation, table string) string {
		return `{"input":{"identity":{"user":"admin","groups":["admin"],"attributes":` + who + `},"action":{"operation":"` + operation + `","resources":[` + table + `]},"context":{"engine":"trino"}}}`
	}
	const ana, people = `{"sub":"ana"}`, `{"catalog":"iceberg","schema":"LAKE","table":"People","columns":["mail","city"]}`
	if code, _ := post("Bearer wrong", ask(ana, "table.select", people)); code != 401 {
		t.Error("a wrong token was accepted")
	}
	if code, _ := post("Bearer right", `{"input":`); code != 400 {
		t.Error("broken JSON was accepted")
	}
	type decision struct {
		Allow       bool             `json:"allow"`
		ColumnMasks []map[string]any `json:"columnMasks"`
	}
	for name, c := range map[string]struct {
		body  string
		allow bool
		masks int
	}{
		"masked":                      {ask(ana, "table.select", people), true, 1},
		"writing":                     {ask(ana, "table.insert", people), false, 0},
		"only the name in the header": {ask(`{}`, "table.select", people), false, 0},
		"an unknown person":           {ask(`{"sub":"eve"}`, "table.select", people), false, 0},
		"no schema":                   {ask(ana, "table.select", `{"table":"people"}`), false, 0},
		"no table":                    {ask(ana, "table.select", `{"schema":"lake"}`), false, 0},
		"a view":                      {ask(ana, "table.select", `{"schema":"lake","table":"people_v"}`), false, 0},
	} {
		code, body := post("Bearer right", c.body)
		var out struct {
			Result struct{ Resources []decision }
		}
		if err := json.Unmarshal([]byte(body), &out); err != nil || code != 200 || len(out.Result.Resources) != 1 {
			t.Fatalf("%s: %d %s", name, code, body)
		}
		if d := out.Result.Resources[0]; d.Allow != c.allow || len(d.ColumnMasks) != c.masks {
			t.Errorf("%s: %s", name, body)
		}
	}
}
