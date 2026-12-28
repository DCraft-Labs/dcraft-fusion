package mcptool

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
)

// Two forms of the protocol are in use: since 2026-07-28 every request stands alone; before, a
// client first says "initialize" and may get a session.
const (
	modern = "2026-07-28"
	older  = "2025-06-18"
)

const mostAnswer = 16 << 20

// server is used by one goroutine at a time.
type server struct {
	c       *appkit.Client
	url     string
	version string // "" until the first answer told which form the server speaks
	session string
	id      int
	limit   int64 // of the next answer, in bytes
	size    int   // of the last answer
}

type rpcError struct{ code int }

func (e rpcError) Error() string {
	return fmt.Sprintf("the MCP server answered with the error %d", e.code)
}

var client = map[string]string{"name": "fusion-connect", "version": "1.0"}

// call sends one request and decodes its result.
func (s *server) call(ctx context.Context, method, tool string, params map[string]any, out any) error {
	switch s.version {
	case "":
		err := s.send(ctx, modern, method, tool, params, out)
		var rpc rpcError
		switch status := appkit.Status(err); {
		case err == nil:
			s.version = modern
			return nil
		case status == http.StatusBadRequest || status == http.StatusNotFound || status == http.StatusMethodNotAllowed || errors.As(err, &rpc):
			if first := s.initialize(ctx); first != nil {
				return first
			}
			return s.send(ctx, s.version, method, tool, params, out)
		default:
			return err
		}
	case modern:
		return s.send(ctx, modern, method, tool, params, out)
	}
	err := s.send(ctx, s.version, method, tool, params, out)
	if s.session != "" && appkit.Status(err) == http.StatusNotFound { // the session ended
		if err := s.initialize(ctx); err != nil {
			return err
		}
		return s.send(ctx, s.version, method, tool, params, out)
	}
	return err
}

func (s *server) initialize(ctx context.Context) error {
	s.session, s.version = "", ""
	var out struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := s.send(ctx, older, "initialize", "", map[string]any{"protocolVersion": older, "capabilities": map[string]any{},
		"clientInfo": client}, &out); err != nil {
		return err
	}
	if s.version = out.ProtocolVersion; s.version == "" {
		s.version = older
	}
	_, _, err := s.c.Do(ctx, s.request(s.version, "notifications/initialized", "",
		[]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)))
	return err
}

func (s *server) request(version, method, tool string, body []byte) appkit.Req {
	h := http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json, text/event-stream"}}
	if method != "initialize" {
		h.Set("MCP-Protocol-Version", version)
	}
	if version == modern {
		h.Set("Mcp-Method", method)
		if tool != "" {
			h.Set("Mcp-Name", tool)
		}
	}
	if s.session != "" {
		h.Set("Mcp-Session-Id", s.session)
	}
	return appkit.Req{Method: http.MethodPost, URL: s.url, Header: h, Body: body, Limit: min(cmp.Or(s.limit, mostAnswer), mostAnswer)}
}

func (s *server) send(ctx context.Context, version, method, tool string, params map[string]any, out any) error {
	p := map[string]any{}
	for k, v := range params {
		p[k] = v
	}
	if version == modern {
		p["_meta"] = map[string]any{"io.modelcontextprotocol/protocolVersion": modern,
			"io.modelcontextprotocol/clientInfo": client, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}
	}
	s.id++
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": s.id, "method": method, "params": p})
	if err != nil {
		return err
	}
	res, answer, err := s.c.Do(ctx, s.request(version, method, tool, body))
	if err != nil {
		return err
	}
	s.size = len(answer)
	if method == "initialize" {
		s.session = res.Header.Get("Mcp-Session-Id")
	}
	messages := [][]byte{answer}
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		messages = events(answer)
	}
	for _, m := range messages {
		var r struct {
			ID     *int            `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal(m, &r) != nil || r.ID == nil || *r.ID != s.id {
			continue // a notice of the server, or a request of it, which we do not answer
		}
		if r.Error != nil {
			return rpcError{r.Error.Code}
		}
		return s.c.Decode(r.Result, out)
	}
	return connect.Fatal(errors.New("the server did not answer the request. Is this the address of an MCP server?"))
}

// events splits a stream of server-sent events into their data.
func events(body []byte) [][]byte {
	var out [][]byte
	var data []string
	end := func() {
		if len(data) > 0 {
			out = append(out, []byte(strings.Join(data, "\n")))
			data = nil
		}
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n") {
		if v, ok := strings.CutPrefix(line, "data:"); ok {
			data = append(data, strings.TrimPrefix(v, " "))
		} else if line == "" {
			end()
		}
	}
	end()
	return out
}
