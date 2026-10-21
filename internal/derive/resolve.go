package derive

import (
	"fmt"
	"regexp"
	"strings"

	"ash/internal/extract"
	"ash/internal/feature"
)

// Resolver resolves a selector -- a feature name, optionally with an instance
// and a reducer suffix -- against a collection.
//
//	mysql.status.Threads_running            the declared time-series
//	mysql.status.Threads_running.max        its maximum          (dynamic)
//	mysql.status.Threads_running.p95        its 95th percentile  (dynamic)
//	os.disk.util_pct{nvme0n1}.avg           one instance, reduced
//	os.disk.util_pct.max                    every instance, each reduced
type Resolver struct {
	E        *extract.Engine
	Interval float64
	// ClassifierRef resolves an "@..." reference inside an expression to a
	// classifier membership degree. The classify package installs it; the
	// expression language itself does not need to know classifiers exist.
	ClassifierRef func(ref string) (Val, error)
	// OnRead, when set, is told of every feature read and whether it had a
	// value. The classify package uses it to tell a verdict that rests on
	// data from one computed from defaults alone.
	OnRead func(name string, present bool)

	grounded map[string]bool
	// rebuilt caches each counter's values with resets taken out.
	rebuilt map[string][]*feature.Value
}

// monotone returns a counter's values rebuilt across resets (see Monotone),
// so a FLUSH STATUS or a restart inside the capture does not read as a huge
// negative rate. The rebuilt values are cached per feature.
func (r *Resolver) monotone(name string, vals []*feature.Value) []*feature.Value {
	if out, ok := r.rebuilt[name]; ok {
		return out
	}
	if r.rebuilt == nil {
		r.rebuilt = map[string][]*feature.Value{}
	}
	out := make([]*feature.Value, len(vals))
	for i, v := range vals {
		if v.Missing || len(v.Points) < 2 {
			out[i] = v
			continue
		}
		pts, n := Monotone(v.Points)
		if n == 0 {
			out[i] = v
			continue
		}
		cp := *v
		cp.Points = pts
		cp.Note = strings.TrimSpace(cp.Note + fmt.Sprintf(" (counter rebuilt across %d reset(s))", n))
		out[i] = &cp
	}
	r.rebuilt[name] = out
	return out
}

// resets counts how often a counter restarted inside the capture.
func (r *Resolver) resets(vals []*feature.Value, inst string) []*feature.Value {
	var out []*feature.Value
	for _, v := range vals {
		if inst != "" && v.Instance != inst {
			continue
		}
		o := &feature.Value{Name: v.Name, Instance: v.Instance, Type: feature.TypeNumeric, Unit: "resets", Source: v.Source}
		if v.Missing {
			o.Missing, o.Note = true, v.Note
		} else {
			_, n := Monotone(v.Points)
			o.Num = float64(n)
		}
		out = append(out, o)
	}
	return out
}

// featureRefRe finds the features an expression reads: {name},
// {name{instance}}, {name.accessor}; not classifier references ({@...}).
var featureRefRe = regexp.MustCompile(`\{([a-zA-Z][^{}@]*(?:\{[^{}]*\}[^{}]*)?)\}`)

// Grounded reports whether a feature's value rests on something the capture
// actually holds. An extracted feature is grounded when it has a value; a
// derived one when any feature its expression reads is grounded. A derived
// feature can have a value with nothing under it -- default({x}, 0) -- and
// that value says nothing about the capture.
func (r *Resolver) Grounded(name string) bool {
	if g, ok := r.grounded[name]; ok {
		return g
	}
	if r.grounded == nil {
		r.grounded = map[string]bool{}
	}
	r.grounded[name] = false // a cycle is not grounded through itself
	rule, ok := r.E.Reg.Get(name)
	if !ok {
		return false
	}
	g := false
	if rule.Source.Kind != "expr" {
		for _, v := range r.E.Values(rule) {
			g = g || !v.Missing
		}
	} else {
		for _, m := range featureRefRe.FindAllStringSubmatch(rule.Source.Expr, -1) {
			if n, _, _, ok := r.Split(m[1]); ok && r.Grounded(n) {
				g = true
				break
			}
		}
		// An expression with a non-expr alternative is grounded by it.
		for i := 0; !g && i < len(rule.Sources); i++ {
			if rule.Sources[i].Kind != "expr" {
				for _, v := range r.E.Values(rule) {
					g = g || (!v.Missing && v.Source != "expr")
				}
			}
		}
	}
	r.grounded[name] = g
	return g
}

func NewResolver(e *extract.Engine) *Resolver {
	return &Resolver{E: e, Interval: e.C.Interval()}
}

// Split breaks a selector into feature name, instance and accessor. The
// registry decides where the name ends, so feature names may contain dots.
func (r *Resolver) Split(sel string) (name, instance, accessor string, ok bool) {
	base := sel
	if i := strings.Index(sel, "{"); i >= 0 {
		if j := strings.Index(sel[i:], "}"); j >= 0 {
			instance = sel[i+1 : i+j]
			base = sel[:i] + sel[i+j+1:]
		}
	}
	base = strings.TrimSuffix(base, ".")
	cand := base
	for {
		if _, found := r.E.Reg.Get(cand); found {
			return cand, instance, strings.TrimPrefix(strings.TrimPrefix(base, cand), "."), true
		}
		i := strings.LastIndex(cand, ".")
		if i < 0 {
			return base, instance, "", false
		}
		cand = cand[:i]
	}
}

// Resolve returns the values a selector names. An instanced feature with no
// instance filter yields one value per instance.
func (r *Resolver) Resolve(sel string) ([]*feature.Value, error) {
	name, inst, acc, ok := r.Split(sel)
	if !ok {
		return nil, fmt.Errorf("unknown feature %q", sel)
	}
	if acc != "" && !IsAccessor(acc) {
		return nil, fmt.Errorf("unknown accessor %q on %q", acc, name)
	}
	rule, _ := r.E.Reg.Get(name)
	vals := r.E.Values(rule)
	if rule.Counter {
		if acc == "resets" {
			return r.resets(vals, inst), nil
		}
		vals = r.monotone(name, vals)
	}
	if r.OnRead != nil {
		present := false
		for _, v := range vals {
			present = present || !v.Missing
		}
		r.OnRead(name, present)
	}
	var out []*feature.Value
	for _, v := range vals {
		if inst != "" && v.Instance != inst {
			continue
		}
		if acc == "" {
			out = append(out, v)
			continue
		}
		d, err := r.reduce(v, acc)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	if len(out) == 0 {
		if inst != "" {
			return nil, fmt.Errorf("%s has no instance %q", name, inst)
		}
		return nil, fmt.Errorf("%s produced no values", name)
	}
	return out, nil
}

// reduce applies an accessor to one value.
func (r *Resolver) reduce(v *feature.Value, acc string) (*feature.Value, error) {
	out := &feature.Value{
		Name:     v.Name + "." + acc,
		Instance: v.Instance,
		Unit:     AccessorUnit(v.Unit, acc),
		Source:   v.Source,
		Type:     feature.TypeNumeric,
	}
	if v.Missing {
		out.Missing, out.Note = true, v.Note
		return out, nil
	}
	pts := v.Points
	if v.Type != feature.TypeSeries {
		switch v.Type {
		case feature.TypeNumeric:
			pts = []feature.Point{{I: 0, V: v.Num}}
		case feature.TypeBool:
			b := 0.0
			if v.Bool {
				b = 1
			}
			pts = []feature.Point{{I: 0, V: b}}
		default:
			return nil, fmt.Errorf("%s: accessor %q needs a numeric or time-series feature, got %s", v.Name, acc, v.Type)
		}
	}
	if acc == "diff" || acc == "per_s" {
		out.Type = feature.TypeSeries
		out.Unit = AccessorUnit(v.Unit, "rate")
		out.Points = Diff(pts, r.Interval)
		if len(out.Points) == 0 {
			out.Missing, out.Note = true, "series too short to differentiate"
		}
		return out, nil
	}
	f, err := Apply(pts, acc, r.Interval)
	if err != nil {
		out.Missing, out.Note = true, err.Error()
		return out, nil
	}
	out.Num = f
	return out, nil
}

// Pool merges every instance of a feature into one point pool, which is what
// an expression means when it names an instanced feature without an instance
// (e.g. max(os.disk.util_pct) across all devices).
func Pool(vals []*feature.Value) []feature.Point {
	var out []feature.Point
	for _, v := range vals {
		if v.Missing {
			continue
		}
		switch v.Type {
		case feature.TypeSeries:
			out = append(out, v.Points...)
		case feature.TypeNumeric:
			out = append(out, feature.Point{I: len(out), V: v.Num})
		case feature.TypeBool:
			b := 0.0
			if v.Bool {
				b = 1
			}
			out = append(out, feature.Point{I: len(out), V: b})
		}
	}
	return out
}

// Present prepares the values a selector names for a reader -- a person or a
// model. A cumulative counter named without an accessor is shown as its
// per-second rate: its raw value only says how much has happened since the
// server started, and a graph of it climbs forever. The rate is reset-aware
// (see Monotone). Anything else, and a counter read through an explicit
// accessor (.delta, .first, .rate), is shown as it is.
func (r *Resolver) Present(sel string, vals []*feature.Value) []*feature.Value {
	name, _, acc, ok := r.Split(sel)
	if !ok || acc != "" {
		return vals
	}
	rule, found := r.E.Reg.Get(name)
	if !found || !rule.Counter {
		return vals
	}
	out := make([]*feature.Value, len(vals))
	for i, v := range vals {
		out[i] = AsRate(v, r.Interval)
	}
	return out
}

// AsRate turns a counter's value into its per-second rate series.
func AsRate(v *feature.Value, interval float64) *feature.Value {
	if v.Missing || v.Type != feature.TypeSeries || len(v.Points) < 2 {
		return v
	}
	pts, _ := Monotone(v.Points)
	cp := *v
	cp.Points = Diff(pts, interval)
	cp.Unit = AccessorUnit(v.Unit, "rate")
	cp.Shown = "rate"
	return &cp
}
