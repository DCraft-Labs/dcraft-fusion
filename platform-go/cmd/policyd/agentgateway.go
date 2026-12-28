package main

import (
	"cmp"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/access/extmcp"
	"dcraft/platform/internal/access/toolguard"
	"dcraft/platform/internal/cost"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/policy"
	"dcraft/platform/internal/residency"
)

const maxToolResult = 32 << 20 // a larger result is refused

// extMCP answers agentgateway's ExtMcp service. Who is calling comes only from
// metadata_context, which the gateway fills from the token it has verified. The request
// headers are ignored: the client writes those.
type extMCP struct {
	extmcp.UnimplementedExtMcpServer
	guard *toolguard.Guard
}

// serveAgentGateway listens for agentgateway, and for all others with TLS, until ctx ends. Errors after the start go to failed.
func serveAgentGateway(ctx context.Context, engine *policy.Engine, client *cp.Client, bankID *string,
	token string, failed chan<- error) (wait func(), err error) {
	var opts []grpc.ServerOption
	config, err := tlsFrom("AGENTGATEWAY_TLS_CERT", "AGENTGATEWAY_TLS_KEY")
	if err != nil {
		return nil, err
	}
	if config != nil {
		opts = append(opts, grpc.Creds(credentials.NewTLS(config)))
	}
	lis, err := net.Listen("tcp", cmp.Or(os.Getenv("AGENTGATEWAY_ADDR"), ":8182"))
	if err != nil {
		return nil, err
	}
	calls.Engine, calls.CP, calls.BankID = engine, client, bankID
	waitTLS, err := serveTLS(ctx, routes(engine, token), failed)
	if err != nil {
		lis.Close()
		return nil, err
	}
	logged := make(chan struct{})
	logging, stopLog := context.WithCancel(context.WithoutCancel(ctx)) // calls that end after ctx are logged too
	go func() { calls.Run(logging, 2*time.Second); close(logged) }()
	counter := &toolguard.Counter{CP: client, BankID: bankID}
	watch := &toolguard.Watch{CP: client, BankID: bankID}
	go watch.Run(ctx, 2*time.Second)
	srv := grpc.NewServer(append(opts,
		grpc.MaxRecvMsgSize(maxToolResult), grpc.MaxSendMsgSize(maxToolResult),
		grpc.KeepaliveParams(keepalive.ServerParameters{MaxConnectionIdle: 10 * time.Minute}),
		grpc.ChainUnaryInterceptor(survivePanics, gatewayToken(token)))...)
	extmcp.RegisterExtMcpServer(srv, &extMCP{guard: &toolguard.Guard{
		Engine: engine, Lake: lakeServers(), Count: counter.Add, Log: calls.Add, Watch: watch,
		Cost: func(sql string, callers []access.Caller) string { // agents hear the reason, which QueryFlux hides
			ask := make([]cost.Caller, len(callers))
			for i, c := range callers {
				ask[i] = cost.Caller(c)
			}
			if why := cost.Refusal(engine, "trino", sql, ask); why != "" {
				return why
			}
			return otherRegion(engine.State(), sql)
		},
	}})

	done := make(chan struct{})
	go func() {
		if err := srv.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			failed <- err
		}
	}()
	go func() {
		defer close(done)
		counter.Run(ctx, 15*time.Second) // returns when ctx ends
		force := time.AfterFunc(8*time.Second, srv.Stop)
		defer force.Stop()
		srv.GracefulStop()
	}()
	slog.Info("policyd listening for agentgateway", "addr", lis.Addr().String())
	return func() { <-done; waitTLS(); stopLog(); <-logged }, nil
}

// otherRegion says why no engine may run this query, or "". Only for the agent's ears: the SQL gateway
// decides, and this looks at the query with a simpler reader.
func otherRegion(s *policy.State, sql string) string {
	if s == nil || !residency.Enforced(s) {
		return ""
	}
	_, why := residency.Choose(s, residency.Engines(s, "trino"), cost.Tables(s, "trino", sql))
	return why
}

// lakeServers lists the tool servers that reach data only through QueryFlux.
func lakeServers() []string {
	var out []string
	for _, s := range strings.Split(os.Getenv("MCP_LAKE_SERVERS"), ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func gatewayToken(token string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		sent := md.Get("authorization")
		if len(sent) != 1 {
			return nil, status.Error(codes.Unauthenticated, "unauthorized")
		}
		got, ok := strings.CutPrefix(sent[0], "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			return nil, status.Error(codes.Unauthenticated, "unauthorized")
		}
		return next(ctx, req)
	}
}

// survivePanics turns a bug into an error. The gateway then refuses the call.
func survivePanics(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (out any, err error) {
	defer func() {
		if r := recover(); r != nil {
			// The value is left out: it could quote a tool result.
			slog.Error("panic while checking a tool call", "method", info.FullMethod, "type", fmt.Sprintf("%T", r),
				"stack", string(debug.Stack()))
			out, err = nil, status.Error(codes.Internal, "the check failed")
		}
	}()
	return next(ctx, req)
}

func (s *extMCP) CheckRequest(_ context.Context, in *extmcp.McpRequest) (*extmcp.McpRequestResult, error) {
	granted, no := s.guard.Request(in.GetServiceNames(), in.GetMethod(), in.GetMetadataContext().AsMap(), in.GetMcpRequest())
	if no != nil {
		return &extmcp.McpRequestResult{Result: &extmcp.McpRequestResult_Error{Error: denied(no)}}, nil
	}
	out := &extmcp.McpRequestResult{Result: &extmcp.McpRequestResult_Pass{Pass: &extmcp.Pass{}}}
	if granted.Tool != "" {
		m, err := structpb.NewStruct(map[string]any{"granted": granted.Map()})
		if err != nil {
			return nil, status.Error(codes.Internal, "the check failed")
		}
		out.Metadata = m
	}
	return out, nil
}

func (s *extMCP) CheckResponse(_ context.Context, in *extmcp.McpResponse) (*extmcp.McpResponseResult, error) {
	cleaned, no := s.guard.Response(in.GetServiceNames(), in.GetMethod(), in.GetMetadataContext().AsMap(), in.GetMcpResponse())
	switch {
	case no != nil:
		return &extmcp.McpResponseResult{Result: &extmcp.McpResponseResult_Error{Error: denied(no)}}, nil
	case cleaned != nil:
		return &extmcp.McpResponseResult{Result: &extmcp.McpResponseResult_Mutated{Mutated: cleaned}}, nil
	}
	return &extmcp.McpResponseResult{Result: &extmcp.McpResponseResult_Pass{Pass: &extmcp.Pass{}}}, nil
}

func denied(r *toolguard.Refusal) *extmcp.AuthorizationError {
	return &extmcp.AuthorizationError{Code: extmcp.AuthorizationError_PERMISSION_DENIED, Reason: r.Reason}
}
