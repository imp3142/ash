package casework

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"ash/internal/config"
	"ash/internal/guard"
	"ash/internal/llm"
	"ash/internal/skills"
)

// Backend is what the engine needs from the rest of ASH: the analysis of a
// case's attachments, and models to talk to.
type Backend interface {
	// Prepare runs stages #1 to #4 on the case's attachments, fetches the
	// ticket, and returns what the agents work from. say reports progress.
	Prepare(ctx context.Context, c *Case, say func(string)) (*Prepared, error)
	// Client returns the model for a role: planner, worker, reporter, chat.
	Client(role string) (llm.Client, error)
}

// Prepared is one case, analysed.
type Prepared struct {
	// Brief is the analysis, as the model reads it.
	Brief      string
	Ticket     string
	TicketText string
	// ReplySystem is the reply instructions the reporter drafts under.
	ReplySystem string
	// Declined is stage #4 finding no precedent; Reasons say why. It stops
	// the agents only when the settings require a precedent, or when there
	// are no leads either.
	Declined bool
	Decision string
	Reasons  []string
	// Leads are the problem shapes stage #3 matched on this case's own
	// data, strongest first. They seed the hypotheses.
	Leads []Lead
	// Precedents is how many stored tickets stage #4 selected.
	Precedents int
	// Analysis are ASH's tools over this case's attachments.
	Analysis []llm.Tool
	// MCP are the configured servers' tools, the ticket tool already
	// restricted to the case's tickets. The engine gates them.
	MCP []llm.Tool
	// Trusted names MCP tools allowed without asking: the ticket tool.
	Trusted map[string]bool
	// Draft asks for the reply and checks it against ASH's catalogue.
	Draft func(ctx context.Context, c llm.Client, req llm.Request, note func(string)) (*Drafted, error)
	// Close releases what Prepare opened (MCP connections).
	Close func()
}

// Lead is one shape ASH matched on the case's data: a candidate for a
// hypothesis, not a finding.
type Lead struct {
	Cluster string  `json:"cluster"`
	Title   string  `json:"title"`
	Doc     string  `json:"doc,omitempty"`
	Degree  float64 `json:"degree"`
	// Context marks a fact about the configuration rather than a symptom.
	Context bool `json:"context,omitempty"`
	// Basis are the members that held, e.g. "classifier.io_saturation 92%".
	Basis []string `json:"basis,omitempty"`
	// Asked are the customer's own words this shape's description shares:
	// set when the shape is about what the ticket raises. Such a lead is
	// checked first, and at any strength above the cut-off.
	Asked []string `json:"asked,omitempty"`
	// Where is each attachment's own degree, when the case has several:
	// which hosts show the shape.
	Where []string `json:"where,omitempty"`
}

// Drafted is a checked draft.
type Drafted struct {
	Response   *llm.Response
	Revisions  int
	Unresolved []string
}

// Settings are read afresh for every run, so a change in the settings page
// applies to the next case without a restart.
type Settings struct {
	Agents config.Agents
	Skills *skills.Set
	// Language is the output language; empty leaves it to the model.
	Language string
}

// Engine works cases.
type Engine struct {
	Store    *Store
	Backend  Backend
	Gate     *guard.Gate
	Bus      *Bus
	Settings func() Settings

	// IdleTimeout ends a run nobody has touched for this long, releasing
	// its MCP connections. The case keeps its state; the next action
	// starts a new run.
	IdleTimeout time.Duration

	mu   sync.Mutex
	runs map[int64]*run
}

// Defaults.
const (
	defaultWorkers      = 3
	defaultPlannerSteps = 14
	defaultWorkerSteps  = 20
	defaultMaxIntents   = 24
	defaultSeeds        = 6
	// minSeedDegree is the weakest match worth a worker's time.
	minSeedDegree = 0.5
	debounce      = 1200 * time.Millisecond
)

// NewEngine builds an engine over a store.
func NewEngine(st *Store, be Backend, gate *guard.Gate, bus *Bus, settings func() Settings) *Engine {
	e := &Engine{Store: st, Backend: be, Gate: gate, Bus: bus, Settings: settings,
		IdleTimeout: 2 * time.Hour, runs: map[int64]*run{}}
	if gate != nil {
		prev := gate.Notify
		gate.Notify = func(r *guard.Request, decided, allowed bool, note string) {
			if prev != nil {
				prev(r, decided, allowed, note)
			}
			e.approvalEvent(r, decided, allowed, note)
		}
	}
	return e
}

func (e *Engine) approvalEvent(r *guard.Request, decided, allowed bool, note string) {
	text := fmt.Sprintf("%s asks to call %s", r.Role, r.Tool)
	kind := "approval"
	if decided {
		kind = "approval_decided"
		verb := "denied"
		if allowed {
			verb = "approved"
		}
		text = fmt.Sprintf("%s %s", r.Tool, verb)
		if note != "" {
			text += ": " + note
		}
	}
	e.activity(&Activity{Case: r.Case, Role: r.Role, Kind: kind, Text: text,
		Data: mustJSON(map[string]any{"request": r, "decided": decided, "allowed": allowed})})
	e.Bus.Publish(Event{Case: r.Case, Type: "approval", Data: map[string]any{"request": r, "decided": decided, "allowed": allowed}})
}

// Recover marks cases a previous process left mid-run as stopped, and puts
// their running intents back in the queue for when they resume.
func (e *Engine) Recover() error {
	cases, err := e.Store.Cases()
	if err != nil {
		return err
	}
	for _, c := range cases {
		switch c.Status {
		case StatusAnalysing, StatusInvestigating, StatusReporting:
		default:
			continue
		}
		full, err := e.Store.Case(c.ID)
		if err != nil {
			return err
		}
		full.Status = StatusStopped
		full.Error = "ASH restarted while this case was being worked; resume it to continue"
		if err := e.Store.SaveCase(full); err != nil {
			return err
		}
		intents, _ := e.Store.Nodes(c.ID, KindIntent)
		for _, n := range intents {
			if n.Status == "running" {
				n.Status = "queued"
				e.Store.UpdateNode(n)
			}
		}
	}
	return nil
}

// Running reports whether a case has a live run, and whether it is
// investigating.
func (e *Engine) Running(id int64) (live, investigating bool) {
	e.mu.Lock()
	r := e.runs[id]
	e.mu.Unlock()
	if r == nil {
		return false, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return true, r.investigating
}

// Investigate starts or resumes the agents on a case. anyway overrides a
// stage #4 decline.
func (e *Engine) Investigate(id int64, anyway bool) error {
	if anyway {
		c, err := e.Store.Case(id)
		if err != nil {
			return err
		}
		if !c.Anyway {
			c.Anyway = true
			if err := e.Store.SaveCase(c); err != nil {
				return err
			}
		}
	}
	r, err := e.ensure(id)
	if err != nil {
		return err
	}
	go func() {
		if err := r.waitReady(); err != nil {
			return
		}
		r.startInvestigating()
	}()
	return nil
}

// Stop ends a case's run. The case keeps everything recorded.
func (e *Engine) Stop(id int64) {
	e.mu.Lock()
	r := e.runs[id]
	e.mu.Unlock()
	if r != nil {
		r.stopping.Store(true)
		r.cancel()
	}
}

// Delete stops a case and removes it.
func (e *Engine) Delete(id int64) error {
	e.Stop(id)
	e.mu.Lock()
	r := e.runs[id]
	e.mu.Unlock()
	if r != nil {
		select {
		case <-r.done:
		case <-time.After(10 * time.Second):
		}
	}
	return e.Store.DeleteCase(id)
}

// Revise asks the reporter for a new draft with the engineer's instructions.
func (e *Engine) Revise(id int64, instructions string) error {
	r, err := e.ensure(id)
	if err != nil {
		return err
	}
	go func() {
		if err := r.waitReady(); err != nil {
			return
		}
		r.mu.Lock()
		r.revise = strings.TrimSpace(instructions)
		if r.revise == "" {
			r.revise = "Draft the reply again from the current state."
		}
		r.investigating = true
		r.mu.Unlock()
		r.poke()
	}()
	return nil
}

// Hint records a hint from the engineer and wakes the planner.
func (e *Engine) Hint(id int64, text string) (*Node, error) {
	c, err := e.Store.Case(id)
	if err != nil {
		return nil, err
	}
	n := &Node{Case: c.ID, Kind: KindHint, Title: strings.TrimSpace(text), Author: "engineer", Parent: e.goalID(c.ID)}
	if n.Title == "" {
		return nil, errors.New("an empty hint")
	}
	if err := e.addNode(n); err != nil {
		return nil, err
	}
	if live, investigating := e.Running(id); live && investigating {
		e.mu.Lock()
		r := e.runs[id]
		e.mu.Unlock()
		if r != nil {
			r.poke()
		}
	}
	return n, nil
}

func (e *Engine) goalID(caseID int64) int64 {
	goals, _ := e.Store.Nodes(caseID, KindGoal)
	if len(goals) > 0 {
		return goals[0].ID
	}
	return 0
}

// ensure returns the case's live run, starting one if there is none.
func (e *Engine) ensure(id int64) (*run, error) {
	c, err := e.Store.Case(id)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if r := e.runs[id]; r != nil && r.ctx.Err() == nil {
		return r, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &run{e: e, id: c.ID, ctx: ctx, cancel: cancel, ready: make(chan struct{}), done: make(chan struct{}),
		wake: make(chan struct{}, 1), queue: make(chan int64, 1024), settings: e.settings()}
	e.runs[id] = r
	go r.main()
	return r, nil
}

func (e *Engine) settings() Settings {
	if e.Settings == nil {
		return Settings{}
	}
	return e.Settings()
}

// Store writes that publish.

func (e *Engine) addNode(n *Node) error {
	if err := e.Store.AddNode(n); err != nil {
		return err
	}
	e.Bus.Publish(Event{Case: n.Case, Type: "node", Data: n})
	return nil
}

func (e *Engine) updateNode(n *Node) error {
	if err := e.Store.UpdateNode(n); err != nil {
		return err
	}
	e.Bus.Publish(Event{Case: n.Case, Type: "node", Data: n})
	return nil
}

func (e *Engine) saveCase(c *Case) error {
	if err := e.Store.SaveCase(c); err != nil {
		return err
	}
	e.Bus.Publish(Event{Case: c.ID, Type: "case", Data: c})
	return nil
}

func (e *Engine) activity(a *Activity) {
	if err := e.Store.AddActivity(a); err != nil {
		return
	}
	e.Bus.Publish(Event{Case: a.Case, Type: "activity", Data: a})
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

// Open analyses a case without starting the investigation, so the engineer
// can read the brief and talk to it first.
func (e *Engine) Open(id int64) error {
	_, err := e.ensure(id)
	return err
}

// ChatError records a chat turn that failed, so the engineer sees why.
func (e *Engine) ChatError(id int64, err error) {
	m := &ChatMessage{Case: id, Who: "ash", Text: "(could not answer: " + err.Error() + ")"}
	if e.Store.AddChat(m) == nil {
		e.Bus.Publish(Event{Case: id, Type: "chat", Data: m})
	}
}

// SetNodeStatus lets the engineer settle a node: include or drop a data
// request, confirm or refute a hypothesis by their own knowledge.
func (e *Engine) SetNodeStatus(caseID, nodeID int64, status string) error {
	n, err := e.Store.Node(caseID, nodeID)
	if err != nil {
		return err
	}
	allowed := map[string][]string{
		KindDataRequest: {"proposed", "included", "dropped"},
		KindHypothesis:  {"open", "investigating", "confirmed", "refuted", "inconclusive", "dropped"},
		KindIntent:      {"cancelled"},
	}[n.Kind]
	ok := false
	for _, a := range allowed {
		ok = ok || a == status
	}
	if !ok {
		return fmt.Errorf("a %s cannot be set to %q", n.Kind, status)
	}
	if n.Kind == KindIntent && n.Status != "queued" {
		return fmt.Errorf("only a queued intent can be cancelled")
	}
	n.Status = status
	if err := e.updateNode(n); err != nil {
		return err
	}
	e.activity(&Activity{Case: caseID, Role: "engineer", Kind: "status", Text: fmt.Sprintf("set %s %d to %s", n.Kind, n.ID, status)})
	return nil
}
