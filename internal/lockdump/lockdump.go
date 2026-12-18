// Package lockdump reads InnoDB's transaction and lock dumps -- the
// deadlocks innodb_print_all_deadlocks writes to the error log, the
// TRANSACTIONS section of SHOW ENGINE INNODB STATUS, the lock monitor -- and
// says what they show: which transactions waited for which record locks,
// which of them formed deadlock cycles, over which indexes, running which
// statements.
//
// The dumps reach ASH in every state. A whole error log has them under dated
// headers ("*** (1) TRANSACTION:"); a fragment someone pasted or grepped out
// often keeps only the continuation lines -- TRANSACTION, MySQL thread id,
// the statement, RECORD LOCKS -- with every dated line gone. Both are read
// the same way: the record locks themselves say who holds what and who
// waits, so a deadlock is found as a cycle in them rather than taken from a
// header that may not be there.
package lockdump

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"ash/internal/sessions"
)

// Trx is one transaction in a dump.
type Trx struct {
	ID       string
	Active   float64 // seconds
	Doing    string  // "starting index read", "fetching rows", ...
	LockWait bool
	RowLocks int
	Thread   string
	Host     string
	User     string
	Query    string
	Locks    []Lock
	File     string
	Line     int // 1-based line of the TRANSACTION line
	// Rolled is set when a deadlock report says InnoDB rolled this
	// transaction back.
	Rolled bool
	group  int
}

// Lock is one RECORD LOCKS entry: a set of record locks on one page of one
// index.
type Lock struct {
	Table, Index string
	Space, Page  string
	Mode         string // X, S, IX, ...
	// RecOnly is "locks rec but not gap"; Gap is "locks gap before rec";
	// Insert is "insert intention". None of them is a next-key lock.
	RecOnly, Gap, Insert bool
	Waiting              bool
	Heaps                []int
}

// Kind says what sort of record lock it is, in the words of the manual.
func (l Lock) Kind() string {
	switch {
	case l.Insert:
		return "insert-intention"
	case l.Gap:
		return "gap"
	case l.RecOnly:
		return "record"
	}
	return "next-key"
}

// Deadlock is a cycle of two transactions, each waiting for a record the
// other holds.
type Deadlock struct {
	A, B *Trx
	// WaitA is the lock A waits for (B holds it), WaitB the one B waits for.
	WaitA, WaitB Lock
}

// CrossIndex reports whether the two waits are on different indexes of the
// same table: the transactions take the same rows in opposite orders, one
// through a secondary index and then the primary key, the other the other
// way round.
func (d Deadlock) CrossIndex() bool {
	return d.WaitA.Table == d.WaitB.Table && d.WaitA.Index != d.WaitB.Index
}

// SameStatement reports whether both transactions ran the same statement,
// literals aside.
func (d Deadlock) SameStatement() bool {
	return d.A.Query != "" && sessions.Fingerprint(d.A.Query) == sessions.Fingerprint(d.B.Query)
}

// LockingRead reports whether both statements are locking reads (SELECT
// ... FOR UPDATE / FOR SHARE / LOCK IN SHARE MODE).
func (d Deadlock) LockingRead() bool { return lockingRead(d.A.Query) && lockingRead(d.B.Query) }

var lockingReadRe = regexp.MustCompile(`(?is)^\s*(\(\s*)?select\b.*\b(for\s+update|for\s+share|lock\s+in\s+share\s+mode)\b`)

func lockingRead(q string) bool { return lockingReadRe.MatchString(q) }

// Dump is everything read from one file's dumps.
type Dump struct {
	File      string
	Trx       []*Trx
	Deadlocks []Deadlock
	// Reported counts the deadlocks the text itself announced ("WE ROLL
	// BACK"), which a dump without headers does not.
	Reported int
}

var (
	trxRe = regexp.MustCompile(`^(?:---)?TRANSACTION (\d+), ACTIVE (?:\(PREPARED\) )?(\d+)(?: sec)?\s*(.*)$`)
	// A session with no transaction open: what follows it is not a
	// transaction's.
	idleTrxRe = regexp.MustCompile(`^(?:---)?TRANSACTION \d+, not started`)
	waitRe    = regexp.MustCompile(`^LOCK WAIT (\d+) lock struct\(s\), heap size \d+(?:, (\d+) row lock\(s\))?`)
	rowsRe    = regexp.MustCompile(`(\d+) row lock\(s\)`)
	threadRe  = regexp.MustCompile(`^MySQL thread id (\d+), OS thread handle \S+, query id \d+\s*(.*)$`)
	recRe     = regexp.MustCompile("^RECORD LOCKS space id (\\d+) page no (\\d+) n bits \\d+ index (\\S+) of table (\\S+) trx id \\S+ lock[_ ]mode (\\S+)(.*)$")
	heapRe    = regexp.MustCompile(`^Record lock, heap no (\d+)`)
	// A dated line from the error log, which ends whatever came before it.
	datedRe   = regexp.MustCompile(`^\d{4}-\d\d-\d\d[T ]\d\d:\d\d:\d\d|^\d{6}\s+\d{1,2}:\d\d:\d\d`)
	holdsRe   = regexp.MustCompile(`\*\*\* \(\d+\) HOLDS THE LOCK`)
	waitsRe   = regexp.MustCompile(`\*\*\* \(\d+\) WAITING FOR THIS LOCK`)
	rollRe    = regexp.MustCompile(`\*\*\* WE ROLL BACK TRANSACTION \((\d+)\)`)
	newDLRe   = regexp.MustCompile(`(?i)deadlock detected|LATEST DETECTED DEADLOCK|\*\*\* \(1\) TRANSACTION`)
	endQuery  = regexp.MustCompile(`^(RECORD LOCKS|TABLE LOCK|TRANSACTION|---|\*\*\*|Trx read view|Trx #rec|------|LOCK WAIT|MySQL thread id)`)
	tableLock = regexp.MustCompile(`^TABLE LOCK table`)
)

// Looks reports whether lines hold InnoDB transaction dumps: transactions
// with their threads and record locks. Two of each is enough.
func Looks(lines []string) bool {
	trx, rec, thr := 0, 0, 0
	for _, ln := range lines {
		ln = stripPrefix(ln)
		switch {
		case trxRe.MatchString(ln):
			trx++
		case recRe.MatchString(ln):
			rec++
		case threadRe.MatchString(ln):
			thr++
		}
	}
	return trx >= 2 && rec >= 2 && thr >= 1
}

// stripPrefix drops what 8.0 puts before a deadlock header on a dated line,
// so "2026-... [Note] [MY-012469] [InnoDB] *** (1) TRANSACTION:" reads as
// its message.
func stripPrefix(ln string) string {
	if i := strings.Index(ln, "[InnoDB] "); i >= 0 && datedRe.MatchString(ln) {
		return ln[i+len("[InnoDB] "):]
	}
	return ln
}

// Parse reads the dumps in lines.
func Parse(file string, lines []string) *Dump {
	d := &Dump{File: file}
	var cur *Trx
	var curLock *Lock
	inQuery := false
	nextWaiting := false
	group := 0
	slot := map[string]*Trx{} // "(1)" -> transaction, within one report
	closeLock := func() {
		if cur != nil && curLock != nil {
			cur.Locks = append(cur.Locks, *curLock)
		}
		curLock = nil
	}
	for i, raw := range lines {
		ln := stripPrefix(raw)
		t := strings.TrimSpace(ln)
		switch {
		case newDLRe.MatchString(ln) && !trxRe.MatchString(t):
			if strings.Contains(ln, "*** (1) TRANSACTION") {
				group++
				slot = map[string]*Trx{}
			} else if !strings.Contains(ln, "*** (") {
				group++
				slot = map[string]*Trx{}
			}
			nextWaiting = false
			inQuery = false
			continue
		case holdsRe.MatchString(ln):
			closeLock()
			nextWaiting, inQuery = false, false
			continue
		case waitsRe.MatchString(ln):
			closeLock()
			nextWaiting, inQuery = true, false
			continue
		case rollRe.MatchString(ln):
			closeLock()
			d.Reported++
			if tx, ok := slot[rollRe.FindStringSubmatch(ln)[1]]; ok {
				tx.Rolled = true
			}
			inQuery = false
			continue
		}
		if idleTrxRe.MatchString(t) {
			closeLock()
			cur, inQuery, nextWaiting = nil, false, false
			continue
		}
		if m := trxRe.FindStringSubmatch(t); m != nil {
			closeLock()
			active, _ := strconv.ParseFloat(m[2], 64)
			cur = &Trx{ID: m[1], Active: active, Doing: strings.TrimSpace(m[3]), File: file, Line: i + 1, group: group}
			d.Trx = append(d.Trx, cur)
			slot[fmt.Sprintf("%d", countInGroup(d.Trx, group))] = cur
			inQuery, nextWaiting = false, false
			continue
		}
		if cur == nil {
			continue
		}
		if m := waitRe.FindStringSubmatch(t); m != nil {
			cur.LockWait = true
		}
		if m := rowsRe.FindStringSubmatch(t); m != nil && strings.Contains(t, "lock struct") {
			cur.RowLocks, _ = strconv.Atoi(m[1])
		}
		if m := threadRe.FindStringSubmatch(t); m != nil {
			cur.Thread = m[1]
			f := strings.Fields(m[2])
			// "<host> <user> <state...>", or "localhost <user>", or only a
			// state when the client is internal.
			if len(f) >= 2 && looksHost(f[0]) {
				cur.Host, cur.User = f[0], f[1]
			}
			inQuery = true
			continue
		}
		if m := recRe.FindStringSubmatch(t); m != nil {
			closeLock()
			inQuery = false
			rest := m[6]
			curLock = &Lock{Space: m[1], Page: m[2], Index: m[3], Table: m[4], Mode: m[5],
				RecOnly: strings.Contains(rest, "rec but not gap"), Gap: strings.Contains(rest, "gap before rec"),
				Insert:  strings.Contains(rest, "insert intention"),
				Waiting: strings.Contains(rest, "waiting") || nextWaiting}
			continue
		}
		if m := heapRe.FindStringSubmatch(t); m != nil && curLock != nil {
			h, _ := strconv.Atoi(m[1])
			curLock.Heaps = append(curLock.Heaps, h)
			continue
		}
		if tableLock.MatchString(t) {
			closeLock()
			inQuery = false
			continue
		}
		if inQuery {
			if t == "" || endQuery.MatchString(t) || datedRe.MatchString(raw) {
				inQuery = false
				continue
			}
			if cur.Query != "" {
				cur.Query += " "
			}
			cur.Query += t
		}
	}
	closeLock()
	d.Deadlocks = cycles(d.Trx)
	return d
}

func countInGroup(ts []*Trx, g int) int {
	n := 0
	for _, t := range ts {
		if t.group == g {
			n++
		}
	}
	return n
}

var hostRe = regexp.MustCompile(`^(localhost|[0-9a-fA-F.:]+|[A-Za-z0-9][A-Za-z0-9.-]*\.[A-Za-z]{2,})$`)

func looksHost(s string) bool { return hostRe.MatchString(s) }

// maxPairs bounds the cycle search on a log holding thousands of
// transactions: cycles are looked for between near neighbours, which is
// where a deadlock report or a lock-monitor snapshot puts them.
const neighbourhood = 8

// cycles finds pairs of transactions each waiting for a record the other
// holds. A record is identified by space, page and heap number; when the
// dump lists no records, by the page alone.
func cycles(ts []*Trx) []Deadlock {
	var out []Deadlock
	for i, a := range ts {
		for j := i + 1; j < len(ts) && j <= i+neighbourhood; j++ {
			b := ts[j]
			if a.ID == b.ID {
				continue
			}
			wa, ok1 := waitsOn(a, b)
			wb, ok2 := waitsOn(b, a)
			if ok1 && ok2 {
				out = append(out, Deadlock{A: a, B: b, WaitA: wa, WaitB: wb})
			}
		}
	}
	return out
}

// waitsOn returns the lock a waits for that b holds.
func waitsOn(a, b *Trx) (Lock, bool) {
	for _, w := range a.Locks {
		if !w.Waiting {
			continue
		}
		for _, h := range b.Locks {
			if h.Waiting || h.Space != w.Space || h.Page != w.Page || h.Index != w.Index {
				continue
			}
			if len(w.Heaps) == 0 || len(h.Heaps) == 0 || overlap(w.Heaps, h.Heaps) {
				return w, true
			}
		}
	}
	return Lock{}, false
}

func overlap(a, b []int) bool {
	set := map[int]bool{}
	for _, x := range a {
		set[x] = true
	}
	for _, x := range b {
		if set[x] {
			return true
		}
	}
	return false
}

// Merge joins the dumps of several files into one.
func Merge(ds []*Dump) *Dump {
	if len(ds) == 1 {
		return ds[0]
	}
	out := &Dump{}
	for _, d := range ds {
		out.Trx = append(out.Trx, d.Trx...)
		out.Deadlocks = append(out.Deadlocks, d.Deadlocks...)
		out.Reported += d.Reported
	}
	return out
}

// Measures are a dump's figures, each with the transactions it is about.
type Measure struct {
	Value   float64
	Culprit string
	File    string
	Line    int
}

// Keys are the measures a dump provides, with what each means.
var Keys = map[string]string{
	"transactions":           "transactions in the dumps",
	"lock_waits":             "transactions waiting for a record lock",
	"deadlocks":              "deadlocks: cycles of two transactions each waiting for a record the other holds, or reported as such",
	"cross_index_share":      "share of the deadlocks whose two waits are on different indexes of one table: the same rows locked in opposite orders",
	"same_statement_share":   "share of the deadlocks between two copies of one statement, literals aside",
	"locking_read_share":     "share of the deadlocks between locking reads (SELECT ... FOR UPDATE / FOR SHARE)",
	"next_key_wait_share":    "share of the record-lock waits on next-key or gap locks rather than single records",
	"insert_intention_waits": "record-lock waits for an insert intention: inserts into a gap another transaction locked",
	"hot_table_share":        "share of the record-lock waits on the most waited-for table",
	"longest_active_s":       "the longest any dumped transaction had been active",
}

// Measures computes every measure.
func (d *Dump) Measures() map[string]Measure {
	out := map[string]Measure{}
	out["transactions"] = Measure{Value: float64(len(d.Trx))}
	var waits []Lock
	var waiters []*Trx
	longest := (*Trx)(nil)
	for _, t := range d.Trx {
		if longest == nil || t.Active > longest.Active {
			longest = t
		}
		for _, l := range t.Locks {
			if l.Waiting {
				waits = append(waits, l)
				waiters = append(waiters, t)
				break
			}
		}
	}
	out["lock_waits"] = Measure{Value: float64(len(waiters))}
	if len(waiters) > 0 {
		out["lock_waits"] = Measure{Value: float64(len(waiters)), Culprit: describeTrx(waiters[0], ""), File: waiters[0].File, Line: waiters[0].Line}
	}
	if longest != nil {
		out["longest_active_s"] = Measure{Value: longest.Active, Culprit: describeTrx(longest, ""), File: longest.File, Line: longest.Line}
	} else {
		out["longest_active_s"] = Measure{}
	}

	n := len(d.Deadlocks)
	dl := float64(n)
	if r := float64(d.Reported); r > dl {
		dl = r
	}
	m := Measure{Value: dl}
	if n > 0 {
		m.Culprit, m.File, m.Line = d.describeDeadlocks(), d.Deadlocks[0].A.File, d.Deadlocks[0].A.Line
	}
	out["deadlocks"] = m
	share := func(f func(Deadlock) bool) Measure {
		if n == 0 {
			return Measure{}
		}
		k := 0
		var first *Deadlock
		for i := range d.Deadlocks {
			if f(d.Deadlocks[i]) {
				k++
				if first == nil {
					first = &d.Deadlocks[i]
				}
			}
		}
		// The deadlocks measure names them; naming the first again under
		// each share would only repeat it.
		return Measure{Value: float64(k) / float64(n)}
	}
	out["cross_index_share"] = share(Deadlock.CrossIndex)
	out["same_statement_share"] = share(Deadlock.SameStatement)
	out["locking_read_share"] = share(Deadlock.LockingRead)

	nk, ins := 0, 0
	tables := map[string]int{}
	for _, w := range waits {
		switch w.Kind() {
		case "next-key", "gap":
			nk++
		case "insert-intention":
			ins++
		}
		tables[w.Table]++
	}
	if len(waits) > 0 {
		out["next_key_wait_share"] = Measure{Value: float64(nk) / float64(len(waits))}
		top, topN := "", 0
		for t, c := range tables {
			if c > topN || (c == topN && t < top) {
				top, topN = t, c
			}
		}
		m := Measure{Value: float64(topN) / float64(len(waits)),
			Culprit: fmt.Sprintf("%d of %d record-lock waits are on %s", topN, len(waits), top)}
		for i, w := range waits {
			if w.Table == top {
				m.File, m.Line = waiters[i].File, waiters[i].Line
				break
			}
		}
		out["hot_table_share"] = m
	} else {
		out["next_key_wait_share"] = Measure{}
		out["hot_table_share"] = Measure{}
	}
	out["insert_intention_waits"] = Measure{Value: float64(ins)}
	return out
}

// describeDeadlocks sums up the deadlocks: how many, on which tables and
// indexes, and the statement most of them ran.
func (d *Dump) describeDeadlocks() string {
	byShape := map[string]int{}
	var order []string
	example := map[string]Deadlock{}
	for _, dl := range d.Deadlocks {
		k := shape(dl)
		if byShape[k] == 0 {
			order = append(order, k)
			example[k] = dl
		}
		byShape[k]++
	}
	sort.SliceStable(order, func(i, j int) bool { return byShape[order[i]] > byShape[order[j]] })
	top := order[0]
	s := fmt.Sprintf("%d deadlock(s)", len(d.Deadlocks))
	if len(order) > 1 {
		s += fmt.Sprintf(", %d of them", byShape[top])
	}
	return s + ": " + describeDeadlock(example[top])
}

func shape(d Deadlock) string {
	a, b := d.WaitA.Index, d.WaitB.Index
	if a > b {
		a, b = b, a
	}
	return d.WaitA.Table + " " + a + " " + b + " " + sessions.Fingerprint(d.A.Query)
}

// describeDeadlock says who held and waited for what, and what they ran.
func describeDeadlock(d Deadlock) string {
	var b strings.Builder
	fmt.Fprintf(&b, "on %s, transaction %s%s waits for a %s lock on index %s held by transaction %s%s, which waits for a %s lock on index %s",
		d.WaitA.Table, d.A.ID, who(d.A), d.WaitA.Kind(), d.WaitA.Index, d.B.ID, who(d.B), d.WaitB.Kind(), d.WaitB.Index)
	switch {
	case d.SameStatement():
		b.WriteString("; both run -- " + oneLine(d.A.Query, 260))
	default:
		if d.A.Query != "" {
			b.WriteString("; one runs -- " + oneLine(d.A.Query, 160))
		}
		if d.B.Query != "" {
			b.WriteString("; the other -- " + oneLine(d.B.Query, 160))
		}
	}
	return b.String()
}

func who(t *Trx) string {
	if t.Thread == "" {
		return ""
	}
	s := " (thread " + t.Thread
	if t.User != "" {
		s += " " + t.User
		if t.Host != "" {
			s += "@" + t.Host
		}
	}
	return s + ")"
}

func describeTrx(t *Trx, why string) string {
	s := "transaction " + t.ID + who(t) + fmt.Sprintf(", active %.0f s", t.Active)
	if t.Doing != "" {
		s += " (" + t.Doing + ")"
	}
	if why != "" {
		s += ", " + why
	}
	if t.Query != "" {
		s += " -- " + oneLine(t.Query, 260)
	}
	return s
}

var spaces = regexp.MustCompile(`\s+`)

func oneLine(q string, max int) string {
	q = strings.TrimSpace(spaces.ReplaceAllString(q, " "))
	if len(q) > max {
		q = q[:max] + "…"
	}
	return q
}
