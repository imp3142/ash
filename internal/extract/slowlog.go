package extract

import (
	"os"
	"path/filepath"
	"time"

	"ash/internal/feature"
	"ash/internal/lockdump"
	"ash/internal/parse"
	"ash/internal/slowlog"
)

// A slow query log attached to a ticket is a capture of its own: its file is
// presented as "slowlog", and the mysql.slowlog.* rules read it through the
// slowlog package, which rebuilds the slow load minute by minute, finds the
// problem window in it and ranks the statements inside the window against
// the same statements before it.

// slowLog is what a slow-log capture keeps beyond its file.
type slowLog struct {
	log      *slowlog.Log
	measures map[string]slowlog.Measure
	from, to time.Time
	zoned    bool
}

// IsSlowLogFile reports whether path is a MySQL slow query log, plain or
// gzipped.
func IsSlowLogFile(path string) bool {
	lines, ok := peekLines(path)
	return ok && slowlog.Looks(lines)
}

// openSlowLog opens a slow query log as a capture.
func openSlowLog(path string) (*Collection, error) {
	f := &File{Rel: filepath.Base(path), Kind: "slowlog", path: path}
	if st, err := os.Stat(path); err == nil {
		f.Size = st.Size()
	}
	lines, err := f.Lines()
	if err != nil {
		return nil, err
	}
	l := slowlog.Parse(f.Rel, lines)
	from, to := l.Span()
	c := &Collection{Dir: path, Files: []*File{f}, byKind: map[string][]*File{"slowlog": {f}},
		slow: &slowLog{log: l, from: from, to: to, zoned: l.Zoned}}
	c.Day = from
	return c, nil
}

// SlowLog is a slow-log capture's parsed log; nil for other captures.
func (c *Collection) SlowLog() *slowlog.Log {
	if c.slow == nil {
		return nil
	}
	return c.slow.log
}

func (e *Engine) slowMeasures() map[string]slowlog.Measure {
	if e.C.slow == nil {
		return nil
	}
	if e.C.slow.measures == nil {
		e.C.slow.measures = e.C.slow.log.Measures()
	}
	return e.C.slow.measures
}

// slowLogValue reads one measure of an attached slow log.
func (e *Engine) slowLogValue(r *feature.Rule, s *feature.Source) *feature.Value {
	if _, ok := slowlog.Keys[s.Key]; !ok {
		return missing(r, "", "the slow-log reader has no measure "+s.Key)
	}
	ms := e.slowMeasures()
	if ms == nil {
		return missing(r, "", "not a slow query log")
	}
	m, ok := ms[s.Key]
	if !ok {
		return missing(r, "", "the slow log has no problem window to measure "+s.Key+" in")
	}
	v := &feature.Value{Name: r.Name, Type: r.Type, Unit: r.Unit, Source: e.C.Files[0].Rel}
	if r.Type == feature.TypeSeries {
		if m.Series == nil {
			return missing(r, "", s.Key+" is not a per-minute measure")
		}
		for i, x := range m.Series {
			v.Points = append(v.Points, feature.Point{I: i, T: m.Start.Add(time.Duration(i) * slowlog.Bucket), V: x})
		}
		return v
	}
	v.Num = m.Value
	return v
}

// slowCulprits are the statements behind a slow-log measure.
func (e *Engine) slowCulprits(key string, max int) []MatchedLine {
	m, ok := e.slowMeasures()[key]
	if !ok || m.Culprit == "" || m.Value == 0 {
		return nil
	}
	out := []MatchedLine{{File: e.C.Files[0].Rel, Line: m.Line, Text: m.Culprit}}
	for _, n := range m.More {
		if len(out) == max {
			break
		}
		out = append(out, MatchedLine{File: e.C.Files[0].Rel, Line: n.Line, Text: n.Text})
	}
	return out
}

// LogKind says what sort of log a single file is, by its content: "slow-log",
// "dmesg" or "error-log", or "" when it is none of them. The slow log is
// tried first: its comment headers mean nothing to the other two readers.
func LogKind(path string) string {
	lines, ok := peekLines(path)
	switch {
	case !ok:
		return ""
	case slowlog.Looks(lines):
		return "slow-log"
	case parse.LooksLikeDmesg(lines):
		return "dmesg"
	case parse.LooksLikeErrorLog(lines) || lockdump.Looks(lines):
		return "error-log"
	}
	return ""
}

// WallSpan is the capture's span on the host's own wall clock, the one
// clock every attachment of a ticket can be read against: pt-stalk's
// prefixes and dmesg -T are that clock already, a slow log that states its
// offset converts to it. ok is false when the capture cannot be placed on
// it -- an undated log, a log in UTC whose host offset is unknown.
func (c *Collection) WallSpan() (from, to time.Time, ok bool) {
	switch {
	case c.slow != nil:
		if !c.slow.log.HasOffset || c.slow.from.IsZero() {
			return time.Time{}, time.Time{}, false
		}
		off := time.Duration(c.slow.log.Offset) * time.Second
		return c.slow.from.Add(off), c.slow.to.Add(off), true
	case c.dmesg != nil:
		if c.dmesg.zoned || c.dmesg.from.IsZero() {
			return time.Time{}, time.Time{}, false
		}
		return c.dmesg.from, c.dmesg.to, true
	case c.errlog != nil, c.pmm != nil:
		return time.Time{}, time.Time{}, false
	}
	sp := c.Span()
	return sp.From, sp.To, !sp.From.IsZero()
}

// SlowWindow is a slow-log capture's problem window on the host's wall
// clock; ok is false for other captures, or when it cannot be placed.
func (c *Collection) SlowWindow() (from, to time.Time, ok bool) {
	if c.slow == nil || !c.slow.log.HasOffset {
		return time.Time{}, time.Time{}, false
	}
	w, found := c.slow.log.Profile().Window()
	if !found {
		return time.Time{}, time.Time{}, false
	}
	off := time.Duration(c.slow.log.Offset) * time.Second
	return w.From.Add(off), w.To.Add(off), true
}

// Undated reports whether the capture holds nothing that says when.
func (c *Collection) Undated() bool {
	return c.errlog != nil && c.errlog.undated
}
