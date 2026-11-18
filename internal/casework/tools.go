package casework

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"ash/internal/llm"
)

// The case__ tools: how the agents read and write the case graph. They are
// ASH's own and are never put behind the approval gate.

func caseTool(name, desc, schema string, call func(ctx context.Context, in json.RawMessage) (any, error)) llm.Tool {
	return llm.Tool{Name: "case__" + name, Description: desc, Schema: json.RawMessage(schema),
		Call: func(ctx context.Context, in json.RawMessage) (string, error) {
			out, err := call(ctx, in)
			if err != nil {
				return "", err
			}
			if s, ok := out.(string); ok {
				return s, nil
			}
			b, err := json.Marshal(out)
			return string(b), err
		}}
}

func (r *run) stateTool() llm.Tool {
	return caseTool("state", "The current case state: hypotheses, intents and their results, facts, findings, hints, data requests, todo and budget.",
		`{"type": "object", "properties": {}}`,
		func(context.Context, json.RawMessage) (any, error) { return r.state(), nil })
}

// hypothesis checks that id is one of this case's hypotheses.
func (r *run) hypothesis(id int64) (*Node, error) {
	n, err := r.e.Store.Node(r.id, id)
	if err != nil || n.Kind != KindHypothesis {
		return nil, fmt.Errorf("H%d is not a hypothesis of this case", id)
	}
	return n, nil
}

// assign creates an intent and queues it.
func (r *run) assign(title, instructions string, hyp int64, step int, by string) (int64, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return 0, fmt.Errorf("an intent needs a title saying what to check")
	}
	_, _, _, maxIntents := r.agents()
	if used := r.intentsUsed(); used >= maxIntents {
		return 0, fmt.Errorf("the intent budget is used up (%d of %d); conclude with what is known", used, maxIntents)
	}
	parent := r.e.goalID(r.id)
	if hyp != 0 {
		h, err := r.hypothesis(hyp)
		if err != nil {
			return 0, err
		}
		parent = h.ID
		if h.Status == "open" {
			h.Status = "investigating"
			r.e.updateNode(h)
		}
	}
	n := &Node{Case: r.id, Kind: KindIntent, Title: title, Body: strings.TrimSpace(instructions), Status: "queued",
		Parent: parent, Author: by, Data: mustJSON(intentData{Hypothesis: hyp, Assigned: by})}
	if err := r.e.addNode(n); err != nil {
		return 0, err
	}
	if step > 0 {
		if c, err := r.e.Store.Case(r.id); err == nil {
			for i := range c.Todo {
				if c.Todo[i].Step == step {
					c.Todo[i].Intent, c.Todo[i].Status = n.ID, "in_progress"
				}
			}
			r.e.saveCase(c)
		}
	}
	r.mu.Lock()
	r.assigned++
	r.investigating = true
	r.mu.Unlock()
	r.enqueue(n.ID)
	return n.ID, nil
}

func (r *run) dataRequestTool(role string) llm.Tool {
	return caseTool("propose_data_request",
		"Propose something to ask the customer for, when the deciding evidence is not in the attachments. Say exactly what to "+
			"collect and how (tool, options, when to run it), and why it would decide the question.",
		`{"type": "object", "required": ["what", "why"], "properties": {
			"what": {"type": "string", "description": "e.g. a pt-stalk capture taken during the next stall"},
			"why": {"type": "string"},
			"how": {"type": "string", "description": "the exact commands or options, e.g. pt-stalk --function=status --variable=Threads_running --threshold=50 --cycles=5"}}}`,
		func(_ context.Context, raw json.RawMessage) (any, error) {
			var in struct{ What, Why, How string }
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, err
			}
			if strings.TrimSpace(in.What) == "" {
				return nil, fmt.Errorf("say what to collect")
			}
			n := &Node{Case: r.id, Kind: KindDataRequest, Title: strings.TrimSpace(in.What), Status: "proposed",
				Parent: r.e.goalID(r.id), Author: role, Data: mustJSON(requestData{Why: in.Why, How: in.How})}
			if err := r.e.addNode(n); err != nil {
				return nil, err
			}
			return fmt.Sprintf("recorded data request D%d", n.ID), nil
		})
}

func (r *run) plannerTools() []llm.Tool {
	return []llm.Tool{
		r.stateTool(),
		caseTool("add_hypothesis",
			"Add a hypothesis: a candidate cause or contributing condition the data could confirm or refute, grounded in the brief.",
			`{"type": "object", "required": ["title", "rationale"], "properties": {
				"title": {"type": "string", "description": "e.g. Redo log too small for the write rate: checkpoint age hits the async flush point"},
				"rationale": {"type": "string", "description": "what in the brief points to it, and what would confirm or refute it"}}}`,
			func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct{ Title, Rationale string }
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, err
				}
				if strings.TrimSpace(in.Title) == "" {
					return nil, fmt.Errorf("a hypothesis needs a title")
				}
				n := &Node{Case: r.id, Kind: KindHypothesis, Title: strings.TrimSpace(in.Title), Body: in.Rationale,
					Status: "open", Parent: r.e.goalID(r.id), Author: "planner"}
				if err := r.e.addNode(n); err != nil {
					return nil, err
				}
				return fmt.Sprintf("added hypothesis H%d", n.ID), nil
			}),
		caseTool("assign_intent",
			"Assign one bounded check to a worker. Say what to measure, with which ASH tools if you know, and what result would "+
				"confirm or refute the hypothesis. Workers run in parallel; assign only checks whose prerequisites are met.",
			`{"type": "object", "required": ["title", "instructions"], "properties": {
				"title": {"type": "string"},
				"instructions": {"type": "string"},
				"hypothesis_id": {"type": "integer", "description": "the hypothesis it tests, without the H"},
				"todo_step": {"type": "integer", "description": "the todo step it carries out, if any"}}}`,
			func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct {
					Title, Instructions string
					Hyp                 int64 `json:"hypothesis_id"`
					Step                int   `json:"todo_step"`
				}
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, err
				}
				id, err := r.assign(in.Title, in.Instructions, in.Hyp, in.Step, "planner")
				if err != nil {
					return nil, err
				}
				return fmt.Sprintf("assigned intent I%d", id), nil
			}),
		caseTool("close_hypothesis",
			"Settle a hypothesis: confirmed, refuted, inconclusive (the data at hand cannot decide it) or dropped (no longer worth checking).",
			`{"type": "object", "required": ["hypothesis_id", "status", "reason"], "properties": {
				"hypothesis_id": {"type": "integer"},
				"status": {"type": "string", "enum": ["confirmed", "refuted", "inconclusive", "dropped"]},
				"reason": {"type": "string"}}}`,
			func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct {
					Hyp    int64 `json:"hypothesis_id"`
					Status string
					Reason string
				}
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, err
				}
				switch in.Status {
				case "confirmed", "refuted", "inconclusive", "dropped":
				default:
					return nil, fmt.Errorf("status %q: want confirmed, refuted, inconclusive or dropped", in.Status)
				}
				h, err := r.hypothesis(in.Hyp)
				if err != nil {
					return nil, err
				}
				h.Status = in.Status
				if in.Reason != "" {
					h.Body = strings.TrimSpace(h.Body + "\n\nClosed by the planner: " + in.Reason)
				}
				if err := r.e.updateNode(h); err != nil {
					return nil, err
				}
				return fmt.Sprintf("H%d is %s", h.ID, h.Status), nil
			}),
		caseTool("set_todo",
			"Replace the todo list: the ordered steps of the investigation, kept across wakes. Record a dependent sequence once, "+
				"then assign one step at a time as its prerequisite is met.",
			`{"type": "object", "required": ["items"], "properties": {"items": {"type": "array", "items": {"type": "object",
				"required": ["step", "title", "status"], "properties": {
					"step": {"type": "integer"}, "title": {"type": "string"},
					"status": {"type": "string", "enum": ["pending", "in_progress", "done", "blocked", "dropped"]},
					"needs": {"type": "string"}, "intent": {"type": "integer"}}}}}}`,
			func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct{ Items []TodoItem }
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, err
				}
				if len(in.Items) > 40 {
					return nil, fmt.Errorf("keep the todo list under 40 steps")
				}
				sort.SliceStable(in.Items, func(i, j int) bool { return in.Items[i].Step < in.Items[j].Step })
				c, err := r.e.Store.Case(r.id)
				if err != nil {
					return nil, err
				}
				c.Todo = in.Items
				if err := r.e.saveCase(c); err != nil {
					return nil, err
				}
				return fmt.Sprintf("todo list has %d steps", len(in.Items)), nil
			}),
		r.dataRequestTool("planner"),
		caseTool("conclude",
			"End the investigation and have the reply drafted: the hypotheses are settled, or what is left cannot be settled with the data at hand.",
			`{"type": "object", "required": ["reason"], "properties": {"reason": {"type": "string"}}}`,
			func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct{ Reason string }
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, err
				}
				r.mu.Lock()
				r.concluded = strings.TrimSpace(in.Reason)
				if r.concluded == "" {
					r.concluded = "concluded"
				}
				r.mu.Unlock()
				r.say("planner", "concluded", r.concluded)
				return "concluded; the reply will be drafted once running intents finish", nil
			}),
	}
}

func (r *run) workerTools(intent int64) []llm.Tool {
	role := "worker"
	return []llm.Tool{
		r.stateTool(),
		caseTool("record_fact",
			"Record one observation you established, with its evidence (the tool and the figures), and which hypotheses it supports or contradicts.",
			`{"type": "object", "required": ["fact", "evidence"], "properties": {
				"fact": {"type": "string", "description": "e.g. Checkpoint age reaches 92% of the async flush point during each stall"},
				"evidence": {"type": "string", "description": "e.g. ash__evaluate {mysql.innodb.checkpoint_age.max}/{...} = 0.92 at 10:42:13"},
				"supports": {"type": "array", "items": {"type": "integer"}},
				"contradicts": {"type": "array", "items": {"type": "integer"}}}}`,
			func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct {
					Fact, Evidence        string
					Supports, Contradicts []int64
				}
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, err
				}
				if strings.TrimSpace(in.Fact) == "" {
					return nil, fmt.Errorf("state the fact")
				}
				for _, h := range append(append([]int64{}, in.Supports...), in.Contradicts...) {
					if _, err := r.hypothesis(h); err != nil {
						return nil, err
					}
				}
				n := &Node{Case: r.id, Kind: KindFact, Title: strings.TrimSpace(in.Fact), Parent: intent, Author: role,
					Data: mustJSON(factData{Evidence: in.Evidence, Supports: in.Supports, Contradicts: in.Contradicts})}
				if err := r.e.addNode(n); err != nil {
					return nil, err
				}
				for _, h := range in.Supports {
					r.e.Store.AddEdge(r.id, n.ID, h, "supports")
				}
				for _, h := range in.Contradicts {
					r.e.Store.AddEdge(r.id, n.ID, h, "contradicts")
				}
				return fmt.Sprintf("recorded fact F%d", n.ID), nil
			}),
		caseTool("record_finding",
			"Record that your intent settled a hypothesis: confirmed, refuted or inconclusive, with the reasoning.",
			`{"type": "object", "required": ["hypothesis_id", "verdict", "summary"], "properties": {
				"hypothesis_id": {"type": "integer"},
				"verdict": {"type": "string", "enum": ["confirmed", "refuted", "inconclusive"]},
				"summary": {"type": "string"}}}`,
			func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct {
					Hyp     int64 `json:"hypothesis_id"`
					Verdict string
					Summary string
				}
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, err
				}
				switch in.Verdict {
				case "confirmed", "refuted", "inconclusive":
				default:
					return nil, fmt.Errorf("verdict %q: want confirmed, refuted or inconclusive", in.Verdict)
				}
				h, err := r.hypothesis(in.Hyp)
				if err != nil {
					return nil, err
				}
				n := &Node{Case: r.id, Kind: KindFinding, Title: in.Verdict + ": " + h.Title, Body: in.Summary,
					Status: in.Verdict, Parent: intent, Author: role, Data: mustJSON(findingData{Hypothesis: h.ID, Verdict: in.Verdict})}
				if err := r.e.addNode(n); err != nil {
					return nil, err
				}
				rel := map[string]string{"confirmed": "proves", "refuted": "refutes", "inconclusive": "examines"}[in.Verdict]
				r.e.Store.AddEdge(r.id, n.ID, h.ID, rel)
				h.Status = in.Verdict
				r.e.updateNode(h)
				return fmt.Sprintf("recorded finding: H%d %s", h.ID, in.Verdict), nil
			}),
		r.dataRequestTool(role),
		caseTool("search_worker_traces",
			"Search what other workers on this case did and saw -- their tool calls and results -- by keywords. Your own steps are left out.",
			`{"type": "object", "required": ["query"], "properties": {"query": {"type": "string"}, "limit": {"type": "integer"}}}`,
			func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct {
					Query string
					Limit int
				}
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, err
				}
				if in.Limit <= 0 || in.Limit > 30 {
					in.Limit = 15
				}
				acts, err := r.e.Store.Activity(r.id, ActivityQuery{Search: in.Query, ExcludeIntent: intent,
					Kinds: []string{"result", "summary", "text"}, Limit: 500})
				if err != nil {
					return nil, err
				}
				var out []map[string]any
				for i := len(acts) - 1; i >= 0 && len(out) < in.Limit; i-- {
					a := acts[i]
					if a.Intent == 0 {
						continue
					}
					out = append(out, map[string]any{"intent_id": a.Intent, "step_id": a.ID, "role": a.Role, "kind": a.Kind, "text": clipText(a.Text, 400)})
				}
				if len(out) == 0 {
					return "no other worker's steps match", nil
				}
				return out, nil
			}),
		caseTool("get_worker_trace",
			"Read another worker's steps in full: every step of an intent, or only the step ids you name.",
			`{"type": "object", "required": ["intent_id"], "properties": {
				"intent_id": {"type": "integer"},
				"step_ids": {"type": "array", "items": {"type": "integer"}}}}`,
			func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct {
					Intent int64   `json:"intent_id"`
					Steps  []int64 `json:"step_ids"`
				}
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, err
				}
				acts, err := r.e.Store.Activity(r.id, ActivityQuery{Intent: in.Intent, Limit: 400})
				if err != nil {
					return nil, err
				}
				want := map[int64]bool{}
				for _, s := range in.Steps {
					want[s] = true
				}
				var b strings.Builder
				for _, a := range acts {
					if len(want) > 0 && !want[a.ID] {
						continue
					}
					fmt.Fprintf(&b, "[%d %s %s] %s\n", a.ID, a.Role, a.Kind, a.Text)
					if a.Kind == "result" && len(a.Data) > 0 {
						var d struct{ Output string }
						json.Unmarshal(a.Data, &d)
						if d.Output != "" {
							fmt.Fprintf(&b, "%s\n", clipText(d.Output, 3000))
						}
					}
				}
				if b.Len() == 0 {
					return fmt.Sprintf("intent I%d has no matching steps", in.Intent), nil
				}
				return clipText(b.String(), 16000), nil
			}),
	}
}

func (r *run) chatTools() []llm.Tool {
	return []llm.Tool{
		r.stateTool(),
		caseTool("add_hint",
			"Record the engineer's direction for the planner, in their words. The planner treats hints as outranking its own plan.",
			`{"type": "object", "required": ["hint"], "properties": {"hint": {"type": "string"}}}`,
			func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct{ Hint string }
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, err
				}
				n, err := r.e.Hint(r.id, in.Hint)
				if err != nil {
					return nil, err
				}
				return fmt.Sprintf("recorded hint %d; the planner will act on it when the investigation runs", n.ID), nil
			}),
		caseTool("assign_intent",
			"Have a worker check something now, as the engineer asked.",
			`{"type": "object", "required": ["title", "instructions"], "properties": {
				"title": {"type": "string"}, "instructions": {"type": "string"}, "hypothesis_id": {"type": "integer"}}}`,
			func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct {
					Title, Instructions string
					Hyp                 int64 `json:"hypothesis_id"`
				}
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, err
				}
				id, err := r.assign(in.Title, in.Instructions, in.Hyp, 0, "engineer")
				if err != nil {
					return nil, err
				}
				r.startStatus()
				return fmt.Sprintf("assigned intent I%d", id), nil
			}),
		caseTool("revise_draft", "Have the reply drafted again with the engineer's instructions.",
			`{"type": "object", "required": ["instructions"], "properties": {"instructions": {"type": "string"}}}`,
			func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct{ Instructions string }
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, err
				}
				if err := r.e.Revise(r.id, in.Instructions); err != nil {
					return nil, err
				}
				return "the reporter will redraft the reply", nil
			}),
		caseTool("investigate", "Start or continue the investigation: the planner wakes and assigns work.",
			`{"type": "object", "properties": {"anyway": {"type": "boolean", "description": "investigate although stage #4 declined; only when the engineer says so"}}}`,
			func(_ context.Context, raw json.RawMessage) (any, error) {
				var in struct{ Anyway bool }
				json.Unmarshal(raw, &in)
				if err := r.e.Investigate(r.id, in.Anyway); err != nil {
					return nil, err
				}
				return "the investigation is running", nil
			}),
		r.dataRequestTool("assistant"),
	}
}

// startStatus marks the case investigating when work is assigned outside a
// planner wake, so the page shows it running.
func (r *run) startStatus() {
	c, err := r.e.Store.Case(r.id)
	if err != nil {
		return
	}
	if c.Status != StatusInvestigating {
		c.Status = StatusInvestigating
		r.e.saveCase(c)
	}
}
