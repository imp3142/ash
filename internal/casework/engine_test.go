package casework

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ash/internal/config"
	"ash/internal/guard"
	"ash/internal/llm"
)

// fake is a scripted model: it calls the tools its role's script names, in
// order, and answers with a fixed text.
type fake struct {
	role string
	t    *testing.T
	mu   *sync.Mutex
	log  *[]string
	wake *int
}

func (f *fake) Name() string  { return "fake" }
func (f *fake) Model() string { return "fake-1" }

func call(ctx context.Context, req llm.Request, name, input string) (string, error) {
	for _, t := range req.Tools {
		if t.Name == name {
			step := &llm.Step{Tool: name, Input: input}
			if req.Progress != nil {
				req.Progress(llm.Event{Kind: "call", Step: step})
			}
			out, err := t.Call(ctx, json.RawMessage(input))
			if req.Progress != nil {
				s := *step
				s.Output = out
				if err != nil {
					s.Error = err.Error()
				}
				req.Progress(llm.Event{Kind: "result", Step: &s})
			}
			return out, err
		}
	}
	return "", fmt.Errorf("no tool %s", name)
}

func (f *fake) Chat(ctx context.Context, req llm.Request) (*llm.Response, error) {
	f.mu.Lock()
	*f.log = append(*f.log, f.role)
	f.mu.Unlock()
	switch f.role {
	case "planner":
		f.mu.Lock()
		*f.wake++
		n := *f.wake
		f.mu.Unlock()
		if n == 1 {
			out, err := call(ctx, req, "case__add_hypothesis", `{"title":"IO saturation","rationale":"cluster io"}`)
			if err != nil {
				return nil, err
			}
			var id int64
			fmt.Sscanf(out, "added hypothesis H%d", &id)
			if _, err := call(ctx, req, "case__assign_intent", fmt.Sprintf(`{"title":"check await","instructions":"x","hypothesis_id":%d}`, id)); err != nil {
				return nil, err
			}
			return &llm.Response{Text: "assigned one check"}, nil
		}
		if !strings.Contains(req.Prompt, "[confirmed]") {
			f.t.Errorf("the planner's second wake did not see the finding:\n%s", req.Prompt)
		}
		call(ctx, req, "case__conclude", `{"reason":"settled"}`)
		return &llm.Response{Text: "done"}, nil
	case "worker":
		if !strings.Contains(req.Prompt, "# Your intent") {
			f.t.Error("worker prompt has no intent")
		}
		var h int64
		fmt.Sscanf(req.Prompt[strings.Index(req.Prompt, "### H"):], "### H%d", &h)
		if _, err := call(ctx, req, "case__record_fact", fmt.Sprintf(`{"fact":"await 40ms","evidence":"ash__analyse_series","supports":[%d]}`, h)); err != nil {
			return nil, err
		}
		if _, err := call(ctx, req, "case__record_finding", fmt.Sprintf(`{"hypothesis_id":%d,"verdict":"confirmed","summary":"yes"}`, h)); err != nil {
			return nil, err
		}
		// A write tool is denied without asking anyone.
		if _, err := call(ctx, req, "tickets__add_comment", `{}`); err == nil || !strings.Contains(err.Error(), "denied") {
			f.t.Errorf("a write tool was not denied: %v", err)
		}
		return &llm.Response{Text: "IO is saturated"}, nil
	case "reporter":
		if !strings.Contains(req.Prompt, "await 40ms") {
			f.t.Error("the reporter did not see the fact")
		}
		text := "Dear customer, your disk is saturated."
		if strings.Contains(req.Prompt, "shorter") {
			text = "Disk saturated."
		}
		return &llm.Response{Text: text, Provider: "fake", Model: "fake-1"}, nil
	case "chat":
		if _, err := call(ctx, req, "case__add_hint", `{"hint":"they use EBS gp2"}`); err != nil {
			return nil, err
		}
		return &llm.Response{Text: "Noted the hint."}, nil
	}
	return &llm.Response{Text: "?"}, nil
}

type fakeBackend struct {
	t       *testing.T
	mu      sync.Mutex
	log     []string
	wake    int
	written int
}

func (b *fakeBackend) Prepare(context.Context, *Case, func(string)) (*Prepared, error) {
	return &Prepared{
		Brief:       "# Brief\n\ncluster io 0.9",
		ReplySystem: "Write a reply.",
		Decision:    "answer",
		MCP: []llm.Tool{{Name: "tickets__add_comment", Call: func(context.Context, json.RawMessage) (string, error) {
			b.mu.Lock()
			b.written++
			b.mu.Unlock()
			return "posted", nil
		}}},
	}, nil
}

func (b *fakeBackend) Client(role string) (llm.Client, error) {
	return &fake{role: role, t: b.t, mu: &b.mu, log: &b.log, wake: &b.wake}, nil
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestEngine(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "cases.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	be := &fakeBackend{t: t}
	bus := NewBus()
	events, unsub := bus.Subscribe(0)
	defer unsub()
	e := NewEngine(st, be, guard.NewGate(time.Second), bus, func() Settings {
		return Settings{Agents: config.Agents{Workers: 2}}
	})

	c := &Case{Ticket: "CS0001", Dir: "/nowhere"}
	if err := st.CreateCase(c); err != nil {
		t.Fatal(err)
	}
	if err := e.Investigate(c.ID, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the draft", func() bool {
		got, _ := st.Case(c.ID)
		return got.Status == StatusDrafted
	})
	got, _ := st.Case(c.ID)
	if got.Draft != "Dear customer, your disk is saturated." || got.DraftMeta == nil || got.DraftMeta.Model != "fake-1" {
		t.Fatalf("draft = %q %+v", got.Draft, got.DraftMeta)
	}
	if be.written != 0 {
		t.Fatal("a denied tool ran")
	}
	hyps, _ := st.Nodes(c.ID, KindHypothesis)
	if len(hyps) != 1 || hyps[0].Status != "confirmed" {
		t.Fatalf("hypotheses %+v", hyps)
	}
	g, _ := st.Graph(c.ID)
	rels := map[string]bool{}
	for _, ed := range g.Edges {
		rels[ed.Rel] = true
	}
	for _, want := range []string{"spawns", "yields", "supports", "proves", "concludes"} {
		if !rels[want] {
			t.Errorf("no %s edge in %+v", want, g.Edges)
		}
	}
	acts, _ := st.Activity(c.ID, ActivityQuery{Kinds: []string{"call"}})
	if len(acts) == 0 {
		t.Fatal("no tool calls recorded as activity")
	}

	// Chat adds a hint.
	ans, err := e.Chat(context.Background(), c.ID, "note: EBS gp2")
	if err != nil || ans.Text != "Noted the hint." {
		t.Fatalf("chat: %+v %v", ans, err)
	}
	hints, _ := st.Nodes(c.ID, KindHint)
	if len(hints) != 1 || hints[0].Title != "they use EBS gp2" {
		t.Fatalf("hints %+v", hints)
	}
	msgs, _ := st.Chat(c.ID)
	if len(msgs) != 2 {
		t.Fatalf("chat log %d", len(msgs))
	}

	// Revision.
	if err := e.Revise(c.ID, "make it shorter"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the revised draft", func() bool {
		got, _ := st.Case(c.ID)
		return got.Draft == "Disk saturated." && got.Status == StatusDrafted
	})
	drafts, _ := st.Nodes(c.ID, KindDraft)
	if len(drafts) != 2 {
		t.Fatalf("drafts %d", len(drafts))
	}

	seen := map[string]bool{}
	for len(events) > 0 {
		ev := <-events
		seen[ev.Type] = true
	}
	for _, want := range []string{"case", "node", "activity", "chat"} {
		if !seen[want] {
			t.Errorf("no %s event published", want)
		}
	}

	e.Stop(c.ID)
	if err := e.Delete(c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Case(c.ID); err != ErrNotFound {
		t.Fatalf("deleted case: %v", err)
	}
}

func TestApprovalAsk(t *testing.T) {
	st, _ := Open(filepath.Join(t.TempDir(), "cases.db"))
	defer st.Close()
	gate := guard.NewGate(5 * time.Second)
	e := NewEngine(st, &fakeBackend{t: t}, gate, NewBus(), nil)
	c := &Case{}
	st.CreateCase(c)
	r, _ := e.ensure(c.ID)
	if err := r.waitReady(); err != nil {
		t.Fatal(err)
	}
	ran := false
	r.prep.MCP = []llm.Tool{{Name: "kb__search", Call: func(context.Context, json.RawMessage) (string, error) { ran = true; return "kb", nil }}}
	tools := r.tools("worker-1", 0, nil)
	done := make(chan string, 1)
	go func() {
		out, _ := call(context.Background(), llm.Request{Tools: tools}, "kb__search", `{"q":"x"}`)
		done <- out
	}()
	waitFor(t, "an approval request", func() bool { return len(gate.Pending(c.ID)) == 1 })
	acts, _ := st.Activity(c.ID, ActivityQuery{Kinds: []string{"approval"}})
	if len(acts) != 1 {
		t.Fatalf("approval activity %d", len(acts))
	}
	gate.Decide(gate.Pending(c.ID)[0].ID, true, false, "")
	if out := <-done; out != "kb" || !ran {
		t.Fatalf("approved call returned %q", out)
	}
	e.Stop(c.ID)
}

func TestComposeSystem(t *testing.T) {
	st := Settings{Language: "Polish", Agents: config.Agents{
		Prompts:      map[string]string{"worker": "CUSTOM WORKER"},
		Instructions: map[string]string{"all": "Never suggest a restart.", "planner": "At most three hypotheses."},
	}}
	w := ComposeSystem(st, "worker", "")
	if !strings.HasPrefix(w, "CUSTOM WORKER") || !strings.Contains(w, "in Polish") || !strings.Contains(w, "Never suggest a restart.") || strings.Contains(w, "three hypotheses") {
		t.Fatalf("worker:\n%s", w)
	}
	p := ComposeSystem(st, "planner", "")
	if !strings.Contains(p, "Your role: PLANNER") || !strings.Contains(p, "At most three hypotheses.") {
		t.Fatalf("planner:\n%s", p)
	}
	if r := ComposeSystem(st, "reporter", "REPLY RULES"); !strings.HasPrefix(r, "REPLY RULES\n") {
		t.Fatalf("reporter:\n%s", r)
	}
	r := &run{settings: Settings{Agents: config.Agents{Tools: map[string]config.RoleTools{"worker": {Disabled: []string{"ash__correlate", "kb__*", "case__*"}}}}}}
	for tool, want := range map[string]bool{"ash__correlate": false, "kb__search": false, "ash__evaluate": true, "case__record_fact": true} {
		if got := r.allowedFor("worker-3", tool); got != want {
			t.Errorf("%s: %v", tool, got)
		}
	}
}

// seedModel concludes at once, finds each seeded check inconclusive, and
// records the reporter's prompt.
type seedModel struct {
	role   string
	mu     *sync.Mutex
	report *string
}

func (f *seedModel) Name() string  { return "fake" }
func (f *seedModel) Model() string { return "fake-1" }
func (f *seedModel) Chat(ctx context.Context, req llm.Request) (*llm.Response, error) {
	switch f.role {
	case "planner":
		call(ctx, req, "case__conclude", `{"reason":"the seeded checks are enough"}`)
	case "worker":
		var h int64
		fmt.Sscanf(req.Prompt[strings.LastIndex(req.Prompt, "finding on H"):], "finding on H%d", &h)
		if _, err := call(ctx, req, "case__record_finding", fmt.Sprintf(`{"hypothesis_id":%d,"verdict":"inconclusive","summary":"12 samples"}`, h)); err != nil {
			return nil, err
		}
	case "reporter":
		f.mu.Lock()
		*f.report = req.Prompt
		f.mu.Unlock()
		return &llm.Response{Text: "The data so far does not establish the cause.", Model: "fake-1"}, nil
	}
	return &llm.Response{Text: "ok"}, nil
}

type seedBackend struct {
	mu     sync.Mutex
	report string
}

func (b *seedBackend) Prepare(context.Context, *Case, func(string)) (*Prepared, error) {
	return &Prepared{
		Brief: "# Brief", ReplySystem: "Write a reply.", Decision: "declined", Declined: true,
		Reasons: []string{"no stored ticket reaches 50% relevance"},
		Leads: []Lead{
			{Cluster: "cluster.deadlocks", Title: "Deadlocks", Degree: 1},
			{Cluster: "cluster.thp", Title: "THP on", Degree: 1, Context: true},
			{Cluster: "cluster.storage_slow", Title: "Storage slower than its load", Degree: 0.8, Basis: []string{"classifier.io_await 90%"}},
			{Cluster: "cluster.healthy", Title: "Nothing wrong", Degree: 0.7},
			{Cluster: "cluster.numa", Title: "NUMA imbalance", Degree: 0.4},
			// Weak, but about what the customer wrote: checked all the same.
			{Cluster: "cluster.swap", Title: "Database is swapping", Degree: 0.4, Asked: []string{"swap"}},
		},
	}, nil
}

func (b *seedBackend) Client(role string) (llm.Client, error) {
	return &seedModel{role: role, mu: &b.mu, report: &b.report}, nil
}

func TestWorkedWithoutPrecedent(t *testing.T) {
	for _, require := range []bool{false, true} {
		st, _ := Open(filepath.Join(t.TempDir(), "cases.db"))
		be := &seedBackend{}
		e := NewEngine(st, be, guard.NewGate(time.Second), NewBus(), func() Settings {
			return Settings{Agents: config.Agents{RequirePrecedent: require}}
		})
		c := &Case{Dir: "/x"}
		st.CreateCase(c)
		if err := e.Investigate(c.ID, false); err != nil {
			t.Fatal(err)
		}
		if require {
			waitFor(t, "the decline", func() bool { got, _ := st.Case(c.ID); return got.Status == StatusDeclined })
			time.Sleep(100 * time.Millisecond)
			if hyps, _ := st.Nodes(c.ID, KindHypothesis); len(hyps) != 0 {
				t.Fatalf("a declined case was seeded: %+v", hyps)
			}
			e.Stop(c.ID)
			st.Close()
			continue
		}
		waitFor(t, "the draft", func() bool { got, _ := st.Case(c.ID); return got.Status == StatusDrafted })
		hyps, _ := st.Nodes(c.ID, KindHypothesis)
		var titles []string
		for _, h := range hyps {
			titles = append(titles, h.Title+"="+h.Status)
		}
		if strings.Join(titles, ",") != "Deadlocks=inconclusive,Storage slower than its load=inconclusive,Database is swapping=inconclusive" {
			t.Fatalf("seeded %v", titles)
		}
		got, _ := st.Case(c.ID)
		if got.DraftMeta == nil || got.DraftMeta.Basis != "no_diagnosis" {
			t.Fatalf("draft meta %+v", got.DraftMeta)
		}
		be.mu.Lock()
		if !strings.Contains(be.report, "confirmed no hypothesis") {
			t.Errorf("the reporter was not told nothing was confirmed:\n%s", be.report)
		}
		be.mu.Unlock()
		e.Stop(c.ID)
		st.Close()
	}
}
