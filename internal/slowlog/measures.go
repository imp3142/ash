package slowlog

import (
	"fmt"
	"math"
	"time"
)

// Measure is one figure of a slow log, with the statement it is about.
type Measure struct {
	Value   float64
	Culprit string
	Line    int
	// More are further statements worth naming beside the culprit.
	More []Named
	// Series is set for the per-minute measures.
	Series []float64
	Start  time.Time
}

// Keys are the measures a slow log provides, with what each means.
var Keys = map[string]string{
	"entries":               "statements in the log",
	"load":                  "slow statements running, minute by minute: each statement spread over the minutes it ran",
	"lock_load":             "the part of that load spent waiting for locks, minute by minute",
	"finished":              "slow statements finishing, minute by minute",
	"window_minutes":        "length of the problem window: the busiest stretch of slow load",
	"window_load":           "slow statements running on average inside the window",
	"baseline_load":         "slow statements running on average in the log before the window",
	"window_vs_baseline":    "window load over the load before it; 0 when the log holds nothing before the window",
	"peak_load":             "slow statements running in the busiest minute",
	"window_lock_share":     "share of the slow time inside the window spent waiting for locks (Lock_time)",
	"top_share":             "share of the slow time inside the window taken by the one statement (literals removed) that took most",
	"top_newness":           "how new that statement is to the window: 1 when it was not in the log before, 0 when its load did not change",
	"top_examined_per_sent": "rows that statement examined per row it sent",
	"top_examined_per_run":  "rows that statement examined per run",
	"window_statements":     "distinct statements (literals removed) in the window",
	"max_query_time_s":      "the longest statement in the log",
}

// Measures computes every measure.
func (l *Log) Measures() map[string]Measure {
	out := map[string]Measure{"entries": {Value: float64(len(l.Entries))}}
	if len(l.Entries) == 0 {
		return out
	}
	p := l.Profile()
	perSec := func(xs []float64) []float64 {
		o := make([]float64, len(xs))
		for i, x := range xs {
			o[i] = x / Bucket.Seconds()
		}
		return o
	}
	out["load"] = Measure{Series: perSec(p.Busy), Start: p.Start}
	out["lock_load"] = Measure{Series: perSec(p.Lock), Start: p.Start}
	out["finished"] = Measure{Series: p.Count, Start: p.Start}

	longest := l.Entries[0]
	for _, e := range l.Entries {
		if e.QueryTime > longest.QueryTime {
			longest = e
		}
	}
	out["max_query_time_s"] = Measure{Value: longest.QueryTime, Line: longest.Line,
		Culprit: fmt.Sprintf("%.1f s, ended %s, %s@%s -- %s", longest.QueryTime, l.Local(longest.End), longest.User, longest.Host, short(longest.Query))}

	w, ok := p.Window()
	if !ok {
		return out
	}
	why := fmt.Sprintf("slow load %.1f statements running between %s and %s", w.Load, l.Local(w.From), clockOnly(l.Local(w.To)))
	if w.HasBaseline {
		why += fmt.Sprintf(", against %.2f before", w.Baseline)
	}
	out["window_minutes"] = Measure{Value: w.To.Sub(w.From).Minutes(), Culprit: why}
	out["window_load"] = Measure{Value: w.Load, Culprit: why}
	out["peak_load"] = Measure{Value: w.Peak}
	out["baseline_load"] = Measure{Value: w.Baseline}
	ratio := 0.0
	if w.HasBaseline {
		ratio = math.Min(1000, w.Load/math.Max(w.Baseline, 0.01))
	}
	out["window_vs_baseline"] = Measure{Value: ratio, Culprit: why}

	from, _ := l.Span()
	sts := l.Statements(w.From, w.To, from)
	busy, lock := 0.0, 0.0
	for _, s := range sts {
		busy += s.Busy
		lock += s.Lock
	}
	out["window_statements"] = Measure{Value: float64(len(sts))}
	if busy > 0 {
		out["window_lock_share"] = Measure{Value: lock / busy}
	}
	if len(sts) == 0 || busy == 0 {
		return out
	}
	top := sts[0]
	share := top.Busy / busy
	desc := l.Describe(top, w, share)
	line := top.Example.Line
	ts := Measure{Value: share, Culprit: desc, Line: line}
	for _, s := range sts[1:] {
		if len(ts.More) == 2 || s.Busy < busy/10 {
			break
		}
		ts.More = append(ts.More, Named{Text: l.Describe(s, w, s.Busy/busy), Line: s.Example.Line})
	}
	out["top_share"] = ts
	newness := 0.0
	if w.HasBaseline {
		switch {
		case top.BeforeRate == 0:
			newness = 1
		case top.InsideRate > top.BeforeRate:
			newness = 1 - top.BeforeRate/top.InsideRate
		}
	}
	out["top_newness"] = Measure{Value: newness, Culprit: desc, Line: line}
	if top.Count > 0 {
		out["top_examined_per_run"] = Measure{Value: top.RowsExamined / float64(top.Count), Culprit: desc, Line: line}
		out["top_examined_per_sent"] = Measure{Value: top.RowsExamined / math.Max(top.RowsSent, 1), Culprit: desc, Line: line}
	}
	if lock/busy >= 0.1 {
		// The statement that waited most is the one to name for locks.
		best := sts[0]
		for _, s := range sts {
			if s.Lock > best.Lock {
				best = s
			}
		}
		out["window_lock_share"] = Measure{Value: lock / busy, Culprit: l.Describe(best, w, best.Busy/busy), Line: best.Example.Line}
	}
	return out
}

// Named is a statement an explanation names.
type Named struct {
	Text string
	Line int
}

func short(q string) string {
	r := []rune(q)
	if len(r) > 300 {
		return string(r[:300]) + "…"
	}
	return q
}
