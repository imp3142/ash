package classify

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"ash/internal/derive"
	"ash/internal/feature"
)

// Engine evaluates classifiers against one collection's features.
type Engine struct {
	Res *derive.Resolver
	Reg *Registry

	cache map[string]*Result
	inFly map[string]bool
	// reads counts the grounded features (and grounded classifiers) the
	// classifier being evaluated has read, and tried every read attempted;
	// see Evaluate.
	reads, tried int
}

func NewEngine(res *derive.Resolver, reg *Registry) *Engine {
	e := &Engine{Res: res, Reg: reg, cache: map[string]*Result{}, inFly: map[string]bool{}}
	// Let expressions reach classifier memberships: {@io.write_latency.poor}.
	// This is what makes composite classifiers ("IO Saturation") declarable.
	res.ClassifierRef = e.ref
	res.OnRead = func(name string, present bool) {
		e.tried++
		if present && res.Grounded(name) {
			e.reads++
		}
	}
	return e
}

// ref resolves "<classifier>.<modifier>" to a degree, or a bare classifier
// name to its first group's scalar value.
func (e *Engine) ref(sel string) (derive.Val, error) {
	name, modifier := sel, ""
	if c, ok := e.Reg.Get(sel); ok {
		_ = c
	} else {
		for i := len(sel) - 1; i >= 0; i-- {
			if sel[i] != '.' {
				continue
			}
			if _, ok := e.Reg.Get(sel[:i]); ok {
				name, modifier = sel[:i], sel[i+1:]
				break
			}
		}
	}
	c, ok := e.Reg.Get(name)
	if !ok {
		return derive.Val{}, fmt.Errorf("unknown classifier %q", sel)
	}
	if e.inFly[name] {
		return derive.Val{}, fmt.Errorf("circular classifier reference at %q", name)
	}
	r := e.Evaluate(c)
	e.tried++
	if r.grounded {
		e.reads++
	}
	if !r.Applicable {
		// A classifier that does not apply contributes nothing rather than
		// poisoning the whole expression: a standalone server is not a Galera
		// cluster with a problem.
		return derive.Val{Num: 0}, nil
	}
	if r.Unknown {
		return derive.Val{Missing: true, Note: name + ": " + r.Reason}, nil
	}
	if modifier == "" {
		for _, g := range r.Groups {
			if g.Value != nil {
				return derive.Val{Num: *g.Value}, nil
			}
		}
		return derive.Val{Missing: true, Note: name + " has no scalar metric"}, nil
	}
	// A trailing "+" means "this band or any worse one".
	//
	// It exists because reading or negating a single band is almost always
	// wrong. fnot({@cpu.usage.high}) reads as "CPU is not high", but when
	// usage is *saturated* the high band is zero, so the negation is satisfied
	// and a composite asserts "no CPU saturation" at 95% CPU.
	//
	// In a bands group "at least this band" is the band's rising edge, held
	// at 1 beyond it -- computed from the definition at the group's value.
	// Summing the degrees from the band upwards gives the same answer only
	// when each band's falling edge mirrors the next band's rising edge, and
	// most packs do not: with deep falling 32->64 and very_deep rising 32->128,
	// the sum at a queue of 64 is 0.33, as if a deeper queue were less deep.
	// Other group types fall back to that sum.
	if strings.HasSuffix(modifier, "+") {
		base := strings.TrimSuffix(modifier, "+")
		if d, ok := atLeast(c, r, base); ok {
			return derive.Val{Num: d}, nil
		}
		d, ok := r.DegreeFrom(base)
		if !ok {
			return derive.Val{Missing: true, Note: fmt.Sprintf("%s has no modifier %q", name, base)}, nil
		}
		return derive.Val{Num: d}, nil
	}
	d, ok := r.Degree(modifier)
	if !ok {
		return derive.Val{Missing: true, Note: fmt.Sprintf("%s has no modifier %q", name, modifier)}, nil
	}
	return derive.Val{Num: d}, nil
}

// Evaluate runs one classifier, memoising the result.
func (e *Engine) Evaluate(c *Classifier) *Result {
	if r, ok := e.cache[c.Name]; ok {
		return r
	}
	e.inFly[c.Name] = true
	outerReads, outerTried := e.reads, e.tried
	e.reads, e.tried = 0, 0
	r := e.evaluate(c)
	// A classifier that reads nothing at all -- a constant -- is grounded
	// in its definition.
	r.grounded = e.reads > 0 || e.tried == 0
	e.reads, e.tried = outerReads, outerTried
	// A verdict needs data under it. A classifier that read nothing the
	// capture holds -- directly, or through the classifiers it composes --
	// has computed its answer from defaults and complements: "no CPU
	// saturation" from an error log that never measured the CPU. That is
	// not an answer, and composing it would spread it.
	if !r.grounded && r.Applicable && !r.Unknown {
		r.Unknown, r.Reason = true, "nothing it reads is in this capture"
	}
	delete(e.inFly, c.Name)
	e.cache[c.Name] = r
	return r
}

func (e *Engine) evaluate(c *Classifier) *Result {
	r := &Result{Name: c.Name, Title: c.Title, Pack: c.Pack, Tags: c.Tags,
		Unit: c.Unit, Applicable: true, Confidence: 1}

	// Gate first: "not applicable" and "unknown" are different answers.
	if c.AppliesWhen != "" {
		v, err := e.Res.Eval(c.AppliesWhen)
		switch {
		case err != nil:
			r.Unknown, r.Reason = true, "applies_when: "+err.Error()
			return r
		case v.Missing:
			r.Applicable, r.Reason = false, "applies_when could not be evaluated: "+v.Note
			return r
		default:
			f, ferr := v.ScalarOr(e.Res.Interval, "max")
			if ferr != nil || f == 0 {
				r.Applicable, r.Reason = false, "does not apply to this collection"
				return r
			}
		}
	}
	for _, sel := range c.Requires {
		vals, err := e.Res.Resolve(sel)
		if err != nil {
			r.Unknown, r.Reason = true, fmt.Sprintf("requires %s: %v", sel, err)
			return r
		}
		allMissing := true
		for _, v := range vals {
			if !v.Missing {
				allMissing = false
			}
		}
		if allMissing {
			r.Unknown, r.Reason = true, fmt.Sprintf("requires %s: %s", sel, vals[0].Note)
			return r
		}
	}

	// The metric, evaluated once and shared by every group as {m}.
	var metric derive.Val
	haveMetric := false
	if c.Metric != "" {
		v, err := e.Res.Eval(c.Metric)
		switch {
		case err != nil:
			r.Unknown, r.Reason = true, "metric: "+err.Error()
			return r
		case v.Missing:
			r.Unknown, r.Reason = true, "metric: "+v.Note
			return r
		}
		metric, haveMetric = v, true
		if v.IsSeries {
			r.Samples = len(v.Points)
			// Confidence follows how much of the incident we actually saw.
			switch {
			case r.Samples >= 20:
				r.Confidence = 1
			case r.Samples >= 8:
				r.Confidence = 0.8
			case r.Samples >= 3:
				r.Confidence = 0.6
			default:
				r.Confidence = 0.4
			}
		}
	}

	for i := range c.Groups {
		g := &c.Groups[i]
		gr := e.group(c, g, metric, haveMetric)
		r.Groups = append(r.Groups, gr)
	}
	// A classifier is unknown only when nothing at all could be decided.
	known := false
	for _, g := range r.Groups {
		if !g.Unknown {
			known = true
		}
	}
	if !known {
		r.Unknown = true
		if r.Reason == "" && len(r.Groups) > 0 {
			r.Reason = r.Groups[0].Reason
		}
	}
	return r
}

func (e *Engine) group(c *Classifier, g *Group, metric derive.Val, haveMetric bool) GroupResult {
	gr := GroupResult{Name: g.Name, Unit: c.Unit}
	switch g.kind() {
	case TypeBands:
		if !haveMetric {
			gr.Unknown, gr.Reason = true, "a bands group needs a metric"
			return gr
		}
		x, err := reduceVal(metric, g.Of, e.Res.Interval)
		if err != nil {
			gr.Unknown, gr.Reason = true, err.Error()
			return gr
		}
		gr.Value = &x
		gr.Unit = derive.AccessorUnit(c.Unit, accessorOr(g.Of))
		for _, m := range g.Modifiers {
			d, err := e.membership(&m, x, metric, c)
			if err != nil {
				gr.Unknown, gr.Reason = true, err.Error()
				return gr
			}
			gr.Modifiers = append(gr.Modifiers, Membership{Name: m.Name, Degree: d})
		}
	case TypeAlgo:
		e.algo(c, g, metric, haveMetric, &gr)
	case TypeMatch:
		e.match(g, &gr)
	case TypeRules, TypeFuzzy:
		var x float64
		vars := map[string]derive.Val{}
		if haveMetric {
			vars["m"] = metric
			if f, err := reduceVal(metric, g.Of, e.Res.Interval); err == nil {
				x = f
				gr.Value = &x
				vars["x"] = derive.Scalar(f)
			}
		}
		// Complements are held back: they are defined as the negation of
		// their siblings, so they can only be computed once the rest of the
		// group is known.
		var complements []int
		for i := range g.Modifiers {
			m := &g.Modifiers[i]
			if m.Complement {
				complements = append(complements, len(gr.Modifiers))
				gr.Modifiers = append(gr.Modifiers, Membership{Name: m.Name})
				continue
			}
			if m.When == "" {
				gr.Modifiers = append(gr.Modifiers, Membership{Name: m.Name})
				continue
			}
			v, err := e.Res.EvalWith(m.When, vars)
			if err != nil {
				gr.Unknown, gr.Reason = true, fmt.Sprintf("%s: %v", m.Name, err)
				return gr
			}
			if v.Missing {
				// One undecidable modifier does not sink the group; it is
				// simply not asserted, and the reason is kept as evidence.
				gr.Evidence = append(gr.Evidence, fmt.Sprintf("%s: %s", m.Name, v.Note))
				gr.Modifiers = append(gr.Modifiers, Membership{Name: m.Name})
				continue
			}
			f, ferr := v.ScalarOr(e.Res.Interval, "max")
			if ferr != nil {
				gr.Evidence = append(gr.Evidence, fmt.Sprintf("%s: %v", m.Name, ferr))
				gr.Modifiers = append(gr.Modifiers, Membership{Name: m.Name})
				continue
			}
			d := f
			if g.kind() == TypeRules {
				if f != 0 {
					d = 1
				} else {
					d = 0
				}
			}
			gr.Modifiers = append(gr.Modifiers, Membership{Name: m.Name, Degree: clamp01(d)})
		}
		if len(complements) > 0 {
			strongest := 0.0
			for i, mm := range gr.Modifiers {
				if slices.Contains(complements, i) {
					continue
				}
				strongest = math.Max(strongest, mm.Degree)
			}
			for _, i := range complements {
				gr.Modifiers[i].Degree = clamp01(1 - strongest)
			}
		}
	default:
		gr.Unknown, gr.Reason = true, "unknown group type "+string(g.kind())
	}
	setTop(&gr)
	return gr
}

// atLeast is the membership of "at least band base" in a bands group: the
// band's rising edge evaluated at the group's value, and 1 from there up. The
// lowest band ("down") holds everywhere. ok is false when base is not a band
// with a shape this can read, so the caller falls back to summing degrees.
func atLeast(c *Classifier, r *Result, base string) (float64, bool) {
	for gi := range c.Groups {
		g := &c.Groups[gi]
		if g.kind() != TypeBands || gi >= len(r.Groups) {
			continue
		}
		for _, m := range g.Modifiers {
			if !strings.EqualFold(m.Name, base) {
				continue
			}
			gr := r.Groups[gi]
			if gr.Unknown || gr.Value == nil {
				return 0, false
			}
			x := *gr.Value
			switch {
			case len(m.Down) == 2:
				return 1, true
			case len(m.Up) == 2:
				lo, hi := minMax(m.Up[0], m.Up[1])
				return derive.Ramp(x, lo, hi), true
			case len(m.Band) == 4:
				return derive.Ramp(x, m.Band[0], m.Band[1]), true
			case len(m.At) == 3:
				return derive.Ramp(x, m.At[0], m.At[1]), true
			case m.Eq != nil:
				if x >= *m.Eq {
					return 1, true
				}
				return 0, true
			}
			return 0, false
		}
	}
	return 0, false
}

// membership evaluates one bands modifier at x.
func (e *Engine) membership(m *Modifier, x float64, metric derive.Val, c *Classifier) (float64, error) {
	switch {
	case len(m.Up) == 2:
		lo, hi := minMax(m.Up[0], m.Up[1])
		return derive.Ramp(x, lo, hi), nil
	case len(m.Down) == 2:
		// "down: [a, b]" means 1 at or below the lower bound and 0 at or
		// above the upper one. The endpoints are sorted so that writing them
		// in either order means the same thing.
		lo, hi := minMax(m.Down[0], m.Down[1])
		return derive.Ramp(x, hi, lo), nil
	case len(m.Band) == 4:
		return derive.Trapezoid(x, m.Band[0], m.Band[1], m.Band[2], m.Band[3]), nil
	case len(m.At) == 3:
		return derive.Trapezoid(x, m.At[0], m.At[1], m.At[1], m.At[2]), nil
	case m.Eq != nil:
		if x == *m.Eq {
			return 1, nil
		}
		return 0, nil
	case m.When != "":
		v, err := e.Res.EvalWith(m.When, map[string]derive.Val{"m": metric, "x": derive.Scalar(x)})
		if err != nil {
			return 0, fmt.Errorf("%s: %w", m.Name, err)
		}
		if v.Missing {
			return 0, nil
		}
		f, ferr := v.ScalarOr(e.Res.Interval, "max")
		if ferr != nil {
			return 0, nil
		}
		return clamp01(f), nil
	}
	return 0, fmt.Errorf("modifier %q in %q declares no membership shape", m.Name, c.Name)
}

// match maps a string, enum or set feature onto modifiers.
func (e *Engine) match(g *Group, gr *GroupResult) {
	vals, err := e.Res.Resolve(g.From)
	if err != nil {
		gr.Unknown, gr.Reason = true, err.Error()
		return
	}
	var observed []string
	for _, v := range vals {
		if v.Missing {
			continue
		}
		switch v.Type {
		case feature.TypeEnum:
			if v.Enum != nil && v.Enum.Multi {
				observed = append(observed, v.Set...)
			} else {
				observed = append(observed, v.Str)
			}
		case feature.TypeString:
			observed = append(observed, v.Str)
		case feature.TypeBool:
			observed = append(observed, fmt.Sprint(v.Bool))
		case feature.TypeNumeric:
			observed = append(observed, (&feature.Value{Type: feature.TypeNumeric, Num: v.Num}).String())
		}
	}
	if len(observed) == 0 {
		gr.Unknown, gr.Reason = true, g.From+": no value"
		return
	}
	gr.Evidence = append(gr.Evidence, g.From+" = "+strings.Join(observed, ", "))
	for _, m := range g.Modifiers {
		hit := 0
		for _, pat := range m.Match {
			for _, o := range observed {
				if reMatch(pat, o) {
					hit++
					break
				}
			}
		}
		d := 0.0
		if hit > 0 {
			d = 1
		}
		gr.Modifiers = append(gr.Modifiers, Membership{Name: m.Name, Degree: d})
	}
}

// setTop records the strongest modifier, which is what a human reads.
func setTop(gr *GroupResult) {
	best := -1.0
	for _, m := range gr.Modifiers {
		if m.Degree > best {
			best, gr.Top, gr.TopDegree = m.Degree, m.Name, m.Degree
		}
	}
	if best <= 0 {
		gr.Top, gr.TopDegree = "", 0
	}
}

func accessorOr(of string) string {
	if of == "" {
		return "avg"
	}
	return of
}

// reduceVal turns the metric into the scalar a group classifies on.
func reduceVal(v derive.Val, of string, interval float64) (float64, error) {
	if !v.IsSeries {
		return v.Num, nil
	}
	acc := accessorOr(of)
	if acc == "diff" || acc == "per_s" {
		d := derive.Diff(v.Points, interval)
		if len(d) == 0 {
			return 0, fmt.Errorf("series too short to differentiate")
		}
		return derive.Apply(d, "avg", interval)
	}
	return derive.Apply(v.Points, acc, interval)
}

// reMatch is the regex helper for match groups, with its own small cache.
var reCache sync.Map

func reMatch(pat, s string) bool {
	if v, ok := reCache.Load(pat); ok {
		re, _ := v.(*regexp.Regexp)
		return re != nil && re.MatchString(s)
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		reCache.Store(pat, (*regexp.Regexp)(nil))
		return false
	}
	reCache.Store(pat, re)
	return re.MatchString(s)
}

func minMax(a, b float64) (float64, float64) {
	if a <= b {
		return a, b
	}
	return b, a
}

func clamp01(f float64) float64 {
	if math.IsNaN(f) {
		return 0
	}
	return math.Min(1, math.Max(0, f))
}

// EvaluateAll runs every classifier, in declaration order.
func (e *Engine) EvaluateAll() []*Result {
	out := make([]*Result, 0, e.Reg.Len())
	for _, c := range e.Reg.All() {
		out = append(out, e.Evaluate(c))
	}
	return out
}

// Vector flattens the results into the feature vector stage #3 consumes:
// one entry per classifier.modifier, with its degree. Modifiers of
// inapplicable or unknown classifiers are omitted rather than zeroed, so a
// cluster cannot be matched on evidence that was never collected.
func (e *Engine) Vector(results []*Result) map[string]float64 {
	out := map[string]float64{}
	for _, r := range results {
		if !r.Applicable || r.Unknown {
			continue
		}
		for _, g := range r.Groups {
			if g.Unknown {
				continue
			}
			for _, m := range g.Modifiers {
				out[r.Name+"."+m.Name] = m.Degree
			}
		}
	}
	return out
}

// SortResults orders results by pack then name, for stable output.
func SortResults(rs []*Result) {
	sort.SliceStable(rs, func(i, j int) bool {
		if rs[i].Pack != rs[j].Pack {
			return rs[i].Pack < rs[j].Pack
		}
		return rs[i].Name < rs[j].Name
	})
}
