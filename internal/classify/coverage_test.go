package classify_test

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"ash/internal/classify"
	"ash/internal/feature"
)

// statusNotClassified lists the status variables no classifier needs to
// read, and why. Every other one must reach a verdict: a counter MySQL keeps
// and ASH extracts but never judges is evidence thrown away.
var statusNotClassified = map[string]string{}

var featureRefRe = regexp.MustCompile(`\{([a-zA-Z][^{}@]*(?:\{[^{}]*\}[^{}]*)?)\}`)

// TestEveryStatusVariableIsClassified checks that each status variable is
// read by some classifier, directly or through derived features. (validate
// separately requires every classifier to be named by a cluster or an
// action, so this reaches stage #3.)
func TestEveryStatusVariableIsClassified(t *testing.T) {
	feats := feature.NewRegistry()
	loadPacks(t, filepath.Join("..", "..", "features"), feats.LoadPack)
	cls := classify.NewRegistry()
	loadPacks(t, filepath.Join("..", "..", "classifiers"), cls.LoadPack)

	byName := map[string]*feature.Rule{}
	var names []string
	for _, r := range feats.Rules() {
		byName[r.Name] = r
		names = append(names, r.Name)
	}
	// Longest first, so "x.rate" resolves to x and not to a shorter name.
	sort.Slice(names, func(i, j int) bool { return len(names[i]) > len(names[j]) })
	resolve := func(sel string) string {
		sel = regexp.MustCompile(`\{[^{}]*\}`).ReplaceAllString(sel, "")
		for _, n := range names {
			if sel == n || strings.HasPrefix(sel, n+".") {
				return n
			}
		}
		return ""
	}
	refs := func(text string) []string {
		var out []string
		for _, m := range featureRefRe.FindAllStringSubmatch(text, -1) {
			if n := resolve(m[1]); n != "" {
				out = append(out, n)
			}
		}
		return out
	}

	used := map[string]bool{}
	var mark func(n string)
	mark = func(n string) {
		if used[n] {
			return
		}
		used[n] = true
		if r := byName[n]; r != nil {
			srcs := append([]feature.Source{r.Source}, r.Sources...)
			for _, s := range srcs {
				if s.Kind == "expr" {
					for _, m := range refs(s.Expr) {
						mark(m)
					}
				}
			}
		}
	}
	for _, c := range cls.All() {
		var text []string
		text = append(text, c.Metric, c.AppliesWhen)
		text = append(text, c.Requires...)
		for _, g := range c.Groups {
			for _, m := range g.Modifiers {
				text = append(text, m.When)
			}
			for _, sel := range []string{g.From, g.Over, g.X, g.Y} {
				if sel != "" {
					text = append(text, "{"+sel+"}")
				}
			}
			for _, cand := range g.Candidates {
				text = append(text, "{"+cand.Feature+"}")
			}
		}
		for _, n := range refs(strings.Join(text, " ")) {
			mark(n)
		}
	}

	var missing []string
	for _, r := range feats.Rules() {
		if !strings.HasPrefix(r.Name, "mysql.status.") || r.Bulk {
			continue
		}
		if _, ok := statusNotClassified[r.Name]; ok || used[r.Name] {
			continue
		}
		missing = append(missing, r.Name)
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		if os.Getenv("ASH_LIST_UNCLASSIFIED") != "" {
			t.Logf("unclassified:\n%s", strings.Join(missing, "\n"))
		}
		t.Errorf("%d status variable(s) no classifier reads, e.g. %s (ASH_LIST_UNCLASSIFIED=1 lists them)",
			len(missing), strings.Join(missing[:min(5, len(missing))], ", "))
	}
}
