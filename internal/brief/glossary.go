package brief

import (
	"fmt"
	"sort"
	"strings"

	"ash/internal/classify"
	"ash/internal/cluster"
)

// The brief names a great many rules -- clusters below the cut-off, the
// classifiers a precedent agrees or differs on, the members of a finding --
// and a model handed "net.accept_queue.clean" or "io.queue_depth.very_deep"
// with no meaning attached will guess one. The glossary gives every name the
// brief uses without explaining it: what it measures and, for a modifier,
// when it holds, in the units it is judged in. It is the brief's own
// dictionary, so that a name the model uses either comes from it or was
// looked up (see Check).

// Term is one glossary entry: a cluster, or a classifier with the modifiers
// the brief mentions.
type Term struct {
	Name      string         `json:"name"`
	Kind      string         `json:"kind"` // cluster or classifier
	Title     string         `json:"title"`
	Meaning   string         `json:"meaning,omitempty"`
	Unit      string         `json:"unit,omitempty"`
	Modifiers []TermModifier `json:"modifiers,omitempty"`
}

// TermModifier is one modifier of a classifier: its name, when it holds and
// what it means.
type TermModifier struct {
	Name string `json:"name"`
	When string `json:"when,omitempty"`
	Doc  string `json:"doc,omitempty"`
}

// glossary builds the entries for every name b uses that it does not
// already explain. Symptoms and standing facts are explained where they are
// listed -- doc, members, the value judged and its band -- so for their
// members only the classifier's meaning is added; everything else gets its
// modifiers too.
func glossary(b *Brief, clusters *cluster.Registry, cls *classify.Registry) []Term {
	explained := map[string]bool{}
	for _, f := range append(append([]Finding{}, b.Symptoms...), b.Standing...) {
		explained[f.Cluster] = true
	}

	clusterNames := map[string]bool{}
	for _, f := range b.NearMiss {
		clusterNames[f.Cluster] = true
	}
	for _, p := range b.Precedents {
		for _, s := range p.Shared {
			clusterNames[strings.Fields(s)[0]] = true
		}
	}
	for _, u := range b.Uncovered {
		clusterNames[u.Cluster] = true
	}

	// classifier name -> modifiers to define (nil: meaning only).
	want := map[string]map[string]bool{}
	add := func(key string, withModifier bool) {
		for _, k := range expandKey(key) {
			if cls == nil {
				return
			}
			c, _, m, ok := cls.Lookup(k)
			if c == nil {
				continue
			}
			if want[c.Name] == nil {
				want[c.Name] = map[string]bool{}
			}
			if ok && m != nil && withModifier {
				want[c.Name][m.Name] = true
			}
		}
	}
	for _, f := range append(append([]Finding{}, b.Symptoms...), b.Standing...) {
		for _, e := range f.Evidence {
			add(e.Key, len(f.Why) == 0)
		}
		for _, k := range f.Missing {
			add(k, true)
		}
	}
	for _, f := range b.NearMiss {
		for _, e := range f.Evidence {
			add(e.Key, true)
		}
		for _, k := range f.Missing {
			add(k, true)
		}
	}
	for _, p := range b.Precedents {
		for _, k := range append(append([]string{}, p.Agreements...), p.Differences...) {
			add(k, true)
		}
	}
	for _, v := range b.Unexpected {
		for _, k := range append(append([]string{}, v.Rule.If...), v.Rule.Then) {
			add(k, true)
		}
	}

	var out []Term
	if clusters != nil {
		for _, name := range sortedSet(clusterNames) {
			if explained[name] {
				continue
			}
			c, ok := clusters.Get(name)
			if !ok {
				continue
			}
			t := Term{Name: name, Kind: "cluster", Title: c.Title, Meaning: firstSentence(c.Doc)}
			var members []string
			for i := range c.Members {
				members = append(members, shortKey(strings.Join(memberKeys(&c.Members[i]), "|")))
			}
			if len(members) > 0 {
				t.Unit = "members: " + strings.Join(members, ", ")
			}
			out = append(out, t)
		}
	}
	for _, name := range sortedSet(boolKeys(want)) {
		c, _ := cls.Get(name)
		t := Term{Name: name, Kind: "classifier", Title: c.Title, Meaning: firstSentence(c.Doc), Unit: c.Unit}
		for gi := range c.Groups {
			g := &c.Groups[gi]
			for mi := range g.Modifiers {
				m := &g.Modifiers[mi]
				if !want[name][m.Name] {
					continue
				}
				when := classify.Definition(m)
				if when != "" && g.Of != "" && g.Of != "avg" {
					when += " (" + g.Of + " over the capture)"
				}
				t.Modifiers = append(t.Modifiers, TermModifier{Name: m.Name, When: when, Doc: firstSentence(m.Doc)})
			}
		}
		out = append(out, t)
	}
	return out
}

// expandKey turns a brief key -- "io.write_latency.poor|severe" or a plain
// "net.accept_queue.clean" -- into full classifier.modifier keys.
func expandKey(key string) []string {
	parts := strings.Split(key, "|")
	i := strings.LastIndexByte(parts[0], '.')
	if i <= 0 {
		return parts[:1]
	}
	out := []string{parts[0]}
	for _, p := range parts[1:] {
		out = append(out, parts[0][:i+1]+p)
	}
	return out
}

func memberKeys(m *cluster.Member) []string {
	out := []string{m.Classifier + "." + m.Modifier}
	for _, alt := range m.Or {
		out = append(out, m.Classifier+"."+alt)
	}
	return out
}

// firstSentence keeps a doc to its first sentence, so the glossary stays a
// glossary and the brief does not double in size.
func firstSentence(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	for from := 0; ; {
		i := strings.Index(s[from:], ". ")
		if i < 0 {
			break
		}
		end := from + i
		// "i.e. " and "e.g. " end an abbreviation, not a sentence.
		if strings.HasSuffix(s[:end], "i.e") || strings.HasSuffix(s[:end], "e.g") || strings.HasSuffix(s[:end], "vs") {
			from = end + 2
			continue
		}
		s = s[:end+1]
		break
	}
	if len(s) > 240 {
		s = s[:237] + "..."
	}
	return s
}

func sortedSet(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func boolKeys[V any](m map[string]V) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

// writeGlossary renders the glossary section.
func writeGlossary(w *strings.Builder, terms []Term) {
	if len(terms) == 0 {
		return
	}
	fmt.Fprintf(w, "\n## Glossary\n\n")
	fmt.Fprintf(w, "What the names used above mean, for every name not already explained where it "+
		"appears. A cluster or classifier that is neither here nor explained above is not "+
		"something ASH told you: look it up with ash__describe_rule before relying on it.\n\n")
	for _, t := range terms {
		fmt.Fprintf(w, "- **%s** (%s) -- %s", t.Name, t.Kind, t.Title)
		if t.Meaning != "" && !strings.EqualFold(strings.TrimSuffix(t.Meaning, "."), t.Title) {
			fmt.Fprintf(w, ". %s", t.Meaning)
		}
		if t.Unit != "" {
			if t.Kind == "classifier" {
				fmt.Fprintf(w, " Measured in %s.", t.Unit)
			} else {
				fmt.Fprintf(w, " (%s)", t.Unit)
			}
		}
		fmt.Fprintln(w)
		for _, m := range t.Modifiers {
			fmt.Fprintf(w, "  - %s", m.Name)
			if m.When != "" {
				fmt.Fprintf(w, ": %s", m.When)
			}
			if m.Doc != "" {
				fmt.Fprintf(w, " -- %s", m.Doc)
			}
			fmt.Fprintln(w)
		}
	}
}
