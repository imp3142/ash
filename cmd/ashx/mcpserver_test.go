package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The tests talk to the server through a real client session, so the tool
// schemas and results are checked as a host would see them.
func mcpSession(t *testing.T, db string) *mcp.ClientSession {
	t.Helper()
	s := &server{base: options{db: db, dir: "."}, cache: map[string]*analysed{}}
	ct, st := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := s.mcpServer().Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := c.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	return res
}

func text(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func TestMCPToolsAreReadOnly(t *testing.T) {
	cs := mcpSession(t, "none.db")
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"analyse_collection": true, "classifier_verdicts": true, "feature_series": true,
		"search_rules": true, "describe_rule": true, "find_collections": true}
	for _, tool := range res.Tools {
		if !want[tool.Name] {
			t.Errorf("unexpected tool %q", tool.Name)
		}
		delete(want, tool.Name)
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("%s is not marked read-only", tool.Name)
		}
	}
	for name := range want {
		t.Errorf("tool %q is missing", name)
	}
}

func TestMCPCatalogue(t *testing.T) {
	cs := mcpSession(t, "none.db")
	res := call(t, cs, "search_rules", map[string]any{"query": "saturation", "kind": "classifiers"})
	if res.IsError {
		t.Fatal(text(res))
	}
	var out searchOut
	raw, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Matches) == 0 {
		t.Fatal("no classifier matches 'saturation'")
	}
	for _, m := range out.Matches {
		if m.Kind != "classifier" || m.Pack == "" {
			t.Errorf("bad match %+v", m)
		}
	}

	name := out.Matches[0].Name
	res = call(t, cs, "describe_rule", map[string]any{"name": name})
	if res.IsError || !strings.Contains(text(res), `"definition"`) {
		t.Errorf("describe_rule %s: %s", name, text(res))
	}
	res = call(t, cs, "describe_rule", map[string]any{"name": "no.such.rule"})
	if !res.IsError {
		t.Error("an unknown rule should be a tool error")
	}
}

// A bad directory is the model's mistake to correct, so it comes back as a
// tool error it can read, not as a protocol failure.
func TestMCPBadDirectoryIsAToolError(t *testing.T) {
	cs := mcpSession(t, "none.db")
	res := call(t, cs, "analyse_collection", map[string]any{"dir": "/no/such/collection"})
	if !res.IsError {
		t.Fatalf("expected a tool error, got %s", text(res))
	}
}

// With no history there are no precedents, and the decline has to be the
// first thing the model reads.
func TestMCPDeclineLeadsTheBrief(t *testing.T) {
	const dir = "../../a"
	if _, err := os.Stat(dir); err != nil {
		t.Skip("sample collection not present")
	}
	cs := mcpSession(t, "none.db")
	res := call(t, cs, "analyse_collection", map[string]any{"dir": dir})
	if res.IsError {
		t.Fatal(text(res))
	}
	body := text(res)
	if !strings.HasPrefix(body, "ASH stage #4 DECLINED") {
		t.Errorf("the brief does not open with the decline:\n%.300s", body)
	}
	if !strings.Contains(body, "# New problem") {
		t.Error("the brief itself is missing")
	}
	if !strings.Contains(body, "decision: **declined**") || !strings.Contains(body, "History: none.db does not exist") {
		t.Errorf("the brief does not record the decline and its cause:\n%.600s", body)
	}
	if res.StructuredContent != nil {
		t.Error("structured content would let a host show the model a summary instead of the brief")
	}

	res = call(t, cs, "classifier_verdicts", map[string]any{"dir": dir, "match": "saturation"})
	if res.IsError || !strings.Contains(text(res), "saturation.") {
		t.Errorf("classifier_verdicts: %.300s", text(res))
	}

	p, err := cs.GetPrompt(context.Background(), &mcp.GetPromptParams{Name: "diagnose", Arguments: map[string]string{"dir": dir}})
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Messages[0].Content.(*mcp.TextContent).Text; !strings.Contains(got, `analyse_collection with dir "../../a"`) {
		t.Errorf("prompt does not point at the tool:\n%s", got)
	}
}
