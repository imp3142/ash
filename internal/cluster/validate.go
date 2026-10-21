package cluster

import (
	"fmt"
	"strings"

	"ash/internal/classify"
)

// Validate lints the cluster packs against the classifier registry. A cluster
// that names a modifier nobody produces can never match, and it would fail
// silently -- which is the worst way for a rule layer to be wrong.
func Validate(reg *Registry, cls *classify.Registry) []string {
	var out []string
	bad := func(c *Cluster, f string, a ...any) {
		out = append(out, fmt.Sprintf("%s [%s]: %s", c.Name, c.Pack, fmt.Sprintf(f, a...)))
	}
	for _, c := range reg.All() {
		if c.Title == "" {
			bad(c, "no title")
		}
		switch strings.ToLower(c.Kind) {
		case "", "symptom", "context":
		default:
			bad(c, "unknown kind %q: want \"symptom\" or \"context\"", c.Kind)
		}
		switch c.agg() {
		case AggWeightedMin, AggMin, AggProduct, AggLukasiewicz, AggWeightedMean:
		default:
			bad(c, "unknown aggregate %q", c.Aggregate)
		}
		required := 0
		seen := map[string]bool{}
		for _, group := range []struct {
			label string
			list  []Member
		}{{"member", c.Members}, {"exclude", c.Excludes}} {
			for i := range group.list {
				m := &group.list[i]
				if m.Classifier == "" || m.Modifier == "" {
					bad(c, "%s %d needs both a classifier and a modifier", group.label, i)
					continue
				}
				if seen[m.key()] {
					bad(c, "%s %q listed twice", group.label, m.key())
				}
				seen[m.key()] = true
				if group.label == "member" && m.Required {
					required++
				}
				if m.Weight < 0 || m.Weight > 1 {
					bad(c, "%s %q: weight %v is outside [0,1]", group.label, m.key(), m.Weight)
				}
				if m.Min < 0 || m.Min > 1 {
					bad(c, "%s %q: min %v is outside [0,1]", group.label, m.key(), m.Min)
				}
				if cls == nil {
					continue
				}
				target, ok := cls.Get(m.Classifier)
				if !ok {
					bad(c, "%s %q names unknown classifier %q", group.label, m.key(), m.Classifier)
					continue
				}
				for _, mod := range append([]string{m.Modifier}, m.Or...) {
					if !hasModifier(target, mod) {
						bad(c, "%s %q: classifier %q has no modifier %q (has: %s)",
							group.label, m.key(), m.Classifier, mod,
							strings.Join(target.Modifiers(), ", "))
					}
				}
			}
		}
		if required == 0 && c.agg() == AggWeightedMean {
			// A tolerant aggregate with nothing required will match almost
			// anything, which is how a cluster becomes noise.
			bad(c, "weighted_mean with no required member: this cluster will match nearly everything")
		}
		// FloorWarn is the default cut-off: a cluster that reaches it on its
		// required members alone will match every collection where those
		// happen to hold, which for a configuration precondition is most of
		// them. Mark the cluster decisive if that is genuinely intended.
		const floorWarn = 0.40
		if f := c.Floor(); f >= floorWarn && !c.Decisive {
			bad(c, "scores %.2f on its required members alone, at or above the %.2f cut-off: "+
				"it will match whenever those hold, with no supporting evidence. Raise the strongest "+
				"supporting weight above %.2f, add a second required member, or set \"decisive\": true "+
				"if one fact really does settle it", f, floorWarn, 1-floorWarn)
		}
		if len(c.Members) > 8 {
			bad(c, "%d members: a cluster is meant to be a minimal set, so this is probably two clusters",
				len(c.Members))
		}
	}
	return out
}

func hasModifier(c *classify.Classifier, modifier string) bool {
	for _, m := range c.Modifiers() {
		if m == modifier {
			return true
		}
	}
	return false
}
