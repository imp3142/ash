// Package mcpx connects ASH to the MCP servers named in its config and turns
// their tools into things a model can call.
//
// The name is mcpx rather than mcp so it does not collide with the SDK's own
// package in files that use both.
package mcpx

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"ash/internal/config"
	"ash/internal/llm"
)

// DefaultCallTimeout bounds one tool call.
const DefaultCallTimeout = 2 * time.Minute

// Pool is a set of connected MCP servers.
type Pool struct {
	servers []*Server
}

// Server is one connected MCP server.
type Server struct {
	Name    string
	Spec    *config.MCPServer
	Session *mcp.ClientSession
	Tools   []*mcp.Tool
	cfg     *config.Config
	// Err records why this server is unusable, when it is. A server that
	// will not start is reported rather than fatal: the others may be all
	// the run needed.
	Err error
}

// headerTransport adds the configured headers to every request to a URL
// server: an API key such as x-sn-apikey, or whatever a gateway asks for.
type headerTransport struct {
	base    http.RoundTripper
	headers map[string]string
}

func (t headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if len(t.headers) == 0 {
		return t.base.RoundTrip(req)
	}
	r := req.Clone(req.Context())
	for k, v := range t.headers {
		r.Header.Set(k, v)
	}
	return t.base.RoundTrip(r)
}

// Connect dials every enabled server in the config. Servers that fail to
// start are returned in the pool carrying their error, so the caller can say
// which ones are missing instead of failing the whole command.
func Connect(ctx context.Context, cfg *config.Config, only []string) (*Pool, error) {
	want := map[string]bool{}
	for _, n := range only {
		want[n] = true
	}
	p := &Pool{}
	for _, name := range cfg.ServerNames() {
		spec := cfg.MCPServers[name]
		if spec.Disabled && len(want) == 0 {
			continue
		}
		if len(want) > 0 && !want[name] {
			continue
		}
		s := &Server{Name: name, Spec: spec, cfg: cfg}
		p.servers = append(p.servers, s)
		if err := s.connect(ctx); err != nil {
			s.Err = err
		}
	}
	if len(want) > 0 {
		for _, n := range only {
			if _, ok := cfg.MCPServers[n]; !ok {
				return p, fmt.Errorf("unknown MCP server %q (have: %s)", n,
					strings.Join(cfg.ServerNames(), ", "))
			}
		}
	}
	return p, nil
}

// httpBase is the transport under a URL server's headers and login: the
// configured proxy, and no certificate check when the server is marked
// insecure.
func (s *Server) httpBase() (http.RoundTripper, error) {
	proxy := ""
	if s.cfg != nil {
		proxy = s.cfg.Proxy
	}
	c, err := (&config.Config{Proxy: proxy}).HTTPClient("", 0, s.Spec.Insecure)
	if err != nil {
		return nil, err
	}
	return c.Transport, nil
}

func (s *Server) connect(ctx context.Context) error {
	client := mcp.NewClient(&mcp.Implementation{
		Name:    "ash",
		Title:   "ASH -- Percona support ticket analysis",
		Version: "0.1",
	}, nil)

	var transport mcp.Transport
	switch {
	case s.Spec.URL != "":
		base, err := s.httpBase()
		if err != nil {
			return err
		}
		var rt http.RoundTripper = headerTransport{base, s.Spec.HeaderValues()}
		if s.Spec.Auth != nil {
			src, err := newOAuthSource(ctx, s.Spec)
			if err != nil {
				return err
			}
			rt = bearerTransport{base: rt, src: src}
		}
		if s.Spec.Transport == "sse" {
			transport = &mcp.SSEClientTransport{Endpoint: s.Spec.URL, HTTPClient: &http.Client{Transport: rt}}
		} else {
			transport = &mcp.StreamableClientTransport{Endpoint: s.Spec.URL, HTTPClient: &http.Client{Transport: rt}}
		}
	default:
		cmd := exec.CommandContext(ctx, s.Spec.Command, s.Spec.Args...)
		// The server inherits this process's environment plus whatever the
		// config adds, so a token already exported in the shell keeps
		// working without being written into the file.
		cmd.Env = os.Environ()
		for k, v := range s.Spec.Env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		cmd.Stderr = os.Stderr
		transport = &mcp.CommandTransport{Command: cmd}
	}

	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return err
	}
	s.Session = session

	res, err := session.ListTools(ctx, nil)
	if err != nil {
		session.Close()
		s.Session = nil
		return fmt.Errorf("tools/list: %w", err)
	}
	for _, t := range res.Tools {
		if s.allowed(t.Name) {
			s.Tools = append(s.Tools, t)
		}
	}
	sort.Slice(s.Tools, func(i, j int) bool { return s.Tools[i].Name < s.Tools[j].Name })
	return nil
}

func (s *Server) allowed(name string) bool {
	if len(s.Spec.Tools) == 0 {
		return true
	}
	for _, t := range s.Spec.Tools {
		if t == name {
			return true
		}
	}
	return false
}

// Servers lists every server the pool tried, connected or not.
func (p *Pool) Servers() []*Server { return p.servers }

// Live lists the servers that connected.
func (p *Pool) Live() []*Server {
	var out []*Server
	for _, s := range p.servers {
		if s.Err == nil && s.Session != nil {
			out = append(out, s)
		}
	}
	return out
}

// Close shuts every session down.
func (p *Pool) Close() {
	for _, s := range p.servers {
		if s.Session != nil {
			s.Session.Close()
		}
	}
}

// Tools presents every allowed tool on every live server as an llm.Tool.
//
// Names are qualified with the server they came from, because two servers may
// both offer a "search" and the model has to be able to say which one it
// means. The qualified name uses a double underscore: tool names are
// constrained to [A-Za-z0-9_-] by the providers, so a dot would not survive.
func (p *Pool) Tools() []llm.Tool {
	var out []llm.Tool
	for _, s := range p.Live() {
		for _, t := range s.Tools {
			out = append(out, s.tool(t))
		}
	}
	return out
}

func (s *Server) tool(t *mcp.Tool) llm.Tool {
	schema, err := json.Marshal(t.InputSchema)
	if err != nil || len(schema) == 0 || string(schema) == "null" {
		schema = json.RawMessage(`{"type":"object","properties":{}}`)
	}
	name := t.Name
	desc := t.Description
	return llm.Tool{
		Name:        QualifiedName(s.Name, t.Name),
		Description: strings.TrimSpace(desc + "\n(MCP server: " + s.Name + ")"),
		Schema:      schema,
		Call: func(ctx context.Context, input json.RawMessage) (string, error) {
			return s.Call(ctx, name, input)
		},
	}
}

// QualifiedName is how a tool is addressed once several servers are in play.
func QualifiedName(server, tool string) string { return server + "__" + tool }

// Call invokes one tool and flattens the result to text.
func (s *Server) Call(ctx context.Context, tool string, input json.RawMessage) (string, error) {
	if s.Session == nil {
		return "", fmt.Errorf("MCP server %q is not connected", s.Name)
	}
	var args any
	if len(input) > 0 {
		if err := json.Unmarshal(input, &args); err != nil {
			return "", fmt.Errorf("arguments are not valid JSON: %w", err)
		}
	}
	timeout := DefaultCallTimeout
	if s.Spec.TimeoutSeconds > 0 {
		timeout = time.Duration(s.Spec.TimeoutSeconds) * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, err := s.Session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return "", err
	}
	text := Flatten(res)
	if res.IsError {
		// The protocol reports tool failure in the result, not as a
		// transport error, and the distinction matters: the model should see
		// the message and may be able to recover from it.
		return text, fmt.Errorf("%s", firstLine(text))
	}
	return text, nil
}

// Flatten renders an MCP tool result as the text a model will read.
func Flatten(res *mcp.CallToolResult) string {
	var parts []string
	for _, c := range res.Content {
		switch v := c.(type) {
		case *mcp.TextContent:
			parts = append(parts, v.Text)
		case *mcp.ResourceLink:
			parts = append(parts, fmt.Sprintf("[resource %s %s]", v.URI, v.Name))
		case *mcp.EmbeddedResource:
			if v.Resource != nil && v.Resource.Text != "" {
				parts = append(parts, v.Resource.Text)
			}
		case *mcp.ImageContent:
			parts = append(parts, fmt.Sprintf("[image %s, %d bytes -- not passed to the model]",
				v.MIMEType, len(v.Data)))
		case *mcp.AudioContent:
			parts = append(parts, fmt.Sprintf("[audio %s, %d bytes -- not passed to the model]",
				v.MIMEType, len(v.Data)))
		default:
			parts = append(parts, fmt.Sprintf("[%T]", c))
		}
	}
	if len(parts) == 0 && res.StructuredContent != nil {
		if b, err := json.MarshalIndent(res.StructuredContent, "", "  "); err == nil {
			parts = append(parts, string(b))
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// Resolve finds the server and tool named by a "server.tool", "server__tool"
// or bare "tool" reference.
func (p *Pool) Resolve(ref string) (*Server, string, error) {
	if ref == "" {
		return nil, "", fmt.Errorf("no tool named")
	}
	server, tool := split(ref)
	var hits []*Server
	var hitTool string
	for _, s := range p.Live() {
		if server != "" && s.Name != server {
			continue
		}
		for _, t := range s.Tools {
			if t.Name == tool {
				hits = append(hits, s)
				hitTool = t.Name
			}
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], hitTool, nil
	case 0:
		return nil, "", fmt.Errorf("no MCP server offers a tool %q (available: %s)",
			ref, strings.Join(p.ToolNames(), ", "))
	default:
		var names []string
		for _, s := range hits {
			names = append(names, QualifiedName(s.Name, tool))
		}
		return nil, "", fmt.Errorf("tool %q is ambiguous: %s", ref, strings.Join(names, ", "))
	}
}

func split(ref string) (server, tool string) {
	if i := strings.Index(ref, "__"); i > 0 {
		return ref[:i], ref[i+2:]
	}
	if i := strings.Index(ref, "."); i > 0 {
		return ref[:i], ref[i+1:]
	}
	return "", ref
}

// ToolNames lists every callable tool, qualified.
func (p *Pool) ToolNames() []string {
	var out []string
	for _, s := range p.Live() {
		for _, t := range s.Tools {
			out = append(out, QualifiedName(s.Name, t.Name))
		}
	}
	sort.Strings(out)
	return out
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	if s == "" {
		return "the tool reported an error with no message"
	}
	return s
}
