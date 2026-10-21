package classify

import (
	"regexp"
	"sort"
	"strconv"
	"strings"

	"ash/internal/derive"
	"ash/internal/extract"
	"ash/internal/feature"
	"ash/internal/sessions"
)

// Evidence is what a classifier's verdict rests on, in a form a person can
// check against the data: the series it judged, the value each group reduced
// it to, and -- the part a verdict alone cannot say -- when the condition held.
//
// The windows are computed by applying each band's own membership function to
// every sample, so "io.write_latency is poor" comes with the stretches of the
// capture in which the latency was in the poor band, at full resolution. The
// series itself is thinned for storage and display (see MaxEvidencePoints);
// the windows are not.
type Evidence struct {
	Classifier string          `json:"classifier"`
	Title      string          `json:"title,omitempty"`
	Unit       string          `json:"unit,omitempty"`
	Metric     string          `json:"metric,omitempty"`
	Applicable bool            `json:"applicable"`
	Unknown    bool            `json:"unknown,omitempty"`
	Reason     string          `json:"reason,omitempty"`
	Samples    int             `json:"samples,omitempty"`
	Series     []EvidencePoint `json:"series,omitempty"`
	Groups     []GroupEvidence `json:"groups,omitempty"`
	// Culprits are the sessions behind the session-model features the
	// classifier reads: the thread, account and statement a verdict is
	// about, so an explanation can say exactly which one.
	Culprits []extract.MatchedLine `json:"culprits,omitempty"`
}

// EvidencePoint is one sample: a time in milliseconds when the series has
// timestamps, and always its position.
type EvidencePoint struct {
	T int64   `json:"t,omitempty"`
	I int     `json:"i"`
	V float64 `json:"v"`
}

// GroupEvidence is one axis of a classifier, with what decided it.
type GroupEvidence struct {
	Name  string   `json:"name"`
	Type  string   `json:"type"`
	Algo  string   `json:"algo,omitempty"`
	Of    string   `json:"of,omitempty"` // how the series was reduced to Value
	Value *float64 `json:"value,omitempty"`
	Unit  string   `json:"unit,omitempty"`
	// Modifiers carry each verdict's degree, its definition and the windows
	// in which it held.
	Modifiers []ModifierEvidence `json:"modifiers"`
	// Lines are reference levels to draw: band edges, a duty-cycle
	// threshold, the reduced value itself.
	Lines []EvidenceLine `json:"lines,omitempty"`
	// Marks are single decisive samples: the peak a max read, the point
	// where a step happened.
	Marks []EvidenceMark `json:"marks,omitempty"`
	// Refs are the classifiers a rules or fuzzy group reads: its evidence is
	// theirs. Inputs are the features it reads directly, with their values.
	Refs       []string           `json:"refs,omitempty"`
	Inputs     []EvidenceInput    `json:"inputs,omitempty"`
	Statistics map[string]float64 `json:"statistics,omitempty"`
	Notes      []string           `json:"notes,omitempty"`
}

// ModifierEvidence is one verdict of a group.
type ModifierEvidence struct {
	Name       string           `json:"name"`
	Degree     float64          `json:"degree"`
	Definition string           `json:"definition,omitempty"`
	Windows    []EvidenceWindow `json:"windows,omitempty"`
	// Held is the share of samples in which the verdict held.
	Held float64 `json:"held,omitempty"`
}

// EvidenceWindow is a stretch of consecutive samples in which a verdict held.
type EvidenceWindow struct {
	From EvidencePoint `json:"from"`
	To   EvidencePoint `json:"to"`
	// Peak is the most extreme value inside the window, in the direction the
	// band points (highest for an "up" band, lowest for a "down" one).
	Peak EvidencePoint `json:"peak"`
}

// EvidenceInput is one feature an expression read, and its value.
type EvidenceInput struct {
	Ref   string  `json:"ref"`
	Value float64 `json:"value"`
	// Feature, Instance and Accessor are Ref taken apart, and Unit is the
	// value's unit after the accessor, so the value can be shown readably.
	Feature  string `json:"feature,omitempty"`
	Instance string `json:"instance,omitempty"`
	Accessor string `json:"accessor,omitempty"`
	Unit     string `json:"unit,omitempty"`
	// Lines quotes what a feature read from a log matched, when it matched
	// anything, and Matches counts them all.
	Lines   []extract.MatchedLine `json:"lines,omitempty"`
	Matches int                   `json:"matches,omitempty"`
}

// EvidenceLine is a horizontal reference.
type EvidenceLine struct {
	V     float64 `json:"v"`
	Label string  `json:"label"`
}

// EvidenceMark is one decisive sample.
type EvidenceMark struct {
	At    EvidencePoint `json:"at"`
	Label string        `json:"label"`
}

// MaxEvidencePoints bounds the series kept with a piece of evidence. Longer
// series are thinned to the minimum and maximum of each of MaxEvidencePoints/2
// buckets, so a spike survives thinning; windows are computed before it.
const MaxEvidencePoints = 600

// holdsAt is the degree from which a sample counts as being in a band.
const holdsAt = 0.5

var classifierRefRe = regexp.MustCompile(`\{@([a-zA-Z0-9_.]+?)(?:\.[a-z0-9_]+\+?)?\}`)

// Explain builds the evidence behind one classifier's verdict.
func (e *Engine) Explain(c *Classifier) *Evidence {
	r := e.Evaluate(c)
	ev := &Evidence{Classifier: c.Name, Title: c.Title, Unit: c.Unit, Metric: c.Metric,
		Applicable: r.Applicable, Unknown: r.Unknown, Reason: r.Reason, Samples: r.Samples}
	var pts []feature.Point
	if c.Metric != "" && r.Applicable && !r.Unknown {
		if v, err := e.Res.Eval(c.Metric); err == nil && !v.Missing && v.IsSeries {
			pts = v.Points
		}
	}
	ev.Series = thin(toEvidence(pts))

	for gi := range c.Groups {
		if gi >= len(r.Groups) {
			break
		}
		g, gr := &c.Groups[gi], r.Groups[gi]
		ge := GroupEvidence{Name: g.Name, Type: string(g.kind()), Algo: g.Algo, Of: g.Of,
			Value: gr.Value, Unit: gr.Unit, Statistics: gr.Statistics, Notes: gr.Evidence}
		if gr.Unknown {
			ge.Notes = append(ge.Notes, gr.Reason)
		}
		degree := map[string]float64{}
		for _, m := range gr.Modifiers {
			degree[m.Name] = m.Degree
		}
		for mi := range g.Modifiers {
			m := &g.Modifiers[mi]
			me := ModifierEvidence{Name: m.Name, Degree: degree[m.Name], Definition: definition(m)}
			if g.kind() == TypeBands && len(pts) > 1 && !gr.Unknown {
				me.Windows, me.Held = e.bandWindows(c, m, pts)
			}
			ge.Modifiers = append(ge.Modifiers, me)
		}
		switch g.kind() {
		case TypeBands:
			ge.Lines = bandLines(g)
			if gr.Value != nil && len(pts) > 1 {
				ge.Lines = append(ge.Lines, EvidenceLine{V: *gr.Value, Label: reduction(g.Of)})
				if mk, ok := extremeMark(pts, g.Of); ok {
					ge.Marks = append(ge.Marks, mk)
				}
			}
		case TypeAlgo:
			e.algoEvidence(g, &ge, pts)
		case TypeRules, TypeFuzzy:
			ge.Refs = refsOf(g)
			ge.Inputs = e.inputsOf(g)
		}
		ev.Groups = append(ev.Groups, ge)
	}
	if r.Applicable && !r.Unknown {
		ev.Culprits = e.culprits(c)
	}
	return ev
}

// maxCulprits bounds the sessions one verdict names.
const maxCulprits = 3

// culprits gathers the sessions behind every session-model feature the
// classifier's metric and expressions read, once each.
func (e *Engine) culprits(c *Classifier) []extract.MatchedLine {
	if e.Res.E == nil {
		return nil
	}
	exprs := []string{c.Metric}
	for _, g := range c.Groups {
		for _, m := range g.Modifiers {
			exprs = append(exprs, m.When)
		}
	}
	var out []extract.MatchedLine
	seen := map[string]bool{}
	for _, x := range exprs {
		for _, mm := range featureRefRe.FindAllStringSubmatch(x, -1) {
			name, _, _, ok := e.Res.Split(mm[1])
			if !ok || seen[name] {
				continue
			}
			seen[name] = true
			for _, l := range e.Res.E.Culprits(name, maxCulprits) {
				dup := false
				for _, o := range out {
					dup = dup || sessions.SessionOf(o.Text) == sessions.SessionOf(l.Text)
				}
				if !dup && len(out) < maxCulprits {
					out = append(out, l)
				}
			}
		}
	}
	return out
}

// bandWindows finds the stretches in which a band modifier held, by applying
// its membership to each sample.
func (e *Engine) bandWindows(c *Classifier, m *Modifier, pts []feature.Point) ([]EvidenceWindow, float64) {
	var out []EvidenceWindow
	var cur *EvidenceWindow
	held := 0
	series := derive.Series(pts)
	up := len(m.Down) == 0 // a "down" band is about low values; everything else about high ones
	for i, p := range pts {
		d, err := e.membership(m, p.V, series, c)
		if err != nil || d < holdsAt {
			cur = nil
			continue
		}
		held++
		ep := evPoint(p, i)
		if cur == nil {
			out = append(out, EvidenceWindow{From: ep, To: ep, Peak: ep})
			cur = &out[len(out)-1]
			continue
		}
		cur.To = ep
		if (up && p.V > cur.Peak.V) || (!up && p.V < cur.Peak.V) {
			cur.Peak = ep
		}
	}
	return out, float64(held) / float64(len(pts))
}

func (e *Engine) algoEvidence(g *Group, ge *GroupEvidence, pts []feature.Point) {
	st := ge.Statistics
	switch g.Algo {
	case "duty_cycle":
		th := 0.0
		if g.Threshold != nil {
			th = *g.Threshold
		}
		ge.Lines = append(ge.Lines, EvidenceLine{V: th, Label: "threshold"})
		// Every presence modifier is about the same samples: those above the
		// threshold. They are recorded on the strongest one.
		var wins []EvidenceWindow
		var cur *EvidenceWindow
		held := 0
		for i, p := range pts {
			if p.V <= th {
				cur = nil
				continue
			}
			held++
			ep := evPoint(p, i)
			if cur == nil {
				wins = append(wins, EvidenceWindow{From: ep, To: ep, Peak: ep})
				cur = &wins[len(wins)-1]
				continue
			}
			cur.To = ep
			if p.V > cur.Peak.V {
				cur.Peak = ep
			}
		}
		best := -1
		for i, m := range ge.Modifiers {
			if best < 0 || m.Degree > ge.Modifiers[best].Degree {
				best = i
			}
		}
		if best >= 0 && len(pts) > 0 {
			ge.Modifiers[best].Windows = wins
			ge.Modifiers[best].Held = float64(held) / float64(len(pts))
		}
	case "shape", "dynamics", "changepoint", "trend":
		if st == nil || len(pts) < 2 {
			return
		}
		// Every shape run finds a best split; it is only a finding when the
		// group concluded there was a step.
		stepped := false
		for _, m := range ge.Modifiers {
			if (m.Name == "step" || m.Name == "shifted") && m.Degree >= holdsAt {
				stepped = true
			}
		}
		if at, ok := st["split_at"]; ok && stepped && int(at) > 0 && int(at) < len(pts) {
			ge.Marks = append(ge.Marks, EvidenceMark{At: evPoint(pts[int(at)], int(at)), Label: "level changes here"})
		}
		if med, ok := st["median"]; ok {
			ge.Lines = append(ge.Lines, EvidenceLine{V: med, Label: "median"})
		}
		if mk, ok := extremeMark(pts, "max"); ok {
			ge.Marks = append(ge.Marks, mk)
		}
	}
}

// definition says in a few words when a modifier holds.
func definition(m *Modifier) string {
	switch {
	case len(m.Up) == 2:
		return "rises " + num(m.Up[0]) + " → " + num(m.Up[1])
	case len(m.Down) == 2:
		return "falls " + num(m.Down[0]) + " → " + num(m.Down[1])
	case len(m.Band) == 4:
		return num(m.Band[0]) + "→" + num(m.Band[1]) + " … " + num(m.Band[2]) + "→" + num(m.Band[3])
	case len(m.At) == 3:
		return "peaks at " + num(m.At[1])
	case m.Eq != nil:
		return "equals " + num(*m.Eq)
	case m.Complement:
		return "none of the others"
	case len(m.Match) > 0:
		return "matches " + strings.Join(m.Match, " | ")
	case m.When != "":
		return m.When
	}
	return ""
}

// bandLines are the edges at which a group's bands become fully true.
func bandLines(g *Group) []EvidenceLine {
	var out []EvidenceLine
	for i := range g.Modifiers {
		m := &g.Modifiers[i]
		switch {
		case len(m.Up) == 2:
			out = append(out, EvidenceLine{V: m.Up[1], Label: m.Name})
		case len(m.Band) == 4:
			out = append(out, EvidenceLine{V: m.Band[1], Label: m.Name})
		}
	}
	return out
}

func reduction(of string) string {
	if of == "" {
		return "avg"
	}
	return of
}

// extremeMark is the sample a max or min reduction read.
func extremeMark(pts []feature.Point, of string) (EvidenceMark, bool) {
	if len(pts) == 0 {
		return EvidenceMark{}, false
	}
	switch of {
	case "max", "min":
	default:
		return EvidenceMark{}, false
	}
	best := 0
	for i, p := range pts {
		if (of == "max" && p.V > pts[best].V) || (of == "min" && p.V < pts[best].V) {
			best = i
		}
	}
	return EvidenceMark{At: evPoint(pts[best], best), Label: of}, true
}

var featureRefRe = regexp.MustCompile(`\{([a-z][a-zA-Z0-9_.\-]*(?:\{[^{}]*\})?[a-zA-Z0-9_.]*)\}`)

// inputsOf evaluates the features a rules or fuzzy group's expressions read,
// so the explanation shows the numbers the verdict was computed from.
func (e *Engine) inputsOf(g *Group) []EvidenceInput {
	seen := map[string]bool{}
	var out []EvidenceInput
	for _, m := range g.Modifiers {
		for _, mm := range featureRefRe.FindAllStringSubmatch(m.When, -1) {
			ref := mm[1]
			if seen[ref] || ref == "m" || ref == "x" {
				continue
			}
			seen[ref] = true
			// A counter read bare is quoted as its rate: its raw value only
			// says how much since the server started.
			shown := ref
			if name, _, acc, ok := e.Res.Split(ref); ok && acc == "" {
				if r, found := e.Res.E.Reg.Get(name); found && r.Counter {
					shown = ref + ".rate"
				}
			}
			v, err := e.Res.Eval("{" + shown + "}")
			if err != nil || v.Missing {
				continue
			}
			f, err := v.ScalarOr(e.Res.Interval, "avg")
			if err != nil {
				continue
			}
			in := EvidenceInput{Ref: shown, Value: f}
			if name, inst, acc, ok := e.Res.Split(shown); ok {
				in.Feature, in.Instance, in.Accessor = name, inst, acc
				if r, found := e.Res.E.Reg.Get(name); found {
					in.Unit = derive.AccessorUnit(r.Unit, acc)
				}
			}
			if f != 0 && e.Res.E != nil {
				name, _, _, _ := e.Res.Split(ref)
				in.Lines, in.Matches = e.Res.E.Matches(name, 3)
			}
			out = append(out, in)
		}
	}
	return out
}

func refsOf(g *Group) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range g.Modifiers {
		for _, mm := range classifierRefRe.FindAllStringSubmatch(m.When, -1) {
			if !seen[mm[1]] {
				seen[mm[1]] = true
				out = append(out, mm[1])
			}
		}
	}
	sort.Strings(out)
	return out
}

func evPoint(p feature.Point, i int) EvidencePoint {
	ep := EvidencePoint{I: i, V: p.V}
	if !p.T.IsZero() {
		ep.T = p.T.UnixMilli()
	}
	return ep
}

func toEvidence(pts []feature.Point) []EvidencePoint {
	out := make([]EvidencePoint, len(pts))
	for i, p := range pts {
		out[i] = evPoint(p, i)
	}
	return out
}

// thin keeps a series within MaxEvidencePoints by keeping the lowest and the
// highest sample of each bucket, in time order, so spikes survive.
func thin(pts []EvidencePoint) []EvidencePoint {
	if len(pts) <= MaxEvidencePoints {
		return pts
	}
	buckets := MaxEvidencePoints / 2
	size := float64(len(pts)) / float64(buckets)
	out := make([]EvidencePoint, 0, MaxEvidencePoints)
	for b := 0; b < buckets; b++ {
		lo, hi := int(float64(b)*size), int(float64(b+1)*size)
		if hi > len(pts) {
			hi = len(pts)
		}
		if lo >= hi {
			continue
		}
		mn, mx := lo, lo
		for i := lo; i < hi; i++ {
			if pts[i].V < pts[mn].V {
				mn = i
			}
			if pts[i].V > pts[mx].V {
				mx = i
			}
		}
		if mn == mx {
			out = append(out, pts[mn])
			continue
		}
		if mn > mx {
			mn, mx = mx, mn
		}
		out = append(out, pts[mn], pts[mx])
	}
	return out
}

func num(f float64) string { return strconv.FormatFloat(f, 'g', 6, 64) }
