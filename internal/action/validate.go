package action

import (
	"fmt"
	"regexp"
	"strings"

	"ash/internal/classify"
	"ash/internal/feature"
)

var clusterRef = regexp.MustCompile(`\{\s*#([^{}\s]+)\s*\}`)

// Validate lints the action packs against the classifier, feature and cluster
// layers. isCluster reports whether a {#name} reference names a declared
// cluster; nil rejects every cluster reference.
func Validate(reg *Registry, cls *classify.Registry, feats *feature.Registry, isCluster func(string) bool) []string {
	var out []string
	bad := func(a *Action, f string, args ...any) {
		out = append(out, fmt.Sprintf("%s [%s]: %s", a.Name, a.Pack, fmt.Sprintf(f, args...)))
	}
	// Cluster references are checked here; the classifier linter knows
	// nothing about clusters.
	known := func(ref string) bool { return strings.HasPrefix(ref, "#") }
	for _, a := range reg.All() {
		if a.Title == "" {
			bad(a, "no title")
		}
		switch a.Kind {
		case Violation, Remedy:
		case RuleOfThumb:
			if a.Source == "" {
				bad(a, "a rule of thumb needs a source: where the advice is published")
			}
		default:
			bad(a, "unknown kind %q: want one of %s", a.Kind, strings.Join(Kinds, ", "))
		}
		if a.Source != "" && !strings.HasPrefix(a.Source, "https://") && !strings.HasPrefix(a.Source, "http://") {
			bad(a, "source %q is not a URL", a.Source)
		}
		if len(a.Labels) == 0 {
			bad(a, "no labels: give at least one of %s", strings.Join(Labels, ", "))
		}
		for _, l := range a.Labels {
			if !IsLabel(l) {
				bad(a, "label %q is not in the vocabulary (%s)", l, strings.Join(Labels, ", "))
			}
		}
		if SeverityRank(a.Severity) == len(severities) {
			bad(a, "unknown severity %q: want one of %s", a.Severity, strings.Join(severities, ", "))
		}
		if strings.TrimSpace(a.When) == "" {
			bad(a, "no when expression")
		}
		if strings.TrimSpace(a.Do) == "" || strings.TrimSpace(a.Why) == "" {
			bad(a, "an obvious action needs both what to do and why")
		}
		if a.Min > 1 {
			bad(a, "min %.2f can never be reached", a.Min)
		}
		for _, e := range []struct{ where, src string }{{"when", a.When}, {"applies_when", a.AppliesWhen}} {
			where, src := e.where, e.src
			for _, p := range classify.ExprProblems(cls, feats, src, known) {
				bad(a, "%s %s", where, p)
			}
			for _, p := range classify.NegationProblems(cls, src) {
				bad(a, "%s %s", where, p)
			}
			for _, m := range clusterRef.FindAllStringSubmatch(src, -1) {
				if isCluster == nil || !isCluster(m[1]) {
					bad(a, "%s references unknown cluster %q", where, m[1])
				}
			}
		}
		for _, ref := range a.Evidence {
			for _, p := range classify.ExprProblems(cls, feats, "{"+ref+"}", nil) {
				bad(a, "evidence %s", p)
			}
		}
		for _, s := range a.Supersedes {
			if _, ok := reg.Get(s); !ok {
				bad(a, "supersedes unknown action %q", s)
			}
			if s == a.Name {
				bad(a, "supersedes itself")
			}
		}
	}
	return out
}
