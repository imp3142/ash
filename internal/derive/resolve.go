package derive

import (
	"fmt"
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
