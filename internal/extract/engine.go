package extract

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"ash/internal/feature"
	"ash/internal/lockdump"
	"ash/internal/parse"
	"ash/internal/queries"
	"ash/internal/sessions"
)

// Engine extracts features from one collection.
type Engine struct {
	C   *Collection
	Reg *feature.Registry

	res   map[string][]*feature.Value // memoised, keyed by feature name
	inFly map[string]bool             // expr cycle guard
	reCa  map[string]*regexp.Regexp

	sess  *sessions.Model           // built on first use; see Sessions
	dumps map[string]*lockdump.Dump // per file glob; see lockDump
	qcat  *queries.Catalog          // built on first use; see Queries
	qms   map[string]queries.Measure

	// ExprEval is installed by the derive package to keep the expression
	// language out of the extraction core.
	ExprEval func(e *Engine, r *feature.Rule) (*feature.Value, error)
}

func NewEngine(c *Collection, reg *feature.Registry) *Engine {
	return &Engine{C: c, Reg: reg, res: map[string][]*feature.Value{}, inFly: map[string]bool{}, reCa: map[string]*regexp.Regexp{}}
}

func (e *Engine) re(pat string) *regexp.Regexp {
	if pat == "" {
		return nil
	}
	if r, ok := e.reCa[pat]; ok {
		return r
	}
	r, err := regexp.Compile(pat)
	if err != nil {
		r = regexp.MustCompile(regexp.QuoteMeta("\x00never\x00"))
	}
	e.reCa[pat] = r
	return r
}

// Values extracts a rule, memoising the result. One rule yields several values
// when it is instanced (row_key "*"): one per device, mount point, CPU, ...
func (e *Engine) Values(r *feature.Rule) []*feature.Value {
	if v, ok := e.res[r.Name]; ok {
		return v
	}
	if e.inFly[r.Name] {
		return []*feature.Value{missing(r, "", "circular expr reference")}
	}
	e.inFly[r.Name] = true
	out := e.extract(r, &r.Source)
	for i := 0; i < len(r.Sources) && allMissing(out); i++ {
		alt := e.extract(r, &r.Sources[i])
		if !allMissing(alt) {
			out = alt
			break
		}
		// Keep the primary's reason unless the alternative is the only
		// kind of source this capture could have answered.
		if e.C.pmm != nil {
			out = alt
		}
	}
	delete(e.inFly, r.Name)
	e.res[r.Name] = out
	return out
}

// ValuesByName extracts by feature name.
func (e *Engine) ValuesByName(name string) ([]*feature.Value, bool) {
	r, ok := e.Reg.Get(name)
	if !ok {
		return nil, false
	}
	return e.Values(r), true
}

func allMissing(vs []*feature.Value) bool {
	for _, v := range vs {
		if !v.Missing {
			return false
		}
	}
	return true
}

func missing(r *feature.Rule, note, why string) *feature.Value {
	v := &feature.Value{Name: r.Name, Type: r.Type, Unit: r.Unit, Enum: r.Enum, Missing: true, Note: why, Source: note}
	return v
}

// raw is what an extractor collects before it is typed.
type raw struct {
	instance string
	tokens   []string
	points   []feature.Point
	source   string
}

type rawSet struct {
	order []string
	byKey map[string]*raw
}

func newRawSet() *rawSet { return &rawSet{byKey: map[string]*raw{}} }

func (rs *rawSet) get(instance string) *raw {
	if r, ok := rs.byKey[instance]; ok {
		return r
	}
	r := &raw{instance: instance}
	rs.byKey[instance] = r
	rs.order = append(rs.order, instance)
	return r
}

func (rs *rawSet) all() []*raw {
	keys := append([]string(nil), rs.order...)
	sort.Strings(keys)
	out := make([]*raw, 0, len(keys))
	for _, k := range keys {
		out = append(out, rs.byKey[k])
	}
	return out
}

func (e *Engine) extract(r *feature.Rule, s *feature.Source) []*feature.Value {
	// An alternative source runs as the rule with that source in place, so
	// every extractor reads it the way it reads a primary.
	if s != &r.Source {
		alt := *r
		alt.Source, alt.Sources = *s, nil
		return e.extract(&alt, &alt.Source)
	}
	if s.Kind == "vm" {
		return e.vm(r, s)
	}
	if s.Kind == "queries" {
		return []*feature.Value{e.queriesValue(r, s)}
	}
	if e.C.pmm != nil && s.Kind != "expr" {
		return []*feature.Value{missing(r, "", "a PMM capture has no "+s.Kind+" source")}
	}
	if s.Kind == "sessions" {
		return []*feature.Value{e.sessionsValue(r, s)}
	}
	if s.Kind == "slowlog" {
		return []*feature.Value{e.slowLogValue(r, s)}
	}
	if s.Kind == "lockdump" && e.C.pmm == nil {
		return []*feature.Value{e.lockDumpValue(r, s)}
	}
	if s.Kind == "expr" {
		if e.ExprEval == nil {
			return []*feature.Value{missing(r, "", "no expression evaluator installed")}
		}
		v, err := e.ExprEval(e, r)
		if err != nil {
			return []*feature.Value{missing(r, "", err.Error())}
		}
		return []*feature.Value{v}
	}
	files := e.C.Match(s.File)
	// An attached error log has one file. Every other file a rule asks for
	// was not absent from a collection -- there was no collection -- so
	// "no such file" is not evidence of anything, not even for file_state.
	if e.C.single() && len(files) == 0 {
		return []*feature.Value{missing(r, "", "a "+e.C.Kind()+" capture has no "+s.File)}
	}
	if len(files) == 0 && s.Kind != "file_state" {
		return []*feature.Value{missing(r, "", "no file matches "+s.File)}
	}
	rs := newRawSet()
	var errs []string
	for _, f := range files {
		lines, err := f.Lines()
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		switch s.Kind {
		case "kv":
			e.kv(rs, r, f, lines)
		case "ts_kv":
			e.tsKV(rs, r, f, lines)
		case "columnar":
			e.columnar(rs, r, f, lines)
		case "boxtable":
			e.boxtable(rs, r, f, lines)
		case "record":
			e.record(rs, r, f, lines)
		case "regex":
			e.regex(rs, r, f, lines)
		case "section_kv":
			e.sectionKV(rs, r, f, lines)
		case "file_state":
			// handled below, needs the file list not the lines
		default:
			return []*feature.Value{missing(r, "", "unknown source kind "+s.Kind)}
		}
	}
	if s.Kind == "file_state" {
		return []*feature.Value{e.fileState(r, files)}
	}
	raws := rs.all()
	if len(raws) == 0 {
		why := "not found in collection"
		if len(errs) > 0 {
			why = strings.Join(errs, "; ")
		}
		if s.Default != nil {
			return []*feature.Value{e.finalizeWith(r, s, &raw{tokens: []string{*s.Default}, source: "default"})}
		}
		// A boolean presence probe over a file that does exist is a definite
		// false: "dmesg holds no OOM kill" is an extracted fact, not a gap.
		if r.Type == feature.TypeBool && s.Kind == "regex" && s.TrueMatch != "" && len(files) > 0 {
			return []*feature.Value{{Name: r.Name, Type: feature.TypeBool, Unit: r.Unit, Bool: false, Source: files[0].Rel}}
		}
		return []*feature.Value{missing(r, "", why)}
	}
	out := make([]*feature.Value, 0, len(raws))
	for _, rw := range raws {
		out = append(out, e.finalizeWith(r, s, rw))
	}
	return out
}

// finalize turns collected tokens/points into the rule's declared type.
func (e *Engine) finalize(r *feature.Rule, rw *raw) *feature.Value {
	return e.finalizeWith(r, &r.Source, rw)
}

func (e *Engine) finalizeWith(r *feature.Rule, s *feature.Source, rw *raw) *feature.Value {
	v := &feature.Value{Name: r.Name, Type: r.Type, Instance: rw.instance, Unit: r.Unit, Enum: r.Enum, Source: rw.source}
	scale := s.Scale
	if scale == 0 {
		scale = 1
	}
	// A pattern on a non-regex rule post-filters each token, which is how
	// composite pt-summary values ("physical = 1, cores = 12") are split.
	if s.Pattern != "" && s.Kind != "regex" {
		re := e.re(s.Pattern)
		var keep []string
		for _, t := range rw.tokens {
			if m := re.FindStringSubmatch(t); m != nil {
				g := s.Group
				if g >= len(m) {
					g = 0
				}
				keep = append(keep, m[g])
			}
		}
		rw.tokens = keep
	}
	switch r.Type {
	case feature.TypeSeries:
		pts := rw.points
		if len(pts) == 0 && len(rw.tokens) > 0 {
			for i, t := range rw.tokens {
				if f, err := parse.Number(t); err == nil {
					pts = append(pts, feature.Point{I: i, V: f})
				}
			}
		}
		if len(pts) == 0 {
			v.Missing, v.Note = true, "no numeric samples"
			return v
		}
		out := make([]feature.Point, len(pts))
		for i, p := range pts {
			p.V = p.V*scale + s.Offset
			p.I = i
			out[i] = p
		}
		v.Points = out
	case feature.TypeNumeric:
		if len(rw.points) > 0 {
			p := rw.points[len(rw.points)-1]
			v.Num = p.V*scale + s.Offset
			return v
		}
		tok, ok := lastToken(rw.tokens)
		if !ok {
			v.Missing, v.Note = true, "no value"
			return v
		}
		f, err := parse.Number(tok)
		if err != nil {
			v.Missing, v.Note = true, fmt.Sprintf("not numeric: %q", trunc(tok))
			return v
		}
		v.Num = f*scale + s.Offset
	case feature.TypeBool:
		if s.TrueMatch != "" {
			re := e.re(s.TrueMatch)
			for _, t := range rw.tokens {
				if re.MatchString(t) {
					v.Bool = true
					return v
				}
			}
			if len(rw.tokens) == 0 && len(rw.points) == 0 {
				v.Missing, v.Note = true, "no value"
			}
			return v
		}
		if len(rw.points) > 0 {
			for _, p := range rw.points {
				if p.V != 0 {
					v.Bool = true
					break
				}
			}
			return v
		}
		tok, ok := lastToken(rw.tokens)
		if !ok {
			v.Missing, v.Note = true, "no value"
			return v
		}
		v.Bool = parse.Bool(tok, s.TrueSet)
	case feature.TypeString:
		tok, ok := lastToken(rw.tokens)
		if !ok {
			v.Missing, v.Note = true, "no value"
			return v
		}
		v.Str = tok
	case feature.TypeEnum:
		if r.Enum != nil && r.Enum.Multi {
			seen := map[string]bool{}
			var set []string
			var unknown []string
			for _, t := range rw.tokens {
				t = strings.TrimSpace(t)
				if t == "" || seen[t] {
					continue
				}
				seen[t] = true
				if !r.Enum.Allows(t) {
					unknown = append(unknown, t)
					if !r.Enum.Open {
						continue
					}
				}
				set = append(set, t)
			}
			sort.Strings(set)
			v.Set = set
			if len(unknown) > 0 {
				v.Note = "outside declared domain: " + strings.Join(unknown, ",")
			}
			if len(set) == 0 {
				v.Missing = true
				if v.Note == "" {
					v.Note = "no members observed"
				}
			}
			return v
		}
		tok, ok := lastToken(rw.tokens)
		if !ok {
			v.Missing, v.Note = true, "no value"
			return v
		}
		v.Str = strings.TrimSpace(tok)
		if !r.Enum.Allows(v.Str) {
			v.Note = "outside declared domain"
		}
	}
	return v
}

func lastToken(t []string) (string, bool) {
	for i := len(t) - 1; i >= 0; i-- {
		if strings.TrimSpace(t[i]) != "" {
			return strings.TrimSpace(t[i]), true
		}
	}
	if len(t) > 0 {
		return "", true // an explicitly empty value (e.g. an unset MySQL variable)
	}
	return "", false
}

func trunc(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 40 {
		return s[:40] + "..."
	}
	return s
}

// keyMatches compares an observed key against a rule key. Comparison is
// case-insensitive because SHOW STATUS, /proc and sysctl disagree on case.
// A key of "*" matches everything and instances the feature by key; a narrower
// glob matches without instancing unless the rule asks for it.
func keyMatches(s *feature.Source, ruleKey, got string) (instance string, ok bool) {
	if ruleKey == "*" {
		if s.Instanced != nil && !*s.Instanced {
			return "", true
		}
		return got, true
	}
	if strings.ContainsAny(ruleKey, "*?[") {
		if !globMatch(ruleKey, got) {
			return "", false
		}
		if s.Instanced != nil && *s.Instanced {
			return got, true
		}
		return "", true
	}
	return "", strings.EqualFold(ruleKey, got)
}

func (e *Engine) lineOK(s *feature.Source, line string) bool {
	if s.Require != "" && !e.re(s.Require).MatchString(line) {
		return false
	}
	if s.Skip != "" && e.re(s.Skip).MatchString(line) {
		return false
	}
	return true
}

var sectionLabel = regexp.MustCompile(`^(\S[^:]*):\s*$`)

// kv reads a flat key/value file: SHOW GLOBAL VARIABLES, sysctl, SHOW OPEN
// TABLES, samples/mysql-status.
func (e *Engine) kv(rs *rawSet, r *feature.Rule, f *File, lines []string) {
	s := &r.Source
	section := ""
	secRe := e.re(s.Section)
	for _, ln := range lines {
		if secRe != nil {
			if m := sectionLabel.FindStringSubmatch(ln); m != nil {
				section = m[1]
				continue
			}
			if !secRe.MatchString(section) {
				continue
			}
		}
		if !e.lineOK(s, ln) {
			continue
		}
		kv, ok := parse.SplitKV(ln, s.Sep, s.KeyField, s.ValueField, s.ValueRest)
		if !ok {
			continue
		}
		inst, ok := keyMatches(s, s.Key, kv.Key)
		if !ok {
			continue
		}
		rw := rs.get(inst)
		rw.tokens = append(rw.tokens, kv.Value)
		rw.source = f.Rel
	}
}

// tsKV reads a TS-delimited key/value snapshot file (/proc/meminfo,
// /proc/vmstat, /proc/stat, numastat, netstat -s) as a time-series.
func (e *Engine) tsKV(rs *rawSet, r *feature.Rule, f *File, lines []string) {
	s := &r.Source
	secRe := e.re(s.Section)
	base := e.baseIndex(rs)
	for _, b := range parse.TSBlocks(lines) {
		section := ""
		for _, ln := range b.Lines {
			if secRe != nil {
				if m := sectionLabel.FindStringSubmatch(ln); m != nil {
					section = m[1]
					continue
				}
				if !secRe.MatchString(section) {
					continue
				}
			}
			if !e.lineOK(s, ln) {
				continue
			}
			kv, ok := parse.SplitKV(ln, s.Sep, s.KeyField, s.ValueField, s.ValueRest)
			if !ok {
				continue
			}
			inst, ok := keyMatches(s, s.Key, kv.Key)
			if !ok {
				continue
			}
			rw := rs.get(inst)
			rw.source = f.Rel
			rw.tokens = append(rw.tokens, kv.Value)
			if v, err := parse.Number(kv.Value); err == nil {
				rw.points = append(rw.points, feature.Point{I: base + b.Index, T: b.Time, V: v})
			}
		}
	}
}

// baseIndex offsets sample indexes when a rule spans several pt-stalk
// iterations, so the merged series stays monotonic.
func (e *Engine) baseIndex(rs *rawSet) int {
	n := 0
	for _, rw := range rs.byKey {
		if len(rw.points) > n {
			n = len(rw.points)
		}
	}
	return n
}
