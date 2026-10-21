// Package slowlog reads a MySQL slow query log and says what it shows about
// a problem: when the slow queries piled up, which statement made up the
// pile, and whether they were slow because they worked or because they
// waited.
//
// The stamps are the point. A slow log is a record of time: each entry says
// when the statement finished ("# Time") and, in 5.7 and later, when it
// started ("SET timestamp"), and its Query_time covers the stretch between.
// Counting entries per minute overstates short statements and understates
// long ones -- a 300 s query is one entry but five minutes of a busy
// connection -- so the load is rebuilt by spreading each statement over the
// minutes it was running. The problem window is where that load stands out
// from the rest of the log, and the statements are judged inside it against
// the same statements before it: one that was rare before the window and
// fills it is the change, whatever the slowest single entry was.
package slowlog

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"ash/internal/sessions"
)

// Entry is one statement in the log.
type Entry struct {
	// Start and End are exact when the log says its zone (8.0, 5.7 with
	// log_timestamps) or carries SET timestamp; otherwise they are the
	// host's wall clock read as UTC.
	Start, End   time.Time
	User, Host   string
	ID           string
	Schema       string
	QueryTime    float64
	LockTime     float64
	RowsSent     float64
	RowsExamined float64
	Query        string
	fp           string
	Line         int // 1-based line of the entry's "# Time" or first header
}

// Fingerprint is the entry's statement with literals removed.
func (e *Entry) Fingerprint() string {
	if e.fp == "" {
		e.fp = sessions.Fingerprint(e.Query)
	}
	return e.fp
}

// Log is a parsed slow log.
type Log struct {
	File    string
	Entries []*Entry
	// Zoned is true when the stamps are exact.
	Zoned bool
	// Offset is the zone offset the log printed its times in, in seconds,
	// so a time can be shown the way the host's clock read it.
	Offset    int
	HasOffset bool
}

var (
	timeISORe = regexp.MustCompile(`^# Time: (\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?)(Z|[+-]\d\d:\d\d)?`)
	timeOldRe = regexp.MustCompile(`^# Time: (\d{6})\s+(\d{1,2}:\d\d:\d\d)`)
	userRe    = regexp.MustCompile(`^# User@Host: ([^\[]*)\[[^\]]*\] @ ?(\S*) ?\[([^\]]*)\](?:\s+Id:\s*(\d+))?`)
	schemaRe  = regexp.MustCompile(`^# Schema: (\S*)`)
	statsRe   = regexp.MustCompile(`^# Query_time: ([\d.]+)\s+Lock_time: ([\d.]+)\s+Rows_sent: (\d+)\s+Rows_examined: (\d+)`)
	setTSRe   = regexp.MustCompile(`^SET timestamp=(\d+);`)
	useRe     = regexp.MustCompile(`(?i)^use \S+;$`)
	headerRe  = regexp.MustCompile(`^(\S+, Version: .* started with:|Tcp port: |Time\s+Id\s+Command\s+Argument)`)
)

// Looks reports whether lines are a slow query log.
func Looks(lines []string) bool {
	t, q := 0, 0
	for _, ln := range lines {
		switch {
		case timeISORe.MatchString(ln) || timeOldRe.MatchString(ln) || strings.HasPrefix(ln, "# User@Host: "):
			t++
		case statsRe.MatchString(ln):
			q++
		}
	}
	return q >= 2 && t >= 2
}

// Parse reads a slow log.
func Parse(file string, lines []string) *Log {
	l := &Log{File: file}
	var cur *Entry
	var lastEnd time.Time
	zoned := false
	var query []string
	flush := func() {
		if cur == nil {
			return
		}
		cur.Query = strings.TrimSpace(strings.Join(query, "\n"))
		if cur.End.IsZero() {
			cur.End = lastEnd
		}
		if cur.Start.IsZero() && !cur.End.IsZero() {
			cur.Start = cur.End.Add(-time.Duration(cur.QueryTime * float64(time.Second)))
		}
		if !cur.End.IsZero() {
			l.Entries = append(l.Entries, cur)
		}
		cur, query = nil, nil
	}
	open := func(i int) {
		if cur == nil || cur.QueryTime > 0 || len(query) > 0 {
			flush()
			cur = &Entry{Line: i + 1}
		}
	}
	for i, ln := range lines {
		switch {
		case headerRe.MatchString(ln):
			flush()
			continue
		case timeISORe.MatchString(ln):
			open(i)
			m := timeISORe.FindStringSubmatch(ln)
			t, err := time.Parse("2006-01-02T15:04:05.999999", m[1])
			if err != nil {
				continue
			}
			if m[2] != "" {
				zoned = true
				if m[2] != "Z" {
					off := zoneSeconds(m[2])
					t = t.Add(-time.Duration(off) * time.Second)
					if !l.HasOffset {
						l.Offset, l.HasOffset = off, true
					}
				} else if !l.HasOffset {
					l.HasOffset = true
				}
			}
			cur.End, lastEnd = t, t
			continue
		case timeOldRe.MatchString(ln):
			open(i)
			m := timeOldRe.FindStringSubmatch(ln)
			t, err := time.Parse("060102 15:04:05", m[1]+" "+pad(m[2]))
			if err != nil {
				continue
			}
			cur.End, lastEnd = t, t
			continue
		case strings.HasPrefix(ln, "# User@Host: "):
			if cur == nil || cur.User != "" || cur.QueryTime > 0 {
				flush()
				cur = &Entry{Line: i + 1}
			}
			if m := userRe.FindStringSubmatch(ln); m != nil {
				cur.User = strings.TrimSpace(m[1])
				cur.Host = m[3]
				if cur.Host == "" {
					cur.Host = m[2]
				}
				cur.ID = m[4]
			}
			continue
		}
		if cur == nil {
			continue
		}
		if m := schemaRe.FindStringSubmatch(ln); m != nil {
			cur.Schema = m[1]
			continue
		}
		if m := statsRe.FindStringSubmatch(ln); m != nil {
			cur.QueryTime = num(m[1])
			cur.LockTime = num(m[2])
			cur.RowsSent = num(m[3])
			cur.RowsExamined = num(m[4])
			continue
		}
		if strings.HasPrefix(ln, "# ") {
			continue
		}
		if m := setTSRe.FindStringSubmatch(ln); m != nil {
			// The statement's start, in epoch seconds: exact whatever zone
			// the "# Time" lines are in.
			sec, _ := strconv.ParseInt(m[1], 10, 64)
			cur.Start = time.Unix(sec, 0).UTC()
			continue
		}
		if useRe.MatchString(strings.TrimSpace(ln)) && len(query) == 0 {
			continue
		}
		query = append(query, ln)
	}
	flush()
	l.Zoned = zoned
	// SET timestamp is exact; a log whose "# Time" is a wall clock of
	// unknown zone still has exact starts, and the ends follow from them.
	if !zoned {
		exact := 0
		for _, e := range l.Entries {
			if !e.Start.IsZero() && math.Abs(e.End.Sub(e.Start).Seconds()-e.QueryTime) > 60 {
				exact++
			}
		}
		if exact*2 > len(l.Entries) {
			for _, e := range l.Entries {
				e.End = e.Start.Add(time.Duration(e.QueryTime * float64(time.Second)))
			}
			l.Zoned = true
		}
	}
	sort.SliceStable(l.Entries, func(i, j int) bool { return l.Entries[i].End.Before(l.Entries[j].End) })
	return l
}

func pad(clock string) string {
	if len(clock) == 7 {
		return "0" + clock
	}
	return clock
}

func zoneSeconds(z string) int {
	sign := 1
	if z[0] == '-' {
		sign = -1
	}
	h, _ := strconv.Atoi(z[1:3])
	m, _ := strconv.Atoi(z[4:6])
	return sign * (h*3600 + m*60)
}

func num(s string) float64 {
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

// Span is the stretch of time the log covers.
func (l *Log) Span() (time.Time, time.Time) {
	if len(l.Entries) == 0 {
		return time.Time{}, time.Time{}
	}
	from := l.Entries[0].Start
	for _, e := range l.Entries {
		if e.Start.Before(from) {
			from = e.Start
		}
	}
	return from, l.Entries[len(l.Entries)-1].End
}

// Local shows a time the way the log printed it: in its own offset, so it
// can be read against the host's other clocks.
func (l *Log) Local(t time.Time) string {
	if l.HasOffset {
		z := time.FixedZone("", l.Offset)
		return t.In(z).Format("2006-01-02 15:04:05 -07:00")
	}
	return t.Format("2006-01-02 15:04:05")
}

// Bucket is the load profile's resolution.
const Bucket = time.Minute

// Profile is the load the slow statements put on the server, minute by
// minute: each statement spread over the minutes it ran.
type Profile struct {
	Start time.Time
	// Busy is statement-seconds per minute; Busy/60 is how many slow
	// statements were running on average.
	Busy []float64
	// Lock is the part of Busy spent waiting for locks.
	Lock []float64
	// Count is the statements that finished in each minute.
	Count []float64
}

// maxBuckets bounds a profile: a log reaching back months is profiled over
// its last two weeks, which is what a problem window is looked for in.
const maxBuckets = 14 * 24 * 60

// Profile builds the load profile.
func (l *Log) Profile() *Profile {
	from, to := l.Span()
	if from.IsZero() {
		return &Profile{}
	}
	from = from.Truncate(Bucket)
	if n := int(to.Sub(from)/Bucket) + 1; n > maxBuckets {
		from = to.Truncate(Bucket).Add(-time.Duration(maxBuckets-1) * Bucket)
	}
	n := int(to.Sub(from)/Bucket) + 1
	p := &Profile{Start: from, Busy: make([]float64, n), Lock: make([]float64, n), Count: make([]float64, n)}
	for _, e := range l.Entries {
		if e.End.Before(from) {
			continue
		}
		spread(p.Busy, from, e.Start, e.End, 1)
		if e.QueryTime > 0 && e.LockTime > 0 {
			spread(p.Lock, from, e.Start, e.End, math.Min(1, e.LockTime/e.QueryTime))
		}
		if i := int(e.End.Sub(from) / Bucket); i >= 0 && i < n {
			p.Count[i]++
		}
	}
	return p
}

// spread adds the seconds of [start, end] that fall in each bucket, scaled.
func spread(b []float64, from, start, end time.Time, scale float64) {
	if start.Before(from) {
		start = from
	}
	for t := start; t.Before(end); {
		i := int(t.Sub(from) / Bucket)
		if i >= len(b) {
			return
		}
		next := from.Add(time.Duration(i+1) * Bucket)
		if next.After(end) {
			next = end
		}
		if i >= 0 {
			b[i] += next.Sub(t).Seconds() * scale
		}
		t = next
	}
}

// Window is the stretch of the log where the slow load stands out.
type Window struct {
	From, To time.Time
	// Load and Baseline are average slow statements running, inside the
	// window and in the rest of the profile before it.
	Load, Baseline float64
	// Peak is the busiest minute's load.
	Peak float64
	// HasBaseline is false when the log holds no time before the window to
	// compare with.
	HasBaseline bool
}

// Window finds the problem window: the busiest minute, widened while the
// load stays above a quarter of that peak (a minute's dip does not end it).
func (p *Profile) Window() (Window, bool) {
	if len(p.Busy) == 0 {
		return Window{}, false
	}
	peak, at := 0.0, 0
	for i, b := range p.Busy {
		if b > peak {
			peak, at = b, i
		}
	}
	if peak <= 0 {
		return Window{}, false
	}
	floor := peak / 4
	lo, hi := at, at
	for gap := 0; lo > 0 && gap <= 2; {
		if p.Busy[lo-1] >= floor {
			lo--
			gap = 0
			continue
		}
		if lo-gap-2 >= 0 && p.Busy[lo-gap-2] >= floor {
			lo -= gap + 2
			gap = 0
			continue
		}
		break
	}
	for gap := 0; hi < len(p.Busy)-1 && gap <= 2; {
		if p.Busy[hi+1] >= floor {
			hi++
			gap = 0
			continue
		}
		if hi+gap+2 < len(p.Busy) && p.Busy[hi+gap+2] >= floor {
			hi += gap + 2
			gap = 0
			continue
		}
		break
	}
	w := Window{From: p.Start.Add(time.Duration(lo) * Bucket), To: p.Start.Add(time.Duration(hi+1) * Bucket),
		Peak: peak / Bucket.Seconds()}
	w.Load = sum(p.Busy[lo:hi+1]) / (float64(hi-lo+1) * Bucket.Seconds())
	if lo > 0 {
		w.Baseline = sum(p.Busy[:lo]) / (float64(lo) * Bucket.Seconds())
		w.HasBaseline = true
	}
	return w, true
}

func sum(xs []float64) float64 {
	s := 0.0
	for _, x := range xs {
		s += x
	}
	return s
}

// Statement is one statement shape's part in a stretch of the log.
type Statement struct {
	Fingerprint  string
	Example      *Entry
	Count        int
	Busy         float64 // statement-seconds inside the stretch
	Lock         float64
	MaxTime      float64
	RowsExamined float64
	RowsSent     float64
	Accounts     map[string]int
	// Before is the statement-seconds the same shape took in the stretch
	// before the window, per minute of it; Inside the same inside.
	BeforeRate, InsideRate float64
}

// Statements ranks the statement shapes by the slow time they took inside
// [from, to), and says how much of it they took before from.
func (l *Log) Statements(from, to, baseFrom time.Time) []*Statement {
	by := map[string]*Statement{}
	var before = map[string]float64{}
	for _, e := range l.Entries {
		in := overlap(e.Start, e.End, from, to)
		if b := overlap(e.Start, e.End, baseFrom, from); b > 0 {
			before[e.Fingerprint()] += b
		}
		if in <= 0 && !(e.QueryTime == 0 && !e.End.Before(from) && e.End.Before(to)) {
			continue
		}
		s := by[e.Fingerprint()]
		if s == nil {
			s = &Statement{Fingerprint: e.Fingerprint(), Example: e, Accounts: map[string]int{}}
			by[e.Fingerprint()] = s
		}
		s.Count++
		s.Busy += in
		if e.QueryTime > 0 {
			s.Lock += in * math.Min(1, e.LockTime/e.QueryTime)
		}
		if e.QueryTime > s.MaxTime {
			s.MaxTime, s.Example = e.QueryTime, e
		}
		s.RowsExamined += e.RowsExamined
		s.RowsSent += e.RowsSent
		s.Accounts[e.User+"@"+e.Host]++
	}
	inside := to.Sub(from).Minutes()
	base := from.Sub(baseFrom).Minutes()
	var out []*Statement
	for fp, s := range by {
		if inside > 0 {
			s.InsideRate = s.Busy / inside
		}
		if base > 0 {
			s.BeforeRate = before[fp] / base
		}
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Busy > out[j].Busy })
	return out
}

func overlap(s, e, from, to time.Time) float64 {
	if s.Before(from) {
		s = from
	}
	if e.After(to) {
		e = to
	}
	if !e.After(s) {
		return 0
	}
	return e.Sub(s).Seconds()
}

// Describe says what a statement did inside the window, in one line.
func (l *Log) Describe(s *Statement, w Window, share float64) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d run(s), %.0f%% of the slow time between %s and %s", s.Count, share*100,
		l.Local(w.From), clockOnly(l.Local(w.To)))
	if s.Count > 0 {
		fmt.Fprintf(&b, ", avg %.1f s, max %.1f s", s.Busy/float64(s.Count), s.MaxTime)
	}
	if s.Busy > 0 && s.Lock/s.Busy >= 0.1 {
		fmt.Fprintf(&b, ", %.0f%% of it waiting for locks", 100*s.Lock/s.Busy)
	}
	if s.Count > 0 {
		fmt.Fprintf(&b, ", rows examined/sent %s/%s per run", human(s.RowsExamined/float64(s.Count)), human(s.RowsSent/float64(s.Count)))
	}
	if w.HasBaseline {
		switch {
		case s.BeforeRate == 0:
			b.WriteString(", not in the log before the window")
		case s.InsideRate > 4*s.BeforeRate:
			fmt.Fprintf(&b, ", %.0f× its load before the window", s.InsideRate/s.BeforeRate)
		}
	}
	if acc := topAccounts(s.Accounts, 2); acc != "" {
		b.WriteString(", from " + acc)
	}
	if e := s.Example; e != nil {
		q := strings.Join(strings.Fields(e.Query), " ")
		if len(q) > 300 {
			q = q[:300] + "…"
		}
		b.WriteString(" -- " + q)
	}
	return b.String()
}

func clockOnly(s string) string {
	if i := strings.Index(s, " "); i > 0 {
		return s[i+1:]
	}
	return s
}

func human(f float64) string {
	switch {
	case f >= 1e6:
		return fmt.Sprintf("%.1fM", f/1e6)
	case f >= 1e4:
		return fmt.Sprintf("%.0fk", f/1e3)
	}
	return fmt.Sprintf("%.0f", f)
}

func topAccounts(m map[string]int, n int) string {
	type kv struct {
		k string
		v int
	}
	var all []kv
	for k, v := range m {
		all = append(all, kv{k, v})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].v > all[j].v || (all[i].v == all[j].v && all[i].k < all[j].k) })
	var out []string
	for i, x := range all {
		if i == n {
			out = append(out, fmt.Sprintf("and %d more", len(all)-n))
			break
		}
		out = append(out, x.k)
	}
	return strings.Join(out, ", ")
}
