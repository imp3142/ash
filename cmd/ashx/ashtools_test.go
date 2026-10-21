package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"ash/internal/config"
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
	// ASH analyses; it does not hand over samples. A counter is analysed
	// as its rate, with a tested trend.
	got := call("ash__analyse_series", `{"select": "mysql.status.Com_select", "threshold": 0}`)
	for _, want := range []string{"rate per second of a cumulative counter", `"p_value"`, `"direction"`, `"share_of_samples"`, `"p95"`} {
		if !strings.Contains(got, want) {
			t.Errorf("analyse_series lacks %s: %.500s", want, got)
		}
	}
	if strings.Contains(got, `"points"`) || strings.Contains(got, `"series"`) {
		t.Errorf("analyse_series returned raw samples: %.300s", got)
	}
	// Several instances: the spread first.
	if got := call("ash__analyse_series", `{"select": "os.cpu.percpu_idle_pct"}`); !strings.Contains(got, `"spread"`) {
		t.Errorf("instanced analysis: %.300s", got)
	}
	// A derived quantity, computed by ASH.
	if got := call("ash__evaluate", `{"expr": "{mysql.status.Innodb_buffer_pool_reads.slope} / max(1, {mysql.status.Innodb_buffer_pool_read_requests.slope})"}`); !strings.Contains(got, `"value"`) {
		t.Errorf("evaluate: %.300s", got)
	}
	// What moves with a symptom, computed by ASH.
	if got := call("ash__correlate", `{"metric": "mysql.status.Threads_running", "candidates": ["mysql.status.Questions", "os.cpu.iowait_pct"]}`); !strings.Contains(got, `"verdict"`) || !strings.Contains(got, "first differences") {
		t.Errorf("correlate: %.400s", got)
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

// The length instruction rides at the end of the system prompt, from the
// flag or, without one, from the config.
func TestBrevityReachesTheSystemPrompt(t *testing.T) {
	cfg := &config.Config{Solve: config.Solve{Brevity: "brief"}}
	p, err := systemPrompt(cfg, &options{})
	if err != nil || !strings.HasSuffix(strings.TrimSpace(p), "points those rules require.") {
		t.Errorf("config brevity: %v\n…%s", err, p[max(0, len(p)-200):])
	}
	p, err = systemPrompt(cfg, &options{brevity: "terse"})
	if err != nil || !strings.Contains(p, "## Length: terse") || strings.Contains(p, "## Length: brief") {
		t.Errorf("the flag must win over the config: %v", err)
	}
	if p, _ := systemPrompt(&config.Config{}, &options{}); strings.Contains(p, "## Length") {
		t.Error("normal adds nothing")
	}
}
