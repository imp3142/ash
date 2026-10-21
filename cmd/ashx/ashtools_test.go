package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"ash/internal/llm"
)

// The model drafting a reply can ask ASH about the problem itself; each
// tool answers from the analysed attachments.
func TestASHToolsAnswerFromTheProblem(t *testing.T) {
	const dir = "../../a"
	if _, err := os.Stat(dir); err != nil {
		t.Skip("sample collection not present")
	}
	s := &server{base: options{db: "none.db", dir: "."}, cache: map[string]*analysed{}}
	a, _, err := s.analysis(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]llm.Tool{}
	for _, tl := range ashTools(s, a.p, &a.mu) {
		byName[tl.Name] = tl
		var schema map[string]any
		if err := json.Unmarshal(tl.Schema, &schema); err != nil || schema["type"] != "object" {
			t.Errorf("%s: schema is not an object schema: %v", tl.Name, err)
		}
	}
	call := func(name, input string) string {
		t.Helper()
		tl, ok := byName[name]
		if !ok {
			t.Fatalf("no tool %s", name)
		}
		out, err := tl.Call(context.Background(), json.RawMessage(input))
		if err != nil {
			t.Fatalf("%s(%s): %v", name, input, err)
		}
		return out
	}

	if got := call("ash__classifier_verdicts", `{"match": "saturation"}`); !strings.Contains(got, `"saturation.`) {
		t.Errorf("verdicts: %.300s", got)
	}
	// A counter comes back as its rate, not its count since start.
	if got := call("ash__feature", `{"select": "mysql.status.Com_select"}`); !strings.Contains(got, `"shown":"rate"`) || !strings.Contains(got, "/s") {
		t.Errorf("a counter is not shown as a rate: %.400s", got)
	}
	if got := call("ash__explain_cluster", `{"cluster": "device_pegged"}`); !strings.Contains(got, "cluster.device_pegged --") {
		t.Errorf("explain: %.300s", got)
	}
	if got := call("ash__search_rules", `{"query": "replica", "kind": "cluster"}`); !strings.Contains(got, "cluster.replica") {
		t.Errorf("search: %.300s", got)
	}
	if got := call("ash__describe_rule", `{"name": "saturation.cpu"}`); !strings.Contains(got, `"saturation.cpu"`) {
		t.Errorf("describe: %.300s", got)
	}
	// A bad request is the tool's error, for the model to correct.
	if _, err := byName["ash__explain_cluster"].Call(context.Background(), json.RawMessage(`{"cluster": "nonexistent"}`)); err == nil {
		t.Error("an unknown cluster should be an error")
	}
}
