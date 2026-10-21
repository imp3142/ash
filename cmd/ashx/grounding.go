package main

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"ash/internal/brief"
	"ash/internal/llm"
)

// maxRevisions bounds how often a draft goes back to the model. One round
// fixes almost everything; the second is for a revision that brought in a
// new name of its own.
const maxRevisions = 2

// revisionSteps is the tool budget for one revision: enough to look up the
// names the check listed, not to start the analysis over.
const revisionSteps = 8

// checked is a reply that has been through ASH's check of its rule names.
type checked struct {
	*llm.Response
	// Revisions is how many times the draft went back; Unresolved what the
	// last draft still names without a basis.
	Revisions  int             `json:"revisions,omitempty"`
	Unresolved []brief.Problem `json:"unresolved,omitempty"`
}

// namesFor is the catalogue a problem's drafts are checked against. lock,
// when set, guards the problem's resolver.
func namesFor(o *options, p *problem, lock sync.Locker) brief.Names {
	n := brief.Names{Clusters: p.clusters, Classifiers: p.ce.Reg}
	if acts, err := loadActions(o); err == nil {
		n.Action = func(name string) bool { _, ok := acts.Get(name); return ok }
	}
	if p.res != nil {
		n.Feature = func(name string) bool {
			if lock != nil {
				lock.Lock()
				defer lock.Unlock()
			}
			_, _, _, ok := p.res.Split(name)
			return ok
		}
	}
	return n
}

// checkedChat asks the model, then checks every rule name in the reply. A
// name ASH does not have, or a real one the model was never shown, sends
// the draft back with the list, so the model has to look the name up rather
// than explain it from the name alone. note, when set, hears about each
// round.
func checkedChat(ctx context.Context, c llm.Client, req llm.Request, names brief.Names, enabled bool,
	note func(string)) (*checked, error) {

	resp, err := c.Chat(ctx, req)
	if err != nil {
		return nil, err
	}
	out := &checked{Response: resp}
	if !enabled {
		return out, nil
	}
	seen := req.Prompt + toolOutputs(resp.Steps)
	for {
		problems := brief.Check(out.Text, names, seen)
		if len(problems) == 0 {
			out.Unresolved = nil
			return out, nil
		}
		out.Unresolved = problems
		if out.Revisions >= maxRevisions || out.Text == "" {
			return out, nil
		}
		if note != nil {
			note(fmt.Sprintf("ASH's check: the draft names %s without a basis; sending it back (revision %d)",
				problemList(problems), out.Revisions+1))
		}
		rev := req
		rev.Prompt = req.Prompt + brief.RevisionNote(out.Text, problems)
		rev.MaxSteps = revisionSteps
		r, err := c.Chat(ctx, rev)
		if err != nil {
			// The draft is still a reply; a failed revision must not lose it.
			if note != nil {
				note("ASH's check: the revision failed (" + err.Error() + "); keeping the draft")
			}
			return out, nil
		}
		out.Revisions++
		seen += toolOutputs(r.Steps)
		merge(out.Response, r)
	}
}

// merge folds a revision into the reply: its text replaces the draft, and
// its tool calls and tokens are added to the draft's.
func merge(into, r *llm.Response) {
	into.Text = r.Text
	if r.Thinking != "" {
		into.Thinking = strings.TrimSpace(into.Thinking + "\n\n" + r.Thinking)
	}
	for _, s := range r.Steps {
		s.N += len(into.Steps)
		into.Steps = append(into.Steps, s)
	}
	into.Usage.InputTokens += r.Usage.InputTokens
	into.Usage.OutputTokens += r.Usage.OutputTokens
	into.Usage.CacheReadTokens += r.Usage.CacheReadTokens
	into.Usage.CacheWriteTokens += r.Usage.CacheWriteTokens
	into.Stop, into.Truncated, into.BudgetUsed = r.Stop, r.Truncated, r.BudgetUsed
}

// toolOutputs is what the tools told the model. Only outputs count: a
// lookup that failed names the rule in its input and defined nothing.
func toolOutputs(steps []llm.Step) string {
	var w strings.Builder
	for _, s := range steps {
		w.WriteString("\n")
		w.WriteString(s.Output)
	}
	return w.String()
}

func problemList(ps []brief.Problem) string {
	var names []string
	for _, p := range ps {
		names = append(names, p.Name+" ("+p.Kind+")")
	}
	return strings.Join(names, ", ")
}
