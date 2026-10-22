package classify

import (
	"fmt"
	"regexp"
	"strings"

	"ash/internal/derive"
	"ash/internal/feature"
)

var knownAlgos = map[string][]string{
	"shape":       {"constant", "steady", "fluctuating", "spiky", "rising", "falling", "step", "trending"},
	"dynamics":    {"constant", "steady", "fluctuating", "spiky", "rising", "falling", "step", "trending"},
	"trend":       {"rising", "flat", "falling"},
	"variability": {"constant", "steady", "variable", "erratic"},
	"burstiness":  {"smooth", "bursty", "very_bursty"},
	"duty_cycle":  {"never", "rarely", "intermittently", "mostly", "always", "ever"},
	"bimodality":  {"unimodal", "bimodal"},
	"changepoint": {"stable", "shifted"},
	"imbalance":   {"balanced", "mild", "severe", "concentrated"},
	"correlate":   nil, // modifiers are the candidate names plus "none"
	"scalability": {"scaling", "plateau", "collapse"},
	"periodicity": {"periodic", "aperiodic"},
	"residual":    {"explained", "unexplained", "excess", "deficit", "drift_up", "drift_down"},
}

var refRe = regexp.MustCompile(`\{([^{}]*(?:\{[^{}]*\})?[^{}]*)\}`)

// Validate lints the classifier packs against the feature registry: every
// feature an expression names must exist, every algorithm and modifier must be
// one the code implements, and every band must be monotonic. Getting this
// wrong is the most likely way to break a pack, and the cost of catching it
// here is nothing.
func Validate(reg *Registry, feats *feature.Registry, res *derive.Resolver) []string {
	var out []string
	bad := func(c *Classifier, f string, a ...any) {
		out = append(out, fmt.Sprintf("%s [%s]: %s", c.Name, c.Pack, fmt.Sprintf(f, a...)))
	}
	checkExpr := func(c *Classifier, where, src string) {
		if strings.TrimSpace(src) == "" {
			return
		}
		for _, m := range refRe.FindAllStringSubmatch(src, -1) {
			ref := strings.TrimSpace(m[1])
			switch {
			case ref == "m" || ref == "x":
			case strings.HasPrefix(ref, "@"):
				name := strings.TrimPrefix(ref, "@")
				if !classifierRefResolves(reg, name) {
					bad(c, "%s references unknown classifier or modifier %q", where, ref)
				}
			default:
				if !featureRefResolves(feats, ref) {
					bad(c, "%s references unknown feature %q", where, ref)
				}
			}
		}
	}
	checkFeature := func(c *Classifier, where, sel string) {
		if sel == "" {
			return
		}
		if !featureRefResolves(feats, sel) {
			bad(c, "%s references unknown feature %q", where, sel)
		}
	}

	for _, c := range reg.All() {
		if c.Title == "" {
			bad(c, "no title")
		}
		checkExpr(c, "metric", c.Metric)
		checkExpr(c, "applies_when", c.AppliesWhen)
		for _, sel := range c.Requires {
			checkFeature(c, "requires", sel)
		}
		for gi := range c.Groups {
			g := &c.Groups[gi]
			if g.Name == "" {
				bad(c, "group %d has no name", gi)
			}
			if g.Of != "" && !derive.IsAccessor(g.Of) {
				bad(c, "group %q: %q is not a reducer", g.Name, g.Of)
			}
			switch g.kind() {
			case TypeBands:
				if c.Metric == "" {
					bad(c, "group %q needs a metric", g.Name)
				}
				if len(g.Modifiers) == 0 {
					bad(c, "group %q declares no modifiers", g.Name)
				}
				for _, m := range g.Modifiers {
					checkBands(c, g, m, bad)
					checkExpr(c, "group "+g.Name+" modifier "+m.Name, m.When)
				}
			case TypeAlgo:
				allowed, ok := knownAlgos[g.Algo]
				if !ok {
					bad(c, "group %q: unknown algorithm %q", g.Name, g.Algo)
					continue
				}
				if allowed != nil {
					for _, m := range g.Modifiers {
						if !contains(allowed, m.Name) {
							bad(c, "group %q: algorithm %q has no modifier %q (has: %s)",
								g.Name, g.Algo, m.Name, strings.Join(allowed, ", "))
						}
					}
				}
				switch g.Algo {
				case "imbalance":
					if g.Over == "" {
						bad(c, "group %q: imbalance needs \"over\"", g.Name)
					}
					checkFeature(c, "group "+g.Name+" over", g.Over)
				case "correlate":
					if len(g.Candidates) == 0 {
						bad(c, "group %q: correlate needs candidates", g.Name)
					}
					names := map[string]bool{"none": true}
					for _, cand := range g.Candidates {
						checkFeature(c, "group "+g.Name+" candidate "+cand.Name, cand.Feature)
						names[cand.Name] = true
					}
					for _, m := range g.Modifiers {
						if !names[m.Name] {
							bad(c, "group %q: modifier %q is not a candidate name", g.Name, m.Name)
						}
					}
					if g.On != "" && g.On != "levels" && g.On != "changes" {
						bad(c, "group %q: on must be levels or changes, not %q", g.Name, g.On)
					}
				case "residual":
					if len(g.Candidates) == 0 {
						bad(c, "group %q: residual needs candidates, the drivers that should explain the metric", g.Name)
					}
					for _, cand := range g.Candidates {
						checkFeature(c, "group "+g.Name+" candidate "+cand.Name, cand.Feature)
					}
				case "scalability":
					checkFeature(c, "group "+g.Name+" x", g.X)
					checkFeature(c, "group "+g.Name+" y", g.Y)
				case "duty_cycle":
					if g.Threshold == nil {
						bad(c, "group %q: duty_cycle needs a threshold", g.Name)
					}
				}
			case TypeMatch:
				if g.From == "" {
					bad(c, "group %q: a match group needs \"from\"", g.Name)
				}
				checkFeature(c, "group "+g.Name+" from", g.From)
				for _, m := range g.Modifiers {
					if len(m.Match) == 0 {
						bad(c, "group %q modifier %q: no match patterns", g.Name, m.Name)
					}
					for _, pat := range m.Match {
						if _, err := regexp.Compile(pat); err != nil {
							bad(c, "group %q modifier %q: %v", g.Name, m.Name, err)
						}
					}
				}
			case TypeRules, TypeFuzzy:
				complements := 0
				for _, m := range g.Modifiers {
					checkNegations(reg, c, m.When, bad)
					if m.Complement {
						complements++
						if m.When != "" {
							bad(c, "group %q modifier %q: a complement is defined by its siblings, "+
								"so it must not also carry a \"when\"", g.Name, m.Name)
						}
						continue
					}
					if m.When == "" {
						bad(c, "group %q modifier %q: %s groups need \"when\" (or \"complement\")",
							g.Name, m.Name, g.kind())
					}
					checkExpr(c, "group "+g.Name+" modifier "+m.Name, m.When)
					if res != nil && m.When != "" {
						if _, err := res.EvalWith(m.When, map[string]derive.Val{
							"m": derive.Scalar(0), "x": derive.Scalar(0),
						}); err != nil {
							bad(c, "group %q modifier %q: %v", g.Name, m.Name, err)
						}
					}
				}
			}
		}
	}
	return out
}

func checkBands(c *Classifier, g *Group, m Modifier, bad func(*Classifier, string, ...any)) {
	shapes := 0
	for _, n := range []int{len(m.Up), len(m.Down), len(m.Band), len(m.At)} {
		if n > 0 {
			shapes++
		}
	}
	if m.Eq != nil {
		shapes++
	}
	if m.When != "" {
		shapes++
	}
	switch {
	case shapes == 0:
		bad(c, "group %q modifier %q: no membership shape (up/down/band/at/eq/when)", g.Name, m.Name)
	case shapes > 1:
		bad(c, "group %q modifier %q: %d membership shapes; exactly one is used", g.Name, m.Name, shapes)
	}
	if n := len(m.Up); n != 0 && n != 2 {
		bad(c, "group %q modifier %q: \"up\" takes 2 numbers, got %d", g.Name, m.Name, n)
	}
	if n := len(m.Down); n != 0 && n != 2 {
		bad(c, "group %q modifier %q: \"down\" takes 2 numbers, got %d", g.Name, m.Name, n)
	}
	if n := len(m.At); n != 0 && n != 3 {
		bad(c, "group %q modifier %q: \"at\" takes 3 numbers, got %d", g.Name, m.Name, n)
	}
	if n := len(m.Band); n != 0 {
		if n != 4 {
			bad(c, "group %q modifier %q: \"band\" takes 4 numbers, got %d", g.Name, m.Name, n)
		} else {
			for i := 1; i < 4; i++ {
				if m.Band[i] < m.Band[i-1] {
					bad(c, "group %q modifier %q: band must be non-decreasing, got %v", g.Name, m.Name, m.Band)
					break
				}
			}
		}
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// featureRefResolves accepts a feature name with an optional instance and an
// optional reducer suffix.
func featureRefResolves(feats *feature.Registry, ref string) bool {
	base := ref
	if i := strings.Index(base, "{"); i >= 0 {
		if j := strings.Index(base[i:], "}"); j >= 0 {
			base = base[:i] + base[i+j+1:]
		}
	}
	base = strings.TrimSuffix(base, ".")
	for {
		if _, ok := feats.Get(base); ok {
			return true
		}
		i := strings.LastIndex(base, ".")
		if i < 0 {
			return false
		}
		base = base[:i]
	}
}

// classifierRefResolves accepts "<classifier>", "<classifier>.<modifier>" and
// "<classifier>.<modifier>+" (the band and every worse one).
func classifierRefResolves(reg *Registry, ref string) bool {
	if _, ok := reg.Get(ref); ok {
		return true
	}
	for i := len(ref) - 1; i >= 0; i-- {
		if ref[i] != '.' {
			continue
		}
		c, ok := reg.Get(ref[:i])
		if !ok {
			continue
		}
		return contains(c.Modifiers(), strings.TrimSuffix(ref[i+1:], "+"))
	}
	return false
}

// singleBandNegation flags fnot({@classifier.band}) where band is not the last
// in its group. Negating one band only excludes values inside it, so a worse
// value satisfies the negation -- which is how a composite ends up asserting
// "no saturation" while a severe band is at 1.0. The "+" form is the fix.
var negationRe = regexp.MustCompile(`fnot\(\{@([a-zA-Z0-9_.]+)\}\)`)

func checkNegations(reg *Registry, c *Classifier, expr string, bad func(*Classifier, string, ...any)) {
	for _, p := range NegationProblems(reg, expr) {
		bad(c, "%s", p)
	}
}

// NegationProblems is the single-band negation check for an expression written
// outside a classifier pack.
func NegationProblems(reg *Registry, expr string) []string {
	var out []string
	for _, m := range negationRe.FindAllStringSubmatch(expr, -1) {
		ref := m[1]
		i := strings.LastIndex(ref, ".")
		if i < 0 {
			continue
		}
		target, ok := reg.Get(ref[:i])
		if !ok {
			continue
		}
		band := ref[i+1:]
		for _, g := range target.Groups {
			if g.kind() != TypeBands {
				continue
			}
			for j, mod := range g.Modifiers {
				if mod.Name != band {
					continue
				}
				if j < len(g.Modifiers)-1 {
					worse := make([]string, 0, len(g.Modifiers)-j-1)
					for _, w := range g.Modifiers[j+1:] {
						worse = append(worse, w.Name)
					}
					out = append(out, fmt.Sprintf("negates %q, but %q is not the worst band in its group: a value in %s "+
						"leaves it at zero and satisfies the negation. Write {@%s+} to mean "+
						"\"that band or worse\"", ref, band, strings.Join(worse, "/"), ref))
				}
			}
		}
	}
	return out
}

// ExprProblems lints the references in an expression written outside the
// classifier packs: every {feature} must exist and every {@classifier.modifier}
// must be declared. known accepts the references the caller resolves itself.
func ExprProblems(reg *Registry, feats *feature.Registry, src string, known func(string) bool) []string {
	var out []string
	for _, m := range refRe.FindAllStringSubmatch(src, -1) {
		ref := strings.TrimSpace(m[1])
		switch {
		case known != nil && known(ref):
		case strings.HasPrefix(ref, "@"):
			if !classifierRefResolves(reg, strings.TrimPrefix(ref, "@")) {
				out = append(out, fmt.Sprintf("references unknown classifier or modifier %q", ref))
			}
		default:
			if !featureRefResolves(feats, ref) {
				out = append(out, fmt.Sprintf("references unknown feature %q", ref))
			}
		}
	}
	return out
}

// FeaturesUsed returns the feature names the classifier packs actually read.
// The feature layer is deliberately wider than the classifier layer -- it is
// the evidence a human or an LLM reads directly, and much of it is inventory
// rather than symptom -- so a feature nobody classifies is not a fault. It is
// still worth being able to see the number rather than assume it.
func FeaturesUsed(reg *Registry, feats *feature.Registry) map[string]bool {
	used := map[string]bool{}
	note := func(ref string) {
		if n, ok := featureRefName(feats, ref); ok {
			used[n] = true
		}
	}
	expr := func(src string) {
		for _, m := range refRe.FindAllStringSubmatch(src, -1) {
			ref := strings.TrimSpace(m[1])
			if ref == "m" || ref == "x" || strings.HasPrefix(ref, "@") {
				continue
			}
			note(ref)
		}
	}
	for _, c := range reg.All() {
		expr(c.Metric)
		expr(c.AppliesWhen)
		for _, sel := range c.Requires {
			note(sel)
		}
		for gi := range c.Groups {
			g := &c.Groups[gi]
			note(g.From)
			note(g.Over)
			note(g.X)
			note(g.Y)
			for _, cand := range g.Candidates {
				note(cand.Feature)
			}
			for mi := range g.Modifiers {
				expr(g.Modifiers[mi].When)
			}
		}
	}
	// A derived feature is itself an expression over other features, so the
	// raw counters feeding a ratio or a correlation are read too, just one
	// step removed. Counting only the direct edges would report most of the
	// status counters as unused when every one of them is behind a derived
	// feature a classifier does read.
	for changed := true; changed; {
		changed = false
		for name := range used {
			r, ok := feats.Get(name)
			if !ok || r.Source.Expr == "" {
				continue
			}
			for _, m := range refRe.FindAllStringSubmatch(r.Source.Expr, -1) {
				ref := strings.TrimSpace(m[1])
				if ref == "m" || ref == "x" || strings.HasPrefix(ref, "@") {
					continue
				}
				if n, ok := featureRefName(feats, ref); ok && !used[n] {
					used[n] = true
					changed = true
				}
			}
		}
	}
	return used
}

// featureRefName resolves a reference such as "os.cpu.idle{all}.avg" to the
// feature it names, by trimming selectors and accessors until something in the
// registry matches -- the same walk Validate does to decide whether the
// reference is real.
func featureRefName(feats *feature.Registry, ref string) (string, bool) {
	base := ref
	if i := strings.Index(base, "{"); i >= 0 {
		if j := strings.Index(base[i:], "}"); j >= 0 {
			base = base[:i] + base[i+j+1:]
		}
	}
	base = strings.TrimSuffix(base, ".")
	for {
		if _, ok := feats.Get(base); ok {
			return base, true
		}
		i := strings.LastIndex(base, ".")
		if i < 0 {
			return "", false
		}
		base = base[:i]
	}
}
