package extract

import (
	"ash/internal/feature"
	"ash/internal/queries"
)

// Queries is the collection's statement catalog (see package queries): the
// processlist's statements, those InnoDB printed beside its transactions in
// SHOW ENGINE INNODB STATUS and the error log, and an attached slow log's,
// each distinct statement once. Built once on first use.
func (e *Engine) Queries() *queries.Catalog {
	if e.qcat != nil {
		return e.qcat
	}
	in := queries.Input{Slow: e.C.SlowLog()}
	if e.C.pmm == nil {
		in.Sessions = e.Sessions()
		for _, glob := range []string{"*-innodbstatus*", "*-log_error"} {
			if len(e.C.Match(glob)) > 0 {
				in.Dumps = append(in.Dumps, e.lockDump(glob))
			}
		}
	}
	e.qcat = queries.Build(in)
	return e.qcat
}

func (e *Engine) queryMeasures() map[string]queries.Measure {
	if e.qms == nil {
		e.qms = e.Queries().Measures()
	}
	return e.qms
}

// queriesValue reads one measure of the statement catalog.
func (e *Engine) queriesValue(r *feature.Rule, s *feature.Source) *feature.Value {
	if _, ok := queries.Keys[s.Key]; !ok {
		return missing(r, "", "the statement catalog has no measure "+s.Key)
	}
	m, ok := e.queryMeasures()[s.Key]
	if !ok {
		why := "no processlist, InnoDB status or slow log to read statements from"
		if queries.Needs[s.Key] == "processlist" {
			why = "no processlist snapshot to measure " + s.Key + " on"
		}
		return missing(r, "", why)
	}
	v := &feature.Value{Name: r.Name, Type: r.Type, Unit: r.Unit, Source: "queries"}
	switch r.Type {
	case feature.TypeBool:
		v.Bool = m.Value > 0
	default:
		v.Num, v.Type = m.Value, feature.TypeNumeric
	}
	return v
}

// queryCulprits are the statements behind a catalog measure.
func (e *Engine) queryCulprits(key string, max int) []MatchedLine {
	m, ok := e.queryMeasures()[key]
	if !ok || m.Value == 0 {
		return nil
	}
	var out []MatchedLine
	for _, n := range m.Culprits {
		if len(out) == max {
			break
		}
		ml := MatchedLine{File: n.At.File, Line: n.At.Line, Text: n.Text}
		if !n.At.At.IsZero() {
			ml.At = n.At.At.Format("2006-01-02 15:04:05")
		}
		out = append(out, ml)
	}
	return out
}
