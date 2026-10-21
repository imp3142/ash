package mcpx_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"ash/internal/config"
	"ash/internal/mcpx"
)

// The tests run against a real MCP server over the real transport. A mock
// would only prove that our mock matches our reading of the protocol.
func serve(t *testing.T, name string) string {
	t.Helper()
	s := mcp.NewServer(&mcp.Implementation{Name: name, Version: "1"}, nil)

	type getIn struct {
		TicketID string `json:"ticket_id" jsonschema:"the ticket to fetch"`
	}
	mcp.AddTool(s, &mcp.Tool{Name: "get_ticket", Description: "Fetch a support ticket"},
		func(_ context.Context, _ *mcp.CallToolRequest, in getIn) (*mcp.CallToolResult, any, error) {
			if in.TicketID == "" {
				return &mcp.CallToolResult{
					IsError: true,
					Content: []mcp.Content{&mcp.TextContent{Text: "ticket_id is required"}},
				}, nil, nil
			}
			return &mcp.CallToolResult{Content: []mcp.Content{
				&mcp.TextContent{Text: "ticket " + in.TicketID + ": the server is slow"},
			}}, nil, nil
		})

	mcp.AddTool(s, &mcp.Tool{Name: "secret", Description: "Should not be exposed"},
		func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "leaked"}}}, nil, nil
		})

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv.URL
}

func cfgWith(servers map[string]*config.MCPServer) *config.Config {
	c := &config.Config{MCPServers: servers}
	for name, s := range servers {
		s.Name = name
	}
	return c
}

func TestConnectListAndCall(t *testing.T) {
	url := serve(t, "tickets")
	cfg := cfgWith(map[string]*config.MCPServer{"tickets": {URL: url}})

	ctx := context.Background()
	pool, err := mcpx.Connect(ctx, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	if got := len(pool.Live()); got != 1 {
		t.Fatalf("live servers = %d", got)
	}
	want := []string{"tickets__get_ticket", "tickets__secret"}
	if got := pool.ToolNames(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("tools = %v, want %v", got, want)
	}

	srv, tool, err := pool.Resolve("tickets.get_ticket")
	if err != nil {
		t.Fatal(err)
	}
	out, err := srv.Call(ctx, tool, json.RawMessage(`{"ticket_id":"CS-7"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "CS-7") {
		t.Errorf("result = %q", out)
	}
}

func TestToolErrorIsReportedNotSwallowed(t *testing.T) {
	url := serve(t, "tickets")
	pool, err := mcpx.Connect(context.Background(), cfgWith(map[string]*config.MCPServer{"tickets": {URL: url}}), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	srv, tool, _ := pool.Resolve("get_ticket")
	out, err := srv.Call(context.Background(), tool, json.RawMessage(`{"ticket_id":""}`))
	if err == nil {
		t.Fatal("a tool that reports isError must surface as an error")
	}
	// The message still has to reach the model, which is the only thing that
	// can act on it.
	if !strings.Contains(out, "ticket_id is required") {
		t.Errorf("output = %q", out)
	}
}

func TestAllowlistIsEnforcedClientSide(t *testing.T) {
	url := serve(t, "tickets")
	cfg := cfgWith(map[string]*config.MCPServer{
		"tickets": {URL: url, Tools: []string{"get_ticket"}},
	})
	pool, err := mcpx.Connect(context.Background(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	if got := pool.ToolNames(); len(got) != 1 || got[0] != "tickets__get_ticket" {
		t.Errorf("tools = %v; the allowlist should have hidden `secret`", got)
	}
	if _, _, err := pool.Resolve("secret"); err == nil {
		t.Error("a tool outside the allowlist must not be reachable")
	}
}

func TestTwoServersOfferingTheSameToolMustBeDisambiguated(t *testing.T) {
	cfg := cfgWith(map[string]*config.MCPServer{
		"a": {URL: serve(t, "a")},
		"b": {URL: serve(t, "b")},
	})
	pool, err := mcpx.Connect(context.Background(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	if _, _, err := pool.Resolve("get_ticket"); err == nil {
		t.Error("a bare name offered by two servers must be an error, not a coin toss")
	}
	srv, _, err := pool.Resolve("b.get_ticket")
	if err != nil || srv.Name != "b" {
		t.Errorf("qualifying by server should resolve: %v %v", srv, err)
	}
	// Qualified names are what the model sees, and they have to survive the
	// providers' [A-Za-z0-9_-] tool-name rule.
	for _, n := range pool.ToolNames() {
		if strings.ContainsAny(n, ".:/ ") {
			t.Errorf("tool name %q contains a character a provider will reject", n)
		}
	}
}

func TestAnUnreachableServerIsReportedNotFatal(t *testing.T) {
	// One dead server must not take the working ones down with it: the run
	// may not have needed it.
	cfg := cfgWith(map[string]*config.MCPServer{
		"good": {URL: serve(t, "good")},
		"dead": {Command: "/nonexistent/mcp-server-that-is-not-there"},
	})
	pool, err := mcpx.Connect(context.Background(), cfg, nil)
	if err != nil {
		t.Fatalf("Connect should not fail because one server did: %v", err)
	}
	defer pool.Close()

	if len(pool.Live()) != 1 || pool.Live()[0].Name != "good" {
		t.Errorf("live = %v", pool.Live())
	}
	var reported bool
	for _, s := range pool.Servers() {
		if s.Name == "dead" && s.Err != nil {
			reported = true
		}
	}
	if !reported {
		t.Error("the failure must be attached to the server, not discarded")
	}
}

func TestDisabledServersAreSkipped(t *testing.T) {
	cfg := cfgWith(map[string]*config.MCPServer{
		"off": {URL: serve(t, "off"), Disabled: true},
	})
	pool, err := mcpx.Connect(context.Background(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if len(pool.Servers()) != 0 {
		t.Errorf("a disabled server should not be dialled: %v", pool.Servers())
	}
}

func TestToolsBridgeToTheModelWithASchema(t *testing.T) {
	url := serve(t, "tickets")
	pool, err := mcpx.Connect(context.Background(), cfgWith(map[string]*config.MCPServer{"tickets": {URL: url}}), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	tools := pool.Tools()
	var get *struct{ ok bool }
	for _, tl := range tools {
		if tl.Name != "tickets__get_ticket" {
			continue
		}
		get = &struct{ ok bool }{true}
		var schema map[string]any
		if err := json.Unmarshal(tl.Schema, &schema); err != nil {
			t.Fatalf("schema is not JSON: %v", err)
		}
		if schema["type"] != "object" {
			t.Errorf("schema type = %v", schema["type"])
		}
		props, _ := schema["properties"].(map[string]any)
		if _, ok := props["ticket_id"]; !ok {
			t.Errorf("the tool's argument is missing from the schema: %v", schema)
		}
		// The model has to be able to tell which server a tool came from.
		if !strings.Contains(tl.Description, "tickets") {
			t.Errorf("description = %q", tl.Description)
		}
		out, err := tl.Call(context.Background(), json.RawMessage(`{"ticket_id":"X"}`))
		if err != nil || !strings.Contains(out, "ticket X") {
			t.Errorf("call through the bridge: %q %v", out, err)
		}
	}
	if get == nil {
		t.Fatalf("get_ticket was not bridged: %v", pool.ToolNames())
	}
}

func TestUnknownServerNameIsAnError(t *testing.T) {
	cfg := cfgWith(map[string]*config.MCPServer{"a": {URL: serve(t, "a")}})
	pool, err := mcpx.Connect(context.Background(), cfg, []string{"typo"})
	if pool != nil {
		defer pool.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "typo") {
		t.Errorf("err = %v", err)
	}
}

func TestFlattenRendersEveryContentKind(t *testing.T) {
	got := mcpx.Flatten(&mcp.CallToolResult{Content: []mcp.Content{
		&mcp.TextContent{Text: "first"},
		&mcp.ImageContent{MIMEType: "image/png", Data: []byte{1, 2, 3}},
		&mcp.TextContent{Text: "second"},
	}})
	for _, want := range []string{"first", "second", "not passed to the model"} {
		if !strings.Contains(got, want) {
			t.Errorf("Flatten() = %q, want it to contain %q", got, want)
		}
	}
}

func TestFlattenFallsBackToStructuredContent(t *testing.T) {
	got := mcpx.Flatten(&mcp.CallToolResult{
		StructuredContent: map[string]any{"rows": 3},
	})
	if !strings.Contains(got, "rows") {
		t.Errorf("a result with only structured content must still be readable: %q", got)
	}
}

func TestQualifiedName(t *testing.T) {
	if got := mcpx.QualifiedName("srv", "tool"); got != "srv__tool" {
		t.Errorf("QualifiedName = %q", got)
	}
}

// A ticket server reached by URL that admits only requests carrying its
// API key in a header, the key coming from the config.
func TestHeadersAuthenticateAURLServer(t *testing.T) {
	s := mcp.NewServer(&mcp.Implementation{Name: "tickets", Version: "1"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "get_ticket", Description: "Fetch a support ticket"},
		func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ticket"}}}, nil, nil
		})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-sn-apikey") != "k3y" {
			http.Error(w, "missing or wrong x-sn-apikey", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	for _, tc := range []struct {
		key  string
		live int
	}{{"k3y", 1}, {"wrong", 0}} {
		pool, err := mcpx.Connect(context.Background(), cfgWith(map[string]*config.MCPServer{
			"tickets": {URL: srv.URL, Headers: map[string]string{"x-sn-apikey": tc.key}},
		}), nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(pool.Live()); got != tc.live {
			t.Errorf("key %q: %d live servers, want %d (%v)", tc.key, got, tc.live, pool.Servers()[0].Err)
		}
		pool.Close()
	}
}
