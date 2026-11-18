// Package guard is the gate every agent tool call passes through.
//
// A case's agents run on their own, and the tools they reach through MCP are
// someone else's code: a ServiceNow server that can read a ticket can often
// also comment on it, reassign it or close it. ASH drafts; it does not post.
// So each call is judged before it runs:
//
//	allow  runs at once -- ASH's own tools, skills, the case's own tools and
//	       the ticket tool (already restricted to this case's tickets)
//	ask    waits for a person to approve or deny it in the case view
//	deny   never runs; the model is told why and carries on without it
//
// Without a rule in ash.json an MCP tool whose name reads like a write
// (create, update, comment, work_note, close, resolve, assign, send ...) is
// denied, and every other MCP tool is ask. agents.approval overrides both,
// by glob on the qualified name "<server>__<tool>".
package guard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"ash/internal/config"
	"ash/internal/llm"
)

// Policy is what happens to a call.
type Policy string

const (
	Allow Policy = "allow"
	Ask   Policy = "ask"
	Deny  Policy = "deny"
)

// writeVerb matches a tool name that changes something. Names are split on
// _, -, . and camel case before matching, so addComment and add_comment are
// both caught.
var writeVerb = regexp.MustCompile(`(^| )(create|update|insert|add|post|put|patch|delete|remove|del|close|resolve|reopen|assign|reassign|comment|note|worknote|work note|reply|respond|send|submit|set|write|modify|edit|approve|reject|cancel|escalate|attach|upload|move|transfer|merge|link|unlink|notify|email|publish|execute|exec|run|kill|drop|truncate|grant|revoke)( |$)`)

var camel = regexp.MustCompile(`([a-z0-9])([A-Z])`)

// LooksLikeWrite reports whether a tool's name reads like a change.
func LooksLikeWrite(tool string) bool {
	if _, t, ok := strings.Cut(tool, "__"); ok {
		tool = t
	}
	words := camel.ReplaceAllString(tool, "$1 $2")
	words = strings.ToLower(strings.NewReplacer("_", " ", "-", " ", ".", " ").Replace(words))
	return writeVerb.MatchString(words)
}

// Rules decide a policy per MCP tool call. ASH's own tools (ash__, skill__,
// case__) are never put behind the gate: they read only the case, and the
// config reserves those names so no MCP server can borrow them.
type Rules struct {
	// Ordered are agents.rules, checked first, in order; they may match the
	// call's input as well as its name.
	Ordered []config.ApprovalRule
	// Config is agents.approval: glob -> policy.
	Config map[string]string
	// TimeoutAction is what an unanswered call gets: deny unless "allow".
	TimeoutAction string
	// Trusted names tools allowed whatever they are called: the guarded
	// ticket tool.
	Trusted map[string]bool
}

// Decision is the verdict on one call.
type Decision struct {
	Policy Policy
	Why    string
	// Message replaces the default explanation of a denial.
	Message string
	// Timeout and TimeoutAllow override the gate's for an asked call.
	Timeout      time.Duration
	TimeoutAllow bool
}

// DecideCall judges one call, its input included.
func (r Rules) DecideCall(tool, input string) Decision {
	for i, rule := range r.Ordered {
		if rule.Disabled || !ruleMatches(rule, tool, input) {
			continue
		}
		name := rule.Name
		if name == "" {
			name = fmt.Sprintf("#%d", i+1)
		}
		d := Decision{Policy: Policy(rule.Action), Why: "rule " + name, Message: rule.Message,
			Timeout: time.Duration(rule.TimeoutSeconds) * time.Second}
		d.TimeoutAllow = rule.TimeoutAction == "allow" || rule.TimeoutAction == "" && r.TimeoutAction == "allow"
		return d
	}
	pol, why := r.Decide(tool)
	return Decision{Policy: pol, Why: why, TimeoutAllow: r.TimeoutAction == "allow"}
}

// InputDependent reports whether some enabled rule looks at a call's input,
// so a listing by name alone may not be the whole story.
func (r Rules) InputDependent(tool string) bool {
	for _, rule := range r.Ordered {
		if !rule.Disabled && rule.Target == "input" {
			return true
		}
	}
	return false
}

func ruleMatches(rule config.ApprovalRule, tool, input string) bool {
	subject := tool
	match := rule.Match
	if rule.Target == "input" {
		subject = input
		if match == "" {
			match = "contains"
		}
	}
	switch match {
	case "contains":
		return strings.Contains(strings.ToLower(subject), strings.ToLower(rule.Pattern))
	case "regex":
		re, err := regexp.Compile(rule.Pattern)
		return err == nil && re.MatchString(subject)
	default:
		ok, _ := path.Match(rule.Pattern, subject)
		return ok
	}
}

// Decide returns the policy for a qualified tool name, and why, from the
// name alone: the ordered rules that match on names, agents.approval and
// the defaults.
func (r Rules) Decide(tool string) (Policy, string) {
	for i, rule := range r.Ordered {
		if rule.Disabled || rule.Target == "input" || !ruleMatches(rule, tool, "") {
			continue
		}
		name := rule.Name
		if name == "" {
			name = fmt.Sprintf("#%d", i+1)
		}
		return Policy(rule.Action), "rule " + name
	}
	if pol, pat, ok := r.configured(tool); ok {
		return pol, "agents.approval " + pat
	}
	if r.Trusted[tool] {
		return Allow, "the ticket tool, restricted to this case's tickets"
	}
	if LooksLikeWrite(tool) {
		return Deny, "its name reads like a change, and ASH only drafts"
	}
	return Ask, "an MCP tool with no rule in agents.approval"
}

// configured finds the most specific matching pattern: an exact name, else
// the longest glob.
func (r Rules) configured(tool string) (Policy, string, bool) {
	if pol, ok := r.Config[tool]; ok {
		return Policy(pol), tool, true
	}
	var pats []string
	for p := range r.Config {
		if ok, _ := path.Match(p, tool); ok {
			pats = append(pats, p)
		}
	}
	if len(pats) == 0 {
		return "", "", false
	}
	sort.Slice(pats, func(i, j int) bool {
		if len(pats[i]) != len(pats[j]) {
			return len(pats[i]) > len(pats[j])
		}
		return pats[i] < pats[j]
	})
	return Policy(r.Config[pats[0]]), pats[0], true
}

// Request is one call waiting for a person.
type Request struct {
	ID     int64     `json:"id"`
	Case   int64     `json:"case_id"`
	Role   string    `json:"role"`
	Tool   string    `json:"tool"`
	Input  string    `json:"input"`
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`

	done chan decision
}

type decision struct {
	allow    bool
	remember bool
	note     string
}

// Gate holds the calls waiting for approval across every case.
type Gate struct {
	mu      sync.Mutex
	next    int64
	pending map[int64]*Request
	// remembered are tools a person approved for the rest of a case.
	remembered map[int64]map[string]bool
	timeout    time.Duration
	// Notify is told when a request arrives (decided=false) or is decided.
	Notify func(r *Request, decided bool, allowed bool, note string)
}

// NewGate returns a gate whose requests are denied after timeout.
func NewGate(timeout time.Duration) *Gate {
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	return &Gate{pending: map[int64]*Request{}, remembered: map[int64]map[string]bool{}, timeout: timeout}
}

// Pending lists the calls waiting, for one case or (caseID 0) all.
func (g *Gate) Pending(caseID int64) []*Request {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []*Request
	for _, r := range g.pending {
		if caseID == 0 || r.Case == caseID {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// ErrNoRequest is returned deciding a request that is not waiting.
var ErrNoRequest = errors.New("no such pending approval")

// Decide answers a waiting request. remember approves the same tool for the
// rest of the case.
func (g *Gate) Decide(id int64, allow, remember bool, note string) error {
	g.mu.Lock()
	r, ok := g.pending[id]
	if ok {
		delete(g.pending, id)
		if allow && remember {
			if g.remembered[r.Case] == nil {
				g.remembered[r.Case] = map[string]bool{}
			}
			g.remembered[r.Case][r.Tool] = true
		}
	}
	g.mu.Unlock()
	if !ok {
		return ErrNoRequest
	}
	r.done <- decision{allow: allow, remember: remember, note: note}
	if g.Notify != nil {
		g.Notify(r, true, allow, note)
	}
	return nil
}

// Forget drops what was remembered for a case and denies what it has waiting.
func (g *Gate) Forget(caseID int64) {
	for _, r := range g.Pending(caseID) {
		g.Decide(r.ID, false, false, "the case stopped")
	}
	g.mu.Lock()
	delete(g.remembered, caseID)
	g.mu.Unlock()
}

// ask blocks until the call is decided, the context ends or the timeout
// passes.
func (g *Gate) ask(ctx context.Context, caseID int64, role, tool, input, reason string, timeout time.Duration, timeoutAllow bool) (bool, string) {
	g.mu.Lock()
	if g.remembered[caseID][tool] {
		g.mu.Unlock()
		return true, "approved earlier for this case"
	}
	g.next++
	r := &Request{ID: g.next, Case: caseID, Role: role, Tool: tool, Input: input, Reason: reason,
		At: time.Now().UTC(), done: make(chan decision, 1)}
	g.pending[r.ID] = r
	g.mu.Unlock()
	if g.Notify != nil {
		g.Notify(r, false, false, "")
	}
	if timeout <= 0 {
		timeout = g.timeout
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case d := <-r.done:
		return d.allow, d.note
	case <-ctx.Done():
		g.withdraw(r, "the run was stopped")
		return false, "the run was stopped"
	case <-t.C:
		if timeoutAllow {
			g.withdraw(r, "nobody answered in time; allowed by the timeout rule")
			return true, ""
		}
		g.withdraw(r, "nobody answered in time")
		return false, fmt.Sprintf("nobody approved it within %s", timeout)
	}
}

func (g *Gate) withdraw(r *Request, note string) {
	g.mu.Lock()
	_, ok := g.pending[r.ID]
	delete(g.pending, r.ID)
	g.mu.Unlock()
	if ok && g.Notify != nil {
		g.Notify(r, true, false, note)
	}
}

// Wrap puts a tool behind the gate for one case and role. Each call is
// judged as it is made, its input included: allowed calls run, asked ones
// wait for a person, denied ones return an error the model reads.
func (g *Gate) Wrap(t llm.Tool, rules Rules, caseID int64, role string) llm.Tool {
	inner := t.Call
	name := t.Name
	switch pol, why := rules.Decide(name); {
	case pol == Deny && !rules.InputDependent(name):
		t.Description = strings.TrimSpace(t.Description + "\n[ASH: this tool is denied (" + why + ").]")
	case pol == Ask:
		t.Description = strings.TrimSpace(t.Description + "\n[ASH: each call waits for an engineer's approval.]")
	}
	t.Call = func(ctx context.Context, in json.RawMessage) (string, error) {
		d := rules.DecideCall(name, string(in))
		switch d.Policy {
		case Allow:
			return inner(ctx, in)
		case Deny:
			msg := d.Message
			if msg == "" {
				msg = d.Why + ". Do not try to work around it; if the change matters, put it in the draft for the engineer"
			}
			return "", fmt.Errorf("ASH denied %s: %s", name, msg)
		}
		ok, note := g.ask(ctx, caseID, role, name, string(in), d.Why, d.Timeout, d.TimeoutAllow)
		if !ok {
			msg := "the engineer did not approve this call"
			if note != "" {
				msg += ": " + note
			}
			return "", errors.New(msg)
		}
		return inner(ctx, in)
	}
	return t
}

// WrapAll gates a list of tools.
func (g *Gate) WrapAll(tools []llm.Tool, rules Rules, caseID int64, role string) []llm.Tool {
	out := make([]llm.Tool, len(tools))
	for i, t := range tools {
		out[i] = g.Wrap(t, rules, caseID, role)
	}
	return out
}
