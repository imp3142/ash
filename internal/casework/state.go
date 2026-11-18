package casework

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Graph is a case's nodes and edges, as the page and the agents read them.
type Graph struct {
	Nodes []*Node `json:"nodes"`
	Edges []Edge  `json:"edges"`
}

// Graph reads a case's whole graph.
func (s *Store) Graph(caseID int64) (*Graph, error) {
	nodes, err := s.Nodes(caseID)
	if err != nil {
		return nil, err
	}
	edges, err := s.Edges(caseID)
	if err != nil {
		return nil, err
	}
	if nodes == nil {
		nodes = []*Node{}
	}
	return &Graph{Nodes: nodes, Edges: edges}, nil
}

// intentData is what an intent node carries beyond its text.
type intentData struct {
	Hypothesis int64  `json:"hypothesis,omitempty"`
	Worker     string `json:"worker,omitempty"`
	Summary    string `json:"summary,omitempty"`
	Error      string `json:"error,omitempty"`
	Assigned   string `json:"assigned_by,omitempty"`
}

// factData is what a fact node carries.
type factData struct {
	Evidence    string  `json:"evidence,omitempty"`
	Supports    []int64 `json:"supports,omitempty"`
	Contradicts []int64 `json:"contradicts,omitempty"`
}

// findingData is what a finding node carries.
type findingData struct {
	Hypothesis int64  `json:"hypothesis"`
	Verdict    string `json:"verdict"`
}

// requestData is what a data request carries.
type requestData struct {
	Why string `json:"why,omitempty"`
	How string `json:"how,omitempty"`
}

func decode[T any](raw json.RawMessage) T {
	var v T
	if len(raw) > 0 {
		json.Unmarshal(raw, &v)
	}
	return v
}

func clipText(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// RenderState writes the case state as the agents read it: everything a
// fresh planner session needs to pick up where the last one left off.
func RenderState(c *Case, g *Graph, budget, used, active int) string {
	var b strings.Builder
	byKind := map[string][]*Node{}
	byID := map[int64]*Node{}
	for _, n := range g.Nodes {
		byKind[n.Kind] = append(byKind[n.Kind], n)
		byID[n.ID] = n
	}
	fmt.Fprintf(&b, "# Case state: case %d", c.ID)
	if c.Ticket != "" {
		fmt.Fprintf(&b, ", ticket %s", c.Ticket)
	}
	b.WriteString("\n\n")
	for _, n := range byKind[KindGoal] {
		fmt.Fprintf(&b, "Goal (G%d): %s\n", n.ID, n.Title)
		if n.Body != "" {
			fmt.Fprintf(&b, "%s\n", clipText(n.Body, 1500))
		}
	}
	b.WriteString("\n")

	if hints := byKind[KindHint]; len(hints) > 0 {
		b.WriteString("## The engineer's hints (they outrank the plan)\n\n")
		for _, n := range hints {
			fmt.Fprintf(&b, "- [%s] %s\n", n.Created.Format("15:04"), clipText(n.Title+" "+n.Body, 1200))
		}
		b.WriteString("\n")
	}

	// Facts and findings by the intent that produced them.
	children := map[int64][]*Node{}
	for _, n := range g.Nodes {
		if n.Parent != 0 {
			children[n.Parent] = append(children[n.Parent], n)
		}
	}
	intentsOf := map[int64][]*Node{}
	var loose []*Node
	for _, n := range byKind[KindIntent] {
		d := decode[intentData](n.Data)
		if d.Hypothesis != 0 && byID[d.Hypothesis] != nil {
			intentsOf[d.Hypothesis] = append(intentsOf[d.Hypothesis], n)
		} else {
			loose = append(loose, n)
		}
	}
	writeIntent := func(n *Node, indent string) {
		d := decode[intentData](n.Data)
		fmt.Fprintf(&b, "%s- intent I%d [%s] %s\n", indent, n.ID, n.Status, n.Title)
		if d.Summary != "" {
			fmt.Fprintf(&b, "%s  result: %s\n", indent, clipText(d.Summary, 800))
		}
		if d.Error != "" {
			fmt.Fprintf(&b, "%s  failed: %s\n", indent, clipText(d.Error, 300))
		}
		for _, ch := range children[n.ID] {
			switch ch.Kind {
			case KindFact:
				fd := decode[factData](ch.Data)
				rel := ""
				if len(fd.Supports) > 0 {
					rel += " supports " + ids("H", fd.Supports)
				}
				if len(fd.Contradicts) > 0 {
					rel += " contradicts " + ids("H", fd.Contradicts)
				}
				fmt.Fprintf(&b, "%s  - fact F%d%s: %s", indent, ch.ID, rel, clipText(ch.Title, 600))
				if fd.Evidence != "" {
					fmt.Fprintf(&b, " (evidence: %s)", clipText(fd.Evidence, 400))
				}
				b.WriteString("\n")
			case KindFinding:
				fd := decode[findingData](ch.Data)
				fmt.Fprintf(&b, "%s  - finding on H%d: %s -- %s\n", indent, fd.Hypothesis, fd.Verdict, clipText(ch.Title+" "+ch.Body, 600))
			}
		}
	}
	if hs := byKind[KindHypothesis]; len(hs) > 0 {
		b.WriteString("## Hypotheses\n\n")
		for _, h := range hs {
			fmt.Fprintf(&b, "### H%d [%s] %s\n", h.ID, h.Status, h.Title)
			if h.Body != "" {
				fmt.Fprintf(&b, "%s\n", clipText(h.Body, 800))
			}
			for _, n := range intentsOf[h.ID] {
				writeIntent(n, "")
			}
			b.WriteString("\n")
		}
	} else {
		b.WriteString("## Hypotheses\n\nNone yet.\n\n")
	}
	if len(loose) > 0 {
		b.WriteString("## Other intents\n\n")
		for _, n := range loose {
			writeIntent(n, "")
		}
		b.WriteString("\n")
	}
	if rs := byKind[KindDataRequest]; len(rs) > 0 {
		b.WriteString("## Data requests for the customer\n\n")
		for _, n := range rs {
			d := decode[requestData](n.Data)
			fmt.Fprintf(&b, "- D%d [%s] %s", n.ID, n.Status, n.Title)
			if d.Why != "" {
				fmt.Fprintf(&b, " -- why: %s", clipText(d.Why, 300))
			}
			if d.How != "" {
				fmt.Fprintf(&b, " -- how: %s", clipText(d.How, 500))
			}
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	if len(c.Todo) > 0 {
		b.WriteString("## Todo (persists across planner wakes)\n\n")
		todo := append([]TodoItem(nil), c.Todo...)
		sort.SliceStable(todo, func(i, j int) bool { return todo[i].Step < todo[j].Step })
		for _, t := range todo {
			fmt.Fprintf(&b, "%d. [%s] %s", t.Step, t.Status, t.Title)
			if t.Needs != "" {
				fmt.Fprintf(&b, " (needs: %s)", t.Needs)
			}
			if t.Intent != 0 {
				fmt.Fprintf(&b, " -> I%d", t.Intent)
			}
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "## Budget\n\n%d of %d intents used; %d queued or running.\n", used, budget, active)
	return b.String()
}

func ids(prefix string, xs []int64) string {
	var parts []string
	for _, x := range xs {
		parts = append(parts, fmt.Sprintf("%s%d", prefix, x))
	}
	return strings.Join(parts, ",")
}
