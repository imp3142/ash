package brief

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"ash/internal/classify"
	"ash/internal/cluster"
)

// A model that drafts a reply from the brief can name rules nobody gave it:
// a cluster ASH has no such thing as, a modifier its classifier cannot
// produce, or a real cluster it never saw defined and so explains from the
// name alone. Check finds each of them in a draft so that the draft can be
// sent back with the list -- the model is made to look a name up rather than
// asked to remember to.

// Names is the rule catalogue a draft is checked against.
type Names struct {
	Clusters    *cluster.Registry
	Classifiers *classify.Registry
	// Action and Feature report whether a name exists; nil skips the check.
	Action  func(string) bool
	Feature func(string) bool
}

// Problem is one name in a draft the model had no basis for.
type Problem struct {
	Name string `json:"name"`
	// Kind is "invented" (no such rule) or "undefined" (a real rule that
	// neither the brief nor any tool result the model read defines).
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
}

var ruleName = regexp.MustCompile(`[a-z][a-z0-9_]*(?:\.[a-z0-9_]+)+(?:\|[a-z0-9_]+)*`)

// Check lists the names in reply that are invented, or real but undefined in
// seen -- the brief and every tool result the model was given.
func Check(reply string, names Names, seen string) []Problem {
	found := map[string]Problem{}
	note := func(p Problem) {
		if _, dup := found[p.Name]; !dup {
			found[p.Name] = p
		}
	}
	for _, tok := range ruleName.FindAllString(reply, -1) {
		for _, key := range expandKey(strings.TrimRight(tok, ".")) {
			switch {
			case strings.HasPrefix(key, "cluster."):
				if names.Clusters == nil {
					continue
				}
				if _, ok := names.Clusters.Get(key); !ok {
					note(Problem{Name: key, Kind: "invented", Detail: "ASH has no cluster of that name"})
				} else if !strings.Contains(seen, key) {
					note(Problem{Name: key, Kind: "undefined",
						Detail: "a real cluster, but neither the brief nor any tool result you read defines it"})
				}
			case strings.HasPrefix(key, "action."):
				if names.Action == nil {
					continue
				}
				if !names.Action(key) {
					note(Problem{Name: key, Kind: "invented", Detail: "ASH has no obvious action of that name"})
				} else if !strings.Contains(seen, key) {
					note(Problem{Name: key, Kind: "undefined",
						Detail: "a real obvious action, but it was not in the brief and you did not look it up"})
				}
			default:
				if names.Classifiers == nil || (names.Feature != nil && names.Feature(key)) {
					continue
				}
				c, _, _, ok := names.Classifiers.Lookup(key)
				if c == nil {
					continue // a feature, a variable, a file: not a rule name
				}
				if !ok {
					note(Problem{Name: key, Kind: "invented", Detail: fmt.Sprintf(
						"classifier %s has no modifier %q (it has: %s)", c.Name,
						key[len(c.Name)+1:], strings.Join(c.Modifiers(), ", "))})
				} else if !strings.Contains(seen, c.Name) {
					note(Problem{Name: key, Kind: "undefined",
						Detail: "a real classifier, but neither the brief nor any tool result you read defines it"})
				}
			}
		}
	}
	out := make([]Problem, 0, len(found))
	for _, p := range found {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// RevisionNote is what goes back to the model with its draft.
func RevisionNote(draft string, problems []Problem) string {
	var w strings.Builder
	fmt.Fprintf(&w, "\n\n---\n\n## Your draft\n\n%s\n\n## ASH's check of the draft\n\n", strings.TrimSpace(draft))
	fmt.Fprintf(&w, "Before the draft goes to the engineer, ASH checked every rule name in it against "+
		"its catalogue and against what you were shown:\n\n")
	for _, p := range problems {
		fmt.Fprintf(&w, "- `%s` -- %s\n", p.Name, p.Detail)
	}
	fmt.Fprintf(&w, "\nFor a name ASH does not have, remove it, or replace it with the rule the brief "+
		"actually reports. For a real rule you were not shown, look it up with ash__describe_rule "+
		"(or ash__explain_cluster for a cluster), and keep what you wrote about it only if the "+
		"definition and this problem's data support it. Then write the whole reply again, "+
		"complete, as it should go to the engineer -- not a list of changes.\n")
	return w.String()
}
