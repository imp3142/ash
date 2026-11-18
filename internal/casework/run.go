package casework

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ash/internal/guard"
	"ash/internal/llm"
)

// run is one case being worked in this process: its analysis, its workers
// and the planner loop that wakes when the graph changes.
type run struct {
	e        *Engine
	id       int64
	ctx      context.Context
	cancel   context.CancelFunc
	settings Settings

	prep    *Prepared
	prepErr error
	ready   chan struct{}
	done    chan struct{}

	wake     chan struct{}
	queue    chan int64
	stopping atomic.Bool

	mu            sync.Mutex
	investigating bool
	concluded     string
	revise        string
	active        int
	assigned      int // intents assigned during the current planner wake
	chatMu        sync.Mutex
}

func (r *run) waitReady() error {
	select {
	case <-r.ready:
		return r.prepErr
	case <-r.ctx.Done():
		return r.ctx.Err()
	}
}

func (r *run) poke() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *run) say(role, kind, text string) {
	r.e.activity(&Activity{Case: r.id, Role: role, Kind: kind, Text: text})
}

func (r *run) setStatus(status, errText string) {
	c, err := r.e.Store.Case(r.id)
	if err != nil {
		return
	}
	c.Status, c.Error = status, errText
	r.e.saveCase(c)
}

func (r *run) agents() (workers, plannerSteps, workerSteps, maxIntents int) {
	a := r.settings.Agents
	workers, plannerSteps, workerSteps, maxIntents = a.Workers, a.PlannerSteps, a.WorkerSteps, a.MaxIntents
	if workers <= 0 {
		workers = defaultWorkers
	}
	if plannerSteps <= 0 {
		plannerSteps = defaultPlannerSteps
	}
	if workerSteps <= 0 {
		workerSteps = defaultWorkerSteps
	}
	if maxIntents <= 0 {
		maxIntents = defaultMaxIntents
	}
	return
}

func (r *run) main() {
	defer close(r.done)
	defer func() {
		r.e.mu.Lock()
		if r.e.runs[r.id] == r {
			delete(r.e.runs, r.id)
		}
		r.e.mu.Unlock()
		if r.e.Gate != nil {
			r.e.Gate.Forget(r.id)
		}
		if r.prep != nil && r.prep.Close != nil {
			r.prep.Close()
		}
		r.cancel()
	}()

	c, err := r.e.Store.Case(r.id)
	if err != nil {
		r.prepErr = err
		close(r.ready)
		return
	}
	prior := c.Status
	r.setStatus(StatusAnalysing, "")
	r.say("system", "status", "analysing the attachments (stages #1 to #4)")
	prep, err := r.e.Backend.Prepare(r.ctx, c, func(s string) { r.say("system", "status", s) })
	if err != nil {
		r.prepErr = err
		close(r.ready)
		if r.ctx.Err() != nil {
			r.setStatus(StatusStopped, "")
			return
		}
		r.say("system", "error", "analysis failed: "+err.Error())
		r.setStatus(StatusFailed, err.Error())
		return
	}
	r.prep = prep
	c, _ = r.e.Store.Case(r.id)
	c.Brief, c.Decision, c.Reasons = prep.Brief, prep.Decision, prep.Reasons
	if prep.Ticket != "" && c.Ticket == "" {
		c.Ticket = prep.Ticket
	}
	if prep.TicketText != "" {
		c.TicketText = prep.TicketText
	}
	switch {
	case prep.Declined && !c.Anyway:
		c.Status = StatusDeclined
		r.say("system", "declined", "stage #4 found nothing to reason from: "+strings.Join(prep.Reasons, "; "))
	case prior == StatusDrafted:
		c.Status = StatusDrafted
	default:
		c.Status = StatusIdle
	}
	c.Error = ""
	r.e.saveCase(c)
	r.ensureGoal(c)
	close(r.ready)

	workers, _, _, _ := r.agents()
	var wg sync.WaitGroup
	for i := 1; i <= workers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			r.worker(n)
		}(i)
	}
	defer wg.Wait()

	idle := time.NewTimer(r.e.IdleTimeout)
	defer idle.Stop()
	for {
		select {
		case <-r.ctx.Done():
			r.stopped()
			return
		case <-idle.C:
			r.mu.Lock()
			busy := r.active > 0 || r.investigating
			r.mu.Unlock()
			if !busy {
				return
			}
			idle.Reset(r.e.IdleTimeout)
		case <-r.wake:
			idle.Reset(r.e.IdleTimeout)
			// Let a burst of facts land before the planner reads them.
			select {
			case <-time.After(debounce):
			case <-r.ctx.Done():
				r.stopped()
				return
			}
			select {
			case <-r.wake:
			default:
			}
			r.step()
		}
	}
}

func (r *run) stopped() {
	c, err := r.e.Store.Case(r.id)
	if err != nil {
		return
	}
	switch c.Status {
	case StatusInvestigating, StatusReporting, StatusAnalysing:
		c.Status = StatusStopped
		r.e.saveCase(c)
		r.say("system", "status", "stopped by the engineer")
	}
	intents, _ := r.e.Store.Nodes(r.id, KindIntent)
	for _, n := range intents {
		if n.Status == "running" {
			n.Status = "queued"
			r.e.Store.UpdateNode(n)
		}
	}
}

func (r *run) ensureGoal(c *Case) {
	if r.e.goalID(c.ID) != 0 {
		return
	}
	title := c.Title
	if title == "" {
		title = "Diagnose the customer's problem"
		if c.Ticket != "" {
			title += " in " + c.Ticket
		}
	}
	body := c.Question
	if body == "" && c.TicketText != "" {
		body = clipText(c.TicketText, 1500)
	}
	r.e.addNode(&Node{Case: c.ID, Kind: KindGoal, Title: title, Body: body, Status: "open", Author: "system"})
}

// startInvestigating sets the planner going and requeues intents a stopped
// run left behind.
func (r *run) startInvestigating() {
	r.mu.Lock()
	r.investigating = true
	r.mu.Unlock()
	c, err := r.e.Store.Case(r.id)
	if err != nil {
		return
	}
	if c.Status == StatusDeclined && !c.Anyway {
		return
	}
	c.Status, c.Error = StatusInvestigating, ""
	r.e.saveCase(c)
	r.say("system", "status", "investigation started")
	intents, _ := r.e.Store.Nodes(r.id, KindIntent)
	for _, n := range intents {
		if n.Status == "queued" || n.Status == "running" {
			n.Status = "queued"
			r.e.Store.UpdateNode(n)
			r.enqueue(n.ID)
		}
	}
	r.poke()
}

func (r *run) enqueue(id int64) {
	r.mu.Lock()
	r.active++
	r.mu.Unlock()
	select {
	case r.queue <- id:
	default:
		r.mu.Lock()
		r.active--
		r.mu.Unlock()
	}
}

// step is one wake: revise the draft if asked, otherwise plan, then draft
// when the investigation has nothing left running.
func (r *run) step() {
	r.mu.Lock()
	investigating, revise, active := r.investigating, r.revise, r.active
	r.mu.Unlock()
	if !investigating {
		return
	}
	if revise != "" {
		if active > 0 {
			return
		}
		r.report(revise)
		return
	}
	c, err := r.e.Store.Case(r.id)
	if err != nil {
		return
	}
	if c.Status == StatusDeclined && !c.Anyway {
		return
	}
	if c.Status != StatusInvestigating {
		c.Status = StatusInvestigating
		r.e.saveCase(c)
	}
	_, _, _, maxIntents := r.agents()
	used := r.intentsUsed()

	r.mu.Lock()
	concluded := r.concluded
	r.assigned = 0
	r.mu.Unlock()
	if concluded == "" && used < maxIntents {
		if err := r.plan(); err != nil {
			if r.ctx.Err() != nil {
				return
			}
			r.say("planner", "error", "planner failed: "+err.Error())
			r.mu.Lock()
			r.investigating = false
			r.mu.Unlock()
			r.setStatus(StatusFailed, "planner: "+err.Error())
			return
		}
	}
	r.mu.Lock()
	active, assigned, concluded := r.active, r.assigned, r.concluded
	r.mu.Unlock()
	if active > 0 {
		return
	}
	if concluded != "" || assigned == 0 || r.intentsUsed() >= maxIntents {
		r.report("")
	}
}

func (r *run) intentsUsed() int {
	ns, _ := r.e.Store.Nodes(r.id, KindIntent)
	return len(ns)
}

func (r *run) state() string {
	c, err := r.e.Store.Case(r.id)
	if err != nil {
		return "case state unavailable: " + err.Error()
	}
	g, err := r.e.Store.Graph(r.id)
	if err != nil {
		return "case state unavailable: " + err.Error()
	}
	_, _, _, maxIntents := r.agents()
	r.mu.Lock()
	active := r.active
	r.mu.Unlock()
	return RenderState(c, g, maxIntents, r.intentsUsed(), active)
}

// roleKey maps an agent's label (worker-2, assistant) to its role.
func roleKey(label string) string {
	switch {
	case strings.HasPrefix(label, "worker"):
		return "worker"
	case label == "assistant":
		return "chat"
	}
	return label
}

// allowedFor reports whether a role may have a tool, by its settings.
// The case__ tools are how a role does its job and are never taken away.
func (r *run) allowedFor(role, tool string) bool {
	if strings.HasPrefix(tool, "case__") {
		return true
	}
	for _, pat := range r.settings.Agents.Tools[roleKey(role)].Disabled {
		if ok, _ := path.Match(pat, tool); ok || pat == tool {
			return false
		}
	}
	return true
}

// tools assembles a role's tools: ASH's analysis, skills, the case's own
// tools, and the MCP tools behind the gate -- less what the role's settings
// take away.
func (r *run) tools(role string, intent int64, own []llm.Tool) []llm.Tool {
	var all []llm.Tool
	all = append(all, own...)
	all = append(all, r.prep.Analysis...)
	if sk := r.settings.Skills; sk != nil {
		all = append(all, sk.Tools(func(name string) {
			r.e.activity(&Activity{Case: r.id, Intent: intent, Role: role, Kind: "skill", Text: "loaded skill " + name,
				Data: mustJSON(map[string]string{"skill": name})})
		})...)
	}
	if len(r.prep.MCP) > 0 {
		gate := r.e.Gate
		if gate == nil {
			gate = guard.NewGate(time.Minute)
		}
		a := r.settings.Agents
		rules := guard.Rules{Ordered: a.Rules, Config: a.Approval, Trusted: r.prep.Trusted, TimeoutAction: a.ApprovalTimeoutAction}
		all = append(all, gate.WrapAll(r.prep.MCP, rules, r.id, role)...)
	}
	out := all[:0]
	for _, t := range all {
		if r.allowedFor(role, t.Name) {
			out = append(out, t)
		}
	}
	return out
}

// system is a role's instructions: the built-in ones or the configured
// replacement, the output language, the standing instructions, and the
// skills the role may load. base, when set, comes first (the reporter's
// reply instructions).
func (r *run) system(role, base string) string {
	return ComposeSystem(r.settings, role, base)
}

// ComposeSystem builds a role's instructions from settings.
func ComposeSystem(st Settings, role, base string) string {
	text := DefaultPrompts()[role]
	if p := strings.TrimSpace(st.Agents.Prompts[role]); p != "" {
		text = p
	}
	var b strings.Builder
	if base != "" {
		b.WriteString(strings.TrimRight(base, "\n"))
		b.WriteString("\n")
	}
	b.WriteString(text)
	if st.Language != "" && base == "" {
		fmt.Fprintf(&b, "\n\n## Language\n\nWrite everything a person reads -- summaries, facts, findings, the reply, chat answers -- in %s. "+
			"Keep commands, configuration, metric and rule names, queries and log lines exactly as they are.\n", st.Language)
	}
	for _, k := range []string{"all", role} {
		if ins := strings.TrimSpace(st.Agents.Instructions[k]); ins != "" {
			b.WriteString("\n\n## Standing instructions from Percona Support\n\n" + ins + "\n")
		}
	}
	if sk := st.Skills; sk != nil {
		skillsOff := false
		for _, pat := range st.Agents.Tools[role].Disabled {
			if ok, _ := path.Match(pat, "skill__load"); ok {
				skillsOff = true
			}
		}
		if cat := sk.Catalogue(); cat != "" && !skillsOff {
			b.WriteString("\n" + cat)
		}
	}
	return b.String()
}

// DefaultPrompts are the built-in instructions by role. The reporter's are
// what it adds to the reply instructions.
func DefaultPrompts() map[string]string {
	return map[string]string{"planner": plannerPrompt, "worker": workerPrompt, "reporter": reporterAddendum, "chat": chatPrompt}
}

// progress turns a model's progress into activity.
func (r *run) progress(role string, intent int64) func(llm.Event) {
	return func(ev llm.Event) {
		a := &Activity{Case: r.id, Intent: intent, Role: role}
		switch ev.Kind {
		case "text":
			if strings.TrimSpace(ev.Text) == "" {
				return
			}
			a.Kind, a.Text = "text", ev.Text
		case "thinking":
			if strings.TrimSpace(ev.Text) == "" {
				return
			}
			a.Kind, a.Text = "thinking", ev.Text
		case "call":
			a.Kind = "call"
			a.Text = ev.Step.Tool + " " + clipText(oneLine(ev.Step.Input), 240)
			a.Data = mustJSON(map[string]any{"tool": ev.Step.Tool, "input": ev.Step.Input})
		case "result":
			s := ev.Step
			a.Kind = "result"
			a.Text = s.Tool + " -> " + clipText(oneLine(s.Output), 240)
			if s.Error != "" {
				a.Kind = "tool_error"
				a.Text = s.Tool + " failed: " + clipText(s.Error, 400)
			}
			a.Data = mustJSON(map[string]any{"tool": s.Tool, "input": s.Input, "output": clipText(s.Output, 8000),
				"error": s.Error, "ms": s.Duration.Milliseconds()})
		default:
			return
		}
		r.e.activity(a)
	}
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func (r *run) client(role string) (llm.Client, error) { return r.e.Backend.Client(role) }

// plan is one planner session.
func (r *run) plan() error {
	c, err := r.client("planner")
	if err != nil {
		return err
	}
	_, steps, _, _ := r.agents()
	r.say("planner", "status", "planner woke")
	prompt := r.prep.Brief + "\n\n---\n\n" + r.state() +
		"\n\nDecide the next step of the investigation, using the case__ tools to record it."
	resp, err := c.Chat(r.ctx, llm.Request{
		System:   r.system("planner", ""),
		Prompt:   prompt,
		Tools:    r.tools("planner", 0, r.plannerTools()),
		MaxSteps: steps,
		Progress: r.progress("planner", 0),
	})
	if err != nil {
		return err
	}
	if t := strings.TrimSpace(resp.Text); t != "" {
		r.say("planner", "summary", t)
	}
	return nil
}

// worker runs intents from the queue until the run ends.
func (r *run) worker(n int) {
	name := fmt.Sprintf("worker-%d", n)
	for {
		select {
		case <-r.ctx.Done():
			return
		case id := <-r.queue:
			r.work(name, id)
			r.mu.Lock()
			r.active--
			r.mu.Unlock()
			r.poke()
		}
	}
}

func (r *run) work(name string, id int64) {
	n, err := r.e.Store.Node(r.id, id)
	if err != nil || n.Status != "queued" {
		return
	}
	d := decode[intentData](n.Data)
	d.Worker = name
	n.Status, n.Data = "running", mustJSON(d)
	r.e.updateNode(n)
	r.markTodo(id, "in_progress")
	r.e.activity(&Activity{Case: r.id, Intent: id, Role: name, Kind: "status", Text: "started intent I" + fmt.Sprint(id) + ": " + n.Title})

	finish := func(status, summary, errText string) {
		n, err := r.e.Store.Node(r.id, id)
		if err != nil {
			return
		}
		d := decode[intentData](n.Data)
		d.Summary, d.Error = summary, errText
		n.Status, n.Data = status, mustJSON(d)
		r.e.updateNode(n)
		if status == "done" {
			r.markTodo(id, "done")
		}
	}
	c, err := r.client("worker")
	if err != nil {
		finish("failed", "", err.Error())
		return
	}
	_, _, steps, _ := r.agents()
	hyp := ""
	if d.Hypothesis != 0 {
		if h, err := r.e.Store.Node(r.id, d.Hypothesis); err == nil {
			hyp = fmt.Sprintf("\nIt tests hypothesis H%d: %s\n%s\n", h.ID, h.Title, h.Body)
		}
	}
	prompt := r.prep.Brief + "\n\n---\n\n" + r.state() +
		fmt.Sprintf("\n\n---\n\n# Your intent: I%d\n\n%s\n\n%s\n%s", id, n.Title, n.Body, hyp)
	resp, err := c.Chat(r.ctx, llm.Request{
		System:   r.system("worker", ""),
		Prompt:   prompt,
		Tools:    r.tools(name, id, r.workerTools(id)),
		MaxSteps: steps,
		Progress: r.progress(name, id),
	})
	if err != nil {
		if r.ctx.Err() != nil {
			return
		}
		r.e.activity(&Activity{Case: r.id, Intent: id, Role: name, Kind: "error", Text: err.Error()})
		finish("failed", "", err.Error())
		return
	}
	summary := strings.TrimSpace(resp.Text)
	if resp.Truncated {
		summary += " (the worker ran out of steps)"
	}
	finish("done", summary, "")
	r.e.activity(&Activity{Case: r.id, Intent: id, Role: name, Kind: "summary", Text: summary})
}

func (r *run) markTodo(intent int64, status string) {
	c, err := r.e.Store.Case(r.id)
	if err != nil {
		return
	}
	changed := false
	for i := range c.Todo {
		if c.Todo[i].Intent == intent && c.Todo[i].Status != status {
			c.Todo[i].Status = status
			changed = true
		}
	}
	if changed {
		r.e.saveCase(c)
	}
}

// report drafts the reply from the brief and the investigation.
func (r *run) report(instructions string) {
	r.mu.Lock()
	r.revise = ""
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.investigating = false
		r.concluded = ""
		r.mu.Unlock()
	}()
	r.setStatus(StatusReporting, "")
	r.say("reporter", "status", "drafting the reply")
	c, err := r.client("reporter")
	if err != nil {
		r.say("reporter", "error", err.Error())
		r.setStatus(StatusFailed, "reporter: "+err.Error())
		return
	}
	prompt := r.prep.Brief + "\n\n---\n\n" + r.state()
	if cs, err := r.e.Store.Case(r.id); err == nil && cs.Draft != "" && instructions != "" {
		prompt += "\n\n---\n\n# The current draft\n\n" + cs.Draft
	}
	if instructions != "" {
		prompt += "\n\n---\n\n# The engineer's instructions for this draft\n\n" + instructions + "\n"
	}
	req := llm.Request{
		System:   r.system("reporter", r.prep.ReplySystem),
		Prompt:   prompt,
		Tools:    r.tools("reporter", 0, []llm.Tool{r.stateTool()}),
		Progress: r.progress("reporter", 0),
	}
	var d *Drafted
	if r.prep.Draft != nil {
		d, err = r.prep.Draft(r.ctx, c, req, func(s string) { r.say("reporter", "status", s) })
	} else {
		var resp *llm.Response
		resp, err = c.Chat(r.ctx, req)
		d = &Drafted{Response: resp}
	}
	if err != nil {
		if r.ctx.Err() != nil {
			return
		}
		var refusal *llm.RefusalError
		if errors.As(err, &refusal) {
			r.say("reporter", "refused", err.Error())
		} else {
			r.say("reporter", "error", err.Error())
		}
		r.setStatus(StatusFailed, "reporter: "+err.Error())
		return
	}
	resp := d.Response
	cs, err := r.e.Store.Case(r.id)
	if err != nil {
		return
	}
	cs.Draft = strings.TrimSpace(resp.Text)
	cs.DraftMeta = &DraftMeta{Provider: resp.Provider, Model: resp.Model, Revisions: d.Revisions, Unresolved: d.Unresolved,
		Tokens: resp.Usage.InputTokens + resp.Usage.OutputTokens, At: time.Now().UTC(), Truncated: resp.Truncated}
	cs.Status, cs.Error = StatusDrafted, ""
	r.e.saveCase(cs)
	title := "Draft reply"
	if instructions != "" {
		title = "Revised draft: " + clipText(instructions, 120)
	}
	r.e.addNode(&Node{Case: r.id, Kind: KindDraft, Title: title, Body: cs.Draft, Status: "draft", Author: "reporter",
		Parent: r.e.goalID(r.id), Data: mustJSON(cs.DraftMeta)})
	r.say("reporter", "drafted", "the draft is ready for review")
}
