package extract

import (
	"ash/internal/feature"
	"ash/internal/sessions"
)

// Sessions is the collection's processlist, transactions and metadata locks
// joined into one model (see package sessions), built once on first use.
func (e *Engine) Sessions() *sessions.Model {
	if e.sess != nil {
		return e.sess
	}
	e.sess = &sessions.Model{}
	if e.C.pmm != nil || e.C.single() {
		return e.sess
	}
	byPrefix := func(kind string) map[string]*File {
		out := map[string]*File{}
		for _, f := range e.C.Match("*-" + kind) {
			if f.Prefix != "" && f.Kind == kind {
				out[f.Prefix] = f
			}
		}
		return out
	}
	pl, trx, locks := byPrefix("processlist"), byPrefix("transactions"), byPrefix("ps-locks-transactions")
	lines := func(f *File) ([]string, string) {
		if f == nil {
			return nil, ""
		}
		ls, err := f.Lines()
		if err != nil {
			return nil, ""
		}
		if ls == nil {
			ls = []string{}
		}
		return ls, f.Rel
	}
	var its []sessions.Input
	for _, p := range e.C.Prefixes {
		f, ok := pl[p]
		if !ok {
			continue
		}
		var in sessions.Input
		in.Processlist, in.ProcesslistFile = lines(f)
		in.Transactions, in.TransactionsFile = lines(trx[p])
		in.Locks, in.LocksFile = lines(locks[p])
		its = append(its, in)
	}
	e.sess = sessions.Build(its)
	return e.sess
}

// Culprits returns the sessions or transactions behind a session-model or
// lock-dump feature, as lines an explanation can quote; nil for any other
// feature.
func (e *Engine) Culprits(name string, max int) []MatchedLine {
	r, ok := e.Reg.Get(name)
	if !ok {
		return nil
	}
	if r.Source.Kind == "slowlog" {
		return e.slowCulprits(r.Source.Key, max)
	}
	if r.Source.Kind == "queries" {
		return e.queryCulprits(r.Source.Key, max)
	}
	if r.Source.Kind == "lockdump" {
		m, ok := e.lockDump(r.Source.File).Measures()[r.Source.Key]
		if !ok || m.Culprit == "" || m.Value == 0 {
			return nil
		}
		return []MatchedLine{{File: m.File, Line: m.Line, Text: m.Culprit}}
	}
	if r.Source.Kind != "sessions" {
		return nil
	}
	var out []MatchedLine
	for _, c := range e.Sessions().Culprits(r.Source.Key, max) {
		ml := MatchedLine{File: c.File, Line: c.Line, Text: c.Text}
		if !c.At.IsZero() {
			ml.At = c.At.Format("2006-01-02 15:04:05")
		}
		out = append(out, ml)
	}
	return out
}

// sessionsValue reads one measure of the session model. A series keeps one
// point per processlist snapshot; a scalar is the measure at its peak.
func (e *Engine) sessionsValue(r *feature.Rule, s *feature.Source) *feature.Value {
	if _, ok := sessions.Keys[s.Key]; !ok {
		return missing(r, "", "the session model has no measure "+s.Key)
	}
	vals, times, ok := e.Sessions().Series(s.Key)
	if !ok {
		return missing(r, "", "no processlist snapshot could measure "+s.Key)
	}
	v := &feature.Value{Name: r.Name, Type: r.Type, Unit: r.Unit, Enum: r.Enum, Source: "processlist"}
	peak := vals[0]
	for i, x := range vals {
		v.Points = append(v.Points, feature.Point{I: i, T: times[i], V: x})
		if x > peak {
			peak = x
		}
	}
	switch r.Type {
	case feature.TypeSeries:
	case feature.TypeBool:
		v.Points, v.Bool = nil, peak > 0
	default:
		v.Points, v.Num = nil, peak
	}
	return v
}
