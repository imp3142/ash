// Package queries identifies the statements a capture shows, wherever it
// shows them -- the processlist's Info, the statements InnoDB prints beside
// its transactions and deadlocks, a slow query log -- and joins every sight
// of one statement (literals removed) into one entry.
//
// An entry says two things. What the text is: a DDL and which kind, an
// UPDATE with no WHERE, a locking read, a logical dump's table scan, the
// shapes the manual warns about (see Traits). And how it ran: how many of
// the sampled threads it occupied, how long one copy ran, in which thread
// states, whether it waited on locks or was rolled back in a deadlock, how
// slow it was. The measures are read off the entries and are generic -- a
// share, an age, a count -- so a classifier can judge them on any server;
// the entry itself is the evidence that names the statement.
package queries

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"ash/internal/lockdump"
	"ash/internal/sessions"
	"ash/internal/slowlog"
)

// Sight is one place a statement was seen.
type Sight struct {
	Source string // processlist, innodb, slowlog
	File   string
	Line   int
	At     time.Time
}

// Query is one distinct statement and everything seen of it.
type Query struct {
	Fingerprint string
	Text        string // the longest example seen
	Traits      Traits

	// From the processlist.
	Samples   int     // thread-samples running it (application threads)
	Applier   int     // thread-samples of a replication or wsrep applier running it
	Snapshots int     // snapshots it was running in
	Peak      int     // copies running at once, at most
	MaxAge    float64 // the longest one copy had run, seconds
	States    map[string]int
	Accounts  map[string]int
	Waiting   int // thread-samples spent waiting for a lock (metadata, table, user, global)
	Killed    int // thread-samples in Command Killed: rolling back

	// From InnoDB's transaction dumps.
	Transactions int     // transactions seen running it
	LockWaits    int     // ... of them waiting for a record lock
	Deadlocks    int     // deadlocks it took part in
	TrxMaxAge    float64 // the oldest such transaction, seconds

	// From a slow log.
	Slow         int
	SlowTime     float64
	SlowMax      float64
	LockTime     float64
	RowsExamined float64
	RowsSent     float64

	First, Longest Sight
	snaps          map[int]bool
}

// Sources lists where the statement was seen.
func (q *Query) Sources() []string {
	var s []string
	if q.Samples+q.Applier > 0 {
		s = append(s, "processlist")
	}
	if q.Transactions > 0 {
		s = append(s, "innodb")
	}
	if q.Slow > 0 {
		s = append(s, "slowlog")
	}
	return s
}

// Catalog is every statement of a capture.
type Catalog struct {
	Queries []*Query
	// Snapshots is how many processlist snapshots were read; Active the
	// application thread-samples running a statement, Identified those of
	// them whose statement text was there to read.
	Snapshots  int
	Active     int
	Identified int
	HaveSlow   bool
	HaveInnoDB bool
	// ddlSnaps are the snapshots a DDL was running in, with the sessions
	// waiting for a metadata lock at the time.
	ddlSnaps   map[int]int
	killedPeak int
	killedAge  float64
	killedAt   Sight
	killedText string
	by         map[string]*Query
}

// Input is what a catalog is built from; any part may be missing.
type Input struct {
	Sessions *sessions.Model
	Dumps    []*lockdump.Dump
	Slow     *slowlog.Log
}

var (
	mdlWait   = regexp.MustCompile(`(?i)waiting for .*(metadata|table level|global read|commit|backup|user (level )?) ?lock|waiting for table flush`)
	runningRe = regexp.MustCompile(`(?i)^(Query|Execute)$`)
)

// Build reads every source into a catalog.
func Build(in Input) *Catalog {
	c := &Catalog{by: map[string]*Query{}, ddlSnaps: map[int]int{}}
	if in.Sessions != nil {
		c.readSessions(in.Sessions)
	}
	for _, d := range in.Dumps {
		if d != nil {
			c.HaveInnoDB = true
			c.readDump(d)
		}
	}
	if in.Slow != nil && len(in.Slow.Entries) > 0 {
		c.HaveSlow = true
		c.readSlow(in.Slow)
	}
	for _, q := range c.by {
		c.Queries = append(c.Queries, q)
	}
	sort.SliceStable(c.Queries, func(i, j int) bool {
		a, b := c.Queries[i], c.Queries[j]
		if a.Samples+a.Applier != b.Samples+b.Applier {
			return a.Samples+a.Applier > b.Samples+b.Applier
		}
		if a.SlowTime != b.SlowTime {
			return a.SlowTime > b.SlowTime
		}
		return a.Fingerprint < b.Fingerprint
	})
	return c
}

// entry finds or makes the statement's entry.
func (c *Catalog) entry(text string, at Sight) *Query {
	fp := sessions.Fingerprint(text)
	if fp == "" {
		return nil
	}
	q := c.by[fp]
	if q == nil {
		q = &Query{Fingerprint: fp, Text: text, States: map[string]int{}, Accounts: map[string]int{},
			First: at, Longest: at, snaps: map[int]bool{}}
		q.Traits = Analyze(text, len(text) >= 4096)
		c.by[fp] = q
	}
	if len(text) > len(q.Text) {
		q.Text = text
		q.Traits = Analyze(text, len(text) >= 4096)
	}
	return q
}

func (c *Catalog) readSessions(m *sessions.Model) {
	c.Snapshots = len(m.Snapshots)
	for i, snap := range m.Snapshots {
		ddlRunning, mdlWaiters := false, 0
		killed := 0
		counts := map[*Query]int{}
		var oldestKilled *sessions.Session
		for _, s := range snap.Sessions {
			if s.Own {
				continue
			}
			if strings.EqualFold(s.Command, "Killed") && !s.System {
				killed++
				if oldestKilled == nil || s.Time > oldestKilled.Time {
					oldestKilled = s
				}
			}
			app := !s.System
			if app && !runningRe.MatchString(s.Command) && !strings.EqualFold(s.Command, "Killed") {
				continue
			}
			waiting := mdlWait.MatchString(s.State)
			if app && waiting && strings.Contains(strings.ToLower(s.State), "metadata") {
				mdlWaiters++
			}
			if app {
				c.Active++
			}
			if strings.TrimSpace(s.Info) == "" || strings.EqualFold(s.Info, "NULL") {
				continue
			}
			if app {
				c.Identified++
			}
			at := Sight{Source: "processlist", File: s.File, Line: s.Line, At: snap.Time}
			q := c.entry(s.Info, at)
			if q == nil {
				continue
			}
			if app {
				q.Samples++
				counts[q]++
				q.Accounts[s.User+"@"+hostOnly(s.Host)]++
			} else {
				q.Applier++
			}
			q.snaps[i] = true
			if st := strings.TrimSpace(s.State); st != "" {
				q.States[st]++
			}
			if waiting {
				q.Waiting++
			}
			if strings.EqualFold(s.Command, "Killed") {
				q.Killed++
			}
			if s.Time > q.MaxAge {
				q.MaxAge, q.Longest = s.Time, at
			}
			if q.Traits.DDL != "" && !waiting {
				ddlRunning = true
			}
		}
		for q, n := range counts {
			if n > q.Peak {
				q.Peak = n
			}
		}
		if ddlRunning {
			c.ddlSnaps[i] = mdlWaiters
		}
		if killed > c.killedPeak {
			c.killedPeak = killed
		}
		if oldestKilled != nil && oldestKilled.Time >= c.killedAge {
			c.killedAge = oldestKilled.Time
			c.killedAt = Sight{Source: "processlist", File: oldestKilled.File, Line: oldestKilled.Line, At: snap.Time}
			c.killedText = describeSession(oldestKilled)
		}
	}
	for _, q := range c.by {
		q.Snapshots = len(q.snaps)
	}
}

func (c *Catalog) readDump(d *lockdump.Dump) {
	inDeadlock := map[*lockdump.Trx]int{}
	for _, dl := range d.Deadlocks {
		inDeadlock[dl.A]++
		inDeadlock[dl.B]++
	}
	for _, t := range d.Trx {
		if strings.TrimSpace(t.Query) == "" {
			continue
		}
		q := c.entry(t.Query, Sight{Source: "innodb", File: t.File, Line: t.Line})
		if q == nil {
			continue
		}
		q.Transactions++
		if t.LockWait {
			q.LockWaits++
		}
		q.Deadlocks += inDeadlock[t]
		if t.Active > q.TrxMaxAge {
			q.TrxMaxAge = t.Active
		}
	}
}

func (c *Catalog) readSlow(l *slowlog.Log) {
	for _, e := range l.Entries {
		if strings.TrimSpace(e.Query) == "" {
			continue
		}
		q := c.entry(e.Query, Sight{Source: "slowlog", File: l.File, Line: e.Line, At: e.End})
		if q == nil {
			continue
		}
		q.Slow++
		q.SlowTime += e.QueryTime
		q.LockTime += e.LockTime
		q.RowsExamined += e.RowsExamined
		q.RowsSent += e.RowsSent
		if e.QueryTime > q.SlowMax {
			q.SlowMax = e.QueryTime
		}
		if e.User != "" {
			q.Accounts[e.User+"@"+hostOnly(e.Host)]++
		}
	}
}

// Flags are what is worth an engineer's attention about the statement:
// its traits, and how it ran.
func (c *Catalog) Flags(q *Query) []string {
	f := q.Traits.Flags()
	add := func(ok bool, s string) {
		if ok {
			f = append(f, s)
		}
	}
	add(q.Traits.DDL != "" && q.Samples+q.Applier > q.Waiting, "ddl_running")
	add(q.Traits.DDL != "" && copying(q), "copying_table")
	add(q.Applier > 0 && q.Traits.DDL != "", "ddl_applied")
	add(q.Traits.DDL != "" && toi(q), "toi")
	add(q.Traits.Kind == "write" && (q.MaxAge >= 60 || q.SlowMax >= 60), "long_write")
	add(q.MaxAge >= 60 || q.SlowMax >= 60, "long_running")
	add(c.Active >= 20 && float64(q.Samples) >= 0.5*float64(c.Active), "dominant")
	add(q.Peak >= 10, "piles_up")
	add(q.Waiting > 0 && q.Waiting*2 >= q.Samples+q.Applier, "mostly_waiting")
	add(q.Killed > 0, "killed")
	add(q.LockWaits > 0, "row_lock_wait")
	add(q.Deadlocks > 0, "deadlock")
	add(q.Slow > 0 && q.RowsExamined/math.Max(q.RowsSent, 1) >= 1000, "examines_many")
	return f
}

// copying reports whether a schema change was seen copying rows into a new
// table: the state of an ALGORITHM=COPY rebuild, or the clause itself.
func copying(q *Query) bool {
	if q.Traits.Algorithm == "copy" {
		return true
	}
	for st := range q.States {
		if strings.Contains(strings.ToLower(st), "copy to tmp table") {
			return true
		}
	}
	return false
}

// toiState is a Galera thread running a statement in Total Order
// Isolation: the schema change every node runs at the same point, while
// the whole cluster waits for it (PXC 5.7 and 8.x spellings).
var toiState = regexp.MustCompile(`(?i)^wsrep: ?(preparing for TO isolation|TO isolation initiated|completed TO isolation|initiating (TOI|NBO) for write set|(applying|applied|committing|completed) (TOI|NBO) write set|TOI committed write set|in TO isolation)`)

func toi(q *Query) bool {
	for st := range q.States {
		if toiState.MatchString(st) {
			return true
		}
	}
	return false
}

// Describe says the statement the way an engineer wants it named.
func (c *Catalog) Describe(q *Query) string {
	var parts []string
	if q.Samples+q.Applier > 0 {
		s := fmt.Sprintf("in %d of %d snapshots", q.Snapshots, c.Snapshots)
		if q.Peak > 1 {
			s += fmt.Sprintf(", up to %d copies at once", q.Peak)
		}
		if q.MaxAge > 0 {
			s += ", one running " + dur(q.MaxAge)
		}
		if st := topState(q.States); st != "" {
			s += ", mostly \"" + st + "\""
		}
		if q.Applier > 0 && q.Samples == 0 {
			s += ", by a replication applier"
		}
		parts = append(parts, s)
	}
	if q.Transactions > 0 {
		s := fmt.Sprintf("%d InnoDB transaction(s)", q.Transactions)
		if q.LockWaits > 0 {
			s += fmt.Sprintf(", %d in lock wait", q.LockWaits)
		}
		if q.Deadlocks > 0 {
			s += fmt.Sprintf(", %d deadlock(s)", q.Deadlocks)
		}
		parts = append(parts, s)
	}
	if q.Slow > 0 {
		parts = append(parts, fmt.Sprintf("%d slow-log entries, %.1f s in all, longest %.1f s", q.Slow, q.SlowTime, q.SlowMax))
	}
	if a := topState(q.Accounts); a != "" {
		parts = append(parts, a)
	}
	return strings.Join(parts, "; ") + " -- " + oneLine(q.Text, 300)
}

func topState(m map[string]int) string {
	best, n := "", 0
	for k, v := range m {
		if v > n || (v == n && k < best) {
			best, n = k, v
		}
	}
	return best
}

func describeSession(s *sessions.Session) string {
	return fmt.Sprintf("thread %s %s@%s killed, rolling back for %s -- %s", s.ID, s.User, hostOnly(s.Host), dur(s.Time), oneLine(s.Info, 300))
}

func hostOnly(h string) string {
	if i := strings.LastIndex(h, ":"); i > 0 {
		return h[:i]
	}
	return h
}

func dur(s float64) string {
	switch {
	case s < 120:
		return fmt.Sprintf("%.0f s", s)
	case s < 7200:
		return fmt.Sprintf("%.0f min", s/60)
	case s < 2*86400:
		return fmt.Sprintf("%.1f h", s/3600)
	}
	return fmt.Sprintf("%.1f days", s/86400)
}

var spaces = regexp.MustCompile(`\s+`)

func oneLine(q string, max int) string {
	q = strings.TrimSpace(spaces.ReplaceAllString(q, " "))
	if r := []rune(q); len(r) > max {
		q = string(r[:max]) + "…"
	}
	return q
}
