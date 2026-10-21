// Package sessions joins what pt-stalk captured about each connection --
// SHOW PROCESSLIST, INNODB_TRX and performance_schema.metadata_locks -- into
// one picture per snapshot, and measures it.
//
// The counters say that something is waiting; only the sessions say who. A
// metadata-lock pile-up is twenty threads in one state and one thread,
// somewhere else in the list, holding what they want -- often a connection
// that opened a transaction and went quiet. Finding it needs the three
// captures read together: the processlist for what each thread is doing,
// INNODB_TRX for which of them hold a transaction and since when, and
// metadata_locks for who holds what and who is queued for it.
//
// Every measure is generic -- an age, a count, a share, whether the blocker
// is idle -- so a classifier can judge it on any server. The session behind
// a measure is kept beside it as a Culprit: the evidence that names the
// exact query, never something a rule matches on.
package sessions

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"ash/internal/parse"
)

// Input is one pt-stalk iteration's captures, as lines. A capture that was
// not taken is nil, and the measures that need it are left out.
type Input struct {
	Processlist      []string
	ProcesslistFile  string
	Transactions     []string
	TransactionsFile string
	// Locks is -ps-locks-transactions, which cycles several
	// performance_schema queries; only metadata_locks is read.
	Locks     []string
	LocksFile string
}

// Session is one processlist row with what it holds.
type Session struct {
	ID      string
	User    string
	Host    string
	DB      string
	Command string
	Time    float64
	State   string
	Info    string
	// System marks replication, event scheduler and daemon threads: their
	// Time is how long the thread has existed, not a statement's age.
	System bool
	// Own marks pt-stalk's own collector statements.
	Own bool
	// fp is Info's fingerprint, computed once.
	fp   string
	Trx  *Trx
	Held []MDL // granted metadata locks
	Want []MDL // pending metadata locks
	// Tables are the table handles the session holds a table-level lock on
	// (LOCK TABLES, or a non-transactional engine's own lock).
	Tables []string
	File   string
	Line   int
}

// Trx is the session's InnoDB transaction.
type Trx struct {
	ID           string
	State        string
	Age          float64 // seconds since trx_started
	WaitAge      float64 // seconds in LOCK WAIT, 0 when not waiting
	RowsModified float64
	RowsLocked   float64
	Query        string
	// From performance_schema.events_transactions_current: whether the
	// session opened it explicitly (autocommit off, or BEGIN), and its XA
	// state. Source says which capture the transaction was seen in.
	Explicit bool
	XAState  string
	Source   string
}

// MDL is one metadata lock.
type MDL struct {
	Type, Schema, Name, LockType, Duration string
}

// global is a lock that stops every write on the server: FLUSH TABLES WITH
// READ LOCK (a shared GLOBAL lock) or LOCK INSTANCE FOR BACKUP (a shared
// BACKUP LOCK), both held explicitly. Statements take these objects in
// intention modes all the time; only the shared, explicit form is a lock
// someone took on purpose.
func (m MDL) global() bool {
	return (strings.EqualFold(m.Type, "GLOBAL") || strings.EqualFold(m.Type, "BACKUP LOCK")) &&
		strings.EqualFold(m.LockType, "SHARED") && strings.EqualFold(m.Duration, "EXPLICIT")
}

// explicitTable is a table lock taken with LOCK TABLES.
func (m MDL) explicitTable() bool {
	return strings.EqualFold(m.Type, "TABLE") && strings.EqualFold(m.Duration, "EXPLICIT")
}

func (m MDL) userLock() bool { return strings.EqualFold(m.Type, "USER LEVEL LOCK") }

// Object names what the lock is on.
func (m MDL) Object() string {
	switch {
	case m.Schema != "" && m.Name != "":
		return m.Schema + "." + m.Name
	case m.Name != "":
		return m.Name
	case m.Schema != "":
		return m.Schema
	}
	return strings.ToLower(m.Type)
}

// Snapshot is the sessions at one moment.
type Snapshot struct {
	Time     time.Time
	Sessions []*Session
	HaveTrx  bool
	HaveMDL  bool
}

// Measure is one quantity at one snapshot, with the session it is about.
type Measure struct {
	Value   float64
	Culprit *Culprit
}

// Culprit is the session a measure points at, said the way an engineer
// would want it: thread, account, what it runs and for how long.
type Culprit struct {
	Text string
	File string
	Line int
	At   time.Time
}

// Model is every snapshot of a capture, in time order, and what was measured
// on each.
type Model struct {
	Snapshots []Snapshot
	Measures  []map[string]Measure
}

// Keys are the measures a model provides, with what each means. A feature
// reads one by name.
var Keys = map[string]string{
	"longest_statement_s":     "age of the oldest running application statement",
	"longest_statement_ratio": "the oldest statement's age over the next oldest distinct statement's: how far one statement stands out",
	"long_statements":         "application statements running for 60 s or more",
	"oldest_trx_s":            "age of the oldest application transaction",
	"oldest_trx_idle":         "1 when the session owning the oldest transaction is idle (Sleep)",
	"idle_in_trx":             "sessions idle (Sleep) with a transaction open",
	"idle_in_trx_max_s":       "the longest any session has sat idle with a transaction open",
	"idle_trx_age_max_s":      "age of the oldest transaction whose session is idle",
	"idle_trx_rows_modified":  "rows modified by the oldest idle transaction: what a rollback would undo",
	"mdl_waiters":             "sessions waiting for a metadata lock",
	"mdl_wait_max_s":          "the longest any session has waited for a metadata lock",
	"mdl_ddl_waiting":         "DDL statements waiting for a metadata lock",
	"mdl_queued_behind_ddl":   "other sessions waiting for a metadata lock while a DDL waits: the queue a pending DDL builds",
	"mdl_blocker_found":       "1 when the session at the root of the metadata-lock wait was identified (0.5 when inferred without metadata_locks)",
	"mdl_blocker_idle_trx":    "1 when that root blocker is an idle session holding a transaction",
	"mdl_blocker_running":     "1 when that root blocker is running a statement",
	"mdl_blocker_age_s":       "how long the root blocker has held its transaction, or run its statement",
	"flush_waiters":           "sessions waiting for a table flush",
	"flush_blocker_age_s":     "age of the oldest statement still using tables a flush waits for",
	"active_statements":       "application statements running",
	"top_query_count":         "copies of the most common statement, literals removed, running at once",
	"top_query_share":         "that statement's share of the running application statements",
	"row_lock_waiters":        "transactions in LOCK WAIT",
	"explicit_trx_oldest_s":   "age of the oldest application transaction opened explicitly (autocommit off or BEGIN), from performance_schema",
	"xa_prepared":             "XA transactions in the PREPARED state",
	"user_lock_waiters":       "sessions waiting for a user lock (GET_LOCK)",
	"user_lock_wait_max_s":    "the longest any session has waited for a user lock",
	"user_lock_blocker_found": "1 when the session holding the user lock others wait for was identified",
	"user_lock_blocker_idle":  "1 when that session is idle",
	"global_lock_held_s":      "how long the session holding a global read lock or backup lock has been in its current state",
	"global_lock_waiters":     "sessions waiting for a global read, commit or backup lock",
	"table_lock_holder_s":     "how long the session holding LOCK TABLES locks has been in its current state",
	"table_lock_waiters":      "sessions waiting for a table-level lock",
	"idle_mdl_holders":        "idle sessions holding table metadata locks inside an open transaction",
	"idle_mdl_max_s":          "the longest such a session has been idle",
	"applier_trx_oldest_s":    "age of the oldest transaction held by a replication applier thread",
	"row_lock_wait_max_s":     "the longest a transaction has been in LOCK WAIT",
}

// Build reads the iterations, in order, into a model.
func Build(its []Input) *Model {
	m := &Model{}
	for _, in := range its {
		for _, s := range snapshots(in) {
			m.Snapshots = append(m.Snapshots, s)
			m.Measures = append(m.Measures, measure(s))
		}
	}
	return m
}

// Series is one measure over the snapshots; ok is false when no snapshot
// could measure it.
func (m *Model) Series(key string) (vals []float64, times []time.Time, ok bool) {
	for i, ms := range m.Measures {
		v, has := ms[key]
		if has {
			ok = true
		}
		vals = append(vals, v.Value)
		times = append(times, m.Snapshots[i].Time)
	}
	return vals, times, ok
}

// Culprits returns the sessions behind a measure where it peaked, strongest
// first, one per distinct session.
func (m *Model) Culprits(key string, max int) []Culprit {
	type hit struct {
		v float64
		c *Culprit
	}
	var hits []hit
	for _, ms := range m.Measures {
		if v, ok := ms[key]; ok && v.Culprit != nil && v.Value > 0 {
			hits = append(hits, hit{v.Value, v.Culprit})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].v > hits[j].v })
	var out []Culprit
	seen := map[string]bool{}
	for _, h := range hits {
		// The same session in consecutive snapshots is one culprit.
		k := SessionOf(h.c.Text)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, *h.c)
		if len(out) == max {
			break
		}
	}
	return out
}

var (
	systemUser = regexp.MustCompile(`(?i)^(system user|event_scheduler)$`)
	systemCmd  = regexp.MustCompile(`(?i)^(Daemon|Binlog Dump|Binlog Dump GTID|Connect|Register Slave|Register Replica)$`)
	// pt-stalk's collector statements, which are always in the list.
	ownStmt     = regexp.MustCompile(`(?is)^\s*(show\s|select\s+sql_no_cache\s|select\s.*\bfrom\s+(performance_schema|information_schema)\.)`)
	ddlStmt     = regexp.MustCompile(`(?is)^\s*(/\*.*?\*/\s*)*(alter|drop|truncate|rename|optimize|repair|analyze|create\s+(unique\s+|fulltext\s+|spatial\s+)?index)\b`)
	mdlState    = regexp.MustCompile(`(?i)metadata lock`)
	userState   = regexp.MustCompile(`(?i)user (level )?lock`)
	globalState = regexp.MustCompile(`(?i)waiting for (global read|commit|backup) lock`)
	tableState  = regexp.MustCompile(`(?i)waiting for table level lock`)
	flushWait   = regexp.MustCompile(`(?i)waiting for table flush`)
	running     = regexp.MustCompile(`(?i)^(Query|Execute)$`)
)

// snapshots joins one iteration's captures.
func snapshots(in Input) []Snapshot {
	pl := parse.Records(in.Processlist)
	if len(pl) == 0 {
		return nil
	}
	var bySample [][]*Session
	var times []time.Time
	for _, r := range pl {
		for len(bySample) <= r.Sample {
			bySample = append(bySample, nil)
			times = append(times, time.Time{})
		}
		times[r.Sample] = r.Time
		s := &Session{File: in.ProcesslistFile, Line: r.Line}
		s.ID = field(r, "Id")
		s.User = field(r, "User")
		s.Host = field(r, "Host")
		s.DB = field(r, "db")
		s.Command = field(r, "Command")
		s.Time = num(field(r, "Time"))
		s.State = field(r, "State")
		s.Info = capText(field(r, "Info"))
		s.System = systemUser.MatchString(s.User) || systemCmd.MatchString(s.Command)
		s.Own = ownStmt.MatchString(s.Info)
		bySample[r.Sample] = append(bySample[r.Sample], s)
	}

	trx := map[int]map[string]*Trx{}
	haveTrx := in.Transactions != nil
	for _, r := range parse.Records(in.Transactions) {
		if trx[r.Sample] == nil {
			trx[r.Sample] = map[string]*Trx{}
		}
		t := &Trx{ID: field(r, "trx_id"), State: field(r, "trx_state"), Query: field(r, "trx_query"),
			RowsModified: num(field(r, "trx_rows_modified")), RowsLocked: num(field(r, "trx_rows_locked"))}
		t.Age = age(r, field(r, "trx_started"))
		if strings.EqualFold(t.State, "LOCK WAIT") {
			t.WaitAge = age(r, field(r, "trx_wait_started"))
		}
		trx[r.Sample][field(r, "trx_mysql_thread_id")] = t
	}

	// metadata_locks has no TS markers: each repeat of the query is the next
	// snapshot, in step with the processlist's.
	held := map[int]map[string][]MDL{}
	want := map[int]map[string][]MDL{}
	haveMDL := false
	tables := map[int]map[string][]string{}
	psTrx := map[int]map[string]*Trx{}
	for _, r := range parse.Records(in.Locks) {
		block := strings.ToLower(r.Block)
		pid := field(r, "processlist_id")
		switch {
		case strings.Contains(block, "table_handles"):
			if pid == "" || (field(r, "EXTERNAL_LOCK") == "" && field(r, "INTERNAL_LOCK") == "") {
				continue
			}
			if tables[r.Sample] == nil {
				tables[r.Sample] = map[string][]string{}
			}
			lock := strings.TrimSpace(field(r, "EXTERNAL_LOCK") + " " + field(r, "INTERNAL_LOCK"))
			tables[r.Sample][pid] = append(tables[r.Sample][pid],
				fmt.Sprintf("%s.%s (%s)", field(r, "OBJECT_SCHEMA"), field(r, "OBJECT_NAME"), strings.ToLower(lock)))
			continue
		case strings.Contains(block, "events_transactions_current"):
			if pid == "" || !strings.EqualFold(field(r, "STATE"), "ACTIVE") {
				continue
			}
			haveTrx = true
			if psTrx[r.Sample] == nil {
				psTrx[r.Sample] = map[string]*Trx{}
			}
			// An event still running reports its elapsed time so far, in
			// picoseconds.
			psTrx[r.Sample][pid] = &Trx{State: "ACTIVE", Age: num(field(r, "TIMER_WAIT")) / 1e12,
				Explicit: strings.EqualFold(field(r, "AUTOCOMMIT"), "NO"), XAState: field(r, "XA_STATE"),
				Source: "performance_schema"}
			continue
		case !strings.Contains(block, "metadata_locks"):
			continue
		}
		haveMDL = true
		l := MDL{Type: field(r, "OBJECT_TYPE"), Schema: field(r, "OBJECT_SCHEMA"), Name: field(r, "OBJECT_NAME"),
			LockType: field(r, "LOCK_TYPE"), Duration: field(r, "LOCK_DURATION")}
		dst := held
		if strings.EqualFold(field(r, "LOCK_STATUS"), "PENDING") {
			dst = want
		}
		if dst[r.Sample] == nil {
			dst[r.Sample] = map[string][]MDL{}
		}
		dst[r.Sample][pid] = append(dst[r.Sample][pid], l)
	}

	var out []Snapshot
	for i, ss := range bySample {
		if len(ss) == 0 {
			continue
		}
		snap := Snapshot{Time: times[i], Sessions: ss, HaveTrx: haveTrx, HaveMDL: haveMDL}
		ti := align(i, len(bySample), trx)
		mi := align(i, len(bySample), held)
		wi := align(i, len(bySample), want)
		hi := align(i, len(bySample), tables)
		pi := align(i, len(bySample), psTrx)
		for _, s := range ss {
			// InnoDB's view of the transaction is the richer one (rows,
			// lock waits); performance_schema adds whether it was opened
			// explicitly, and sees transactions InnoDB has not started yet.
			t, inno := trx[ti][s.ID]
			ps, isPS := psTrx[pi][s.ID]
			switch {
			case inno && isPS:
				cp := *t
				cp.Explicit, cp.XAState = ps.Explicit, ps.XAState
				if ps.Age > cp.Age {
					cp.Age = ps.Age
				}
				s.Trx = &cp
			case inno:
				s.Trx = t
			case isPS:
				cp := *ps
				s.Trx = &cp
			}
			s.Held = held[mi][s.ID]
			s.Want = want[wi][s.ID]
			s.Tables = tables[hi][s.ID]
		}
		out = append(out, snap)
	}
	return out
}

// align maps processlist snapshot i of n onto another capture's snapshots,
// which pt-stalk takes in the same loop but which may have one more or one
// fewer.
func align[T any](i, n int, by map[int]T) int {
	if _, ok := by[i]; ok || len(by) == 0 {
		return i
	}
	m := 0
	for k := range by {
		if k+1 > m {
			m = k + 1
		}
	}
	if n <= 1 {
		return 0
	}
	return i * (m - 1) / (n - 1)
}

func field(r parse.Record, name string) string {
	v, _ := r.Get(name)
	v = strings.TrimSpace(v)
	if v == "NULL" {
		return ""
	}
	return v
}

func num(s string) float64 {
	f, err := parse.Number(s)
	if err != nil {
		return 0
	}
	return f
}

// age is how long before the snapshot a DATETIME column was, on the
// captured host's clock (see parse.TSWall).
func age(r parse.Record, v string) float64 {
	if v == "" {
		return 0
	}
	var a float64
	if !r.Wall.IsZero() {
		when, ok := parse.DateTimeIn(v, time.UTC)
		if !ok {
			return 0
		}
		a = r.Wall.Sub(when).Seconds()
	} else if !r.Time.IsZero() {
		when, ok := parse.DateTime(v)
		if !ok {
			return 0
		}
		a = r.Time.Sub(when).Seconds()
	}
	if a < 0 {
		return 0
	}
	return a
}

// app reports whether a session is the application's: not a system thread,
// not pt-stalk.
func (s *Session) app() bool { return !s.System && !s.Own }

func (s *Session) runningStatement() bool {
	return s.app() && running.MatchString(s.Command) && s.Info != ""
}

func (s *Session) idleInTrx() bool {
	return s.app() && s.Trx != nil && strings.EqualFold(s.Command, "Sleep")
}

// waitKind says what lock a session is waiting for: "table" for a table or
// schema metadata lock, "user" for GET_LOCK, "global" for a global read,
// commit or backup lock, "" when it waits for none.
func (s *Session) waitKind() string {
	if !s.app() {
		return ""
	}
	for _, l := range s.Want {
		switch {
		case l.userLock():
			return "user"
		case strings.EqualFold(l.Type, "GLOBAL"), strings.EqualFold(l.Type, "COMMIT"), strings.EqualFold(l.Type, "BACKUP LOCK"):
			return "global"
		}
	}
	switch {
	case userState.MatchString(s.State):
		return "user"
	case globalState.MatchString(s.State):
		return "global"
	case mdlState.MatchString(s.State) || len(s.Want) > 0:
		return "table"
	}
	return ""
}

func (s *Session) waitingForMDL() bool { return s.waitKind() == "table" }

// measure computes every measure of one snapshot.
func measure(snap Snapshot) map[string]Measure {
	out := map[string]Measure{}
	at := snap.Time
	put := func(k string, v float64, s *Session, why string) {
		var c *Culprit
		if s != nil {
			c = &Culprit{Text: describe(s, why), File: s.File, Line: s.Line, At: at}
		}
		out[k] = Measure{Value: v, Culprit: c}
	}

	// Statements.
	var stmts []*Session
	for _, s := range snap.Sessions {
		if s.runningStatement() {
			stmts = append(stmts, s)
		}
	}
	sort.SliceStable(stmts, func(i, j int) bool { return stmts[i].Time > stmts[j].Time })
	put("active_statements", float64(len(stmts)), nil, "")
	long := 0
	for _, s := range stmts {
		if s.Time >= 60 {
			long++
		}
	}
	put("long_statements", float64(long), first(stmts), "")
	if len(stmts) > 0 {
		top := stmts[0]
		put("longest_statement_s", top.Time, top, "")
		next := 1.0
		fp := top.fingerprint()
		for _, s := range stmts[1:] {
			if s.fingerprint() != fp {
				if s.Time > next {
					next = s.Time
				}
				break
			}
		}
		put("longest_statement_ratio", top.Time/next, top, "")
	} else {
		put("longest_statement_s", 0, nil, "")
		put("longest_statement_ratio", 0, nil, "")
	}

	// The most common statement shape.
	counts := map[string][]*Session{}
	for _, s := range stmts {
		counts[s.fingerprint()] = append(counts[s.fingerprint()], s)
	}
	var topFP []*Session
	for _, ss := range counts {
		if len(ss) > len(topFP) || (len(ss) == len(topFP) && len(ss) > 0 && ss[0].Time > topFP[0].Time) {
			topFP = ss
		}
	}
	put("top_query_count", float64(len(topFP)), first(topFP), fmt.Sprintf("%d copies running at once", len(topFP)))
	share := 0.0
	if len(stmts) > 0 {
		share = float64(len(topFP)) / float64(len(stmts))
	}
	put("top_query_share", share, first(topFP), fmt.Sprintf("%d of %d running statements", len(topFP), len(stmts)))

	// Transactions.
	if snap.HaveTrx {
		var oldest, idleOldest *Session
		idle, idleMax := 0, 0.0
		var idleLongest *Session
		waiters, waitMax := 0, 0.0
		var waitLongest *Session
		for _, s := range snap.Sessions {
			if s.Trx == nil || !s.app() {
				continue
			}
			if oldest == nil || s.Trx.Age > oldest.Trx.Age {
				oldest = s
			}
			if s.idleInTrx() {
				idle++
				if s.Time > idleMax {
					idleMax, idleLongest = s.Time, s
				}
				if idleOldest == nil || s.Trx.Age > idleOldest.Trx.Age {
					idleOldest = s
				}
			}
			if s.Trx.WaitAge > 0 || strings.EqualFold(s.Trx.State, "LOCK WAIT") {
				waiters++
				if s.Trx.WaitAge >= waitMax {
					waitMax, waitLongest = s.Trx.WaitAge, s
				}
			}
		}
		if oldest != nil {
			put("oldest_trx_s", oldest.Trx.Age, oldest, "")
			put("oldest_trx_idle", b2f(oldest.idleInTrx()), oldest, "")
		} else {
			put("oldest_trx_s", 0, nil, "")
			put("oldest_trx_idle", 0, nil, "")
		}
		put("idle_in_trx", float64(idle), idleLongest, "")
		put("idle_in_trx_max_s", idleMax, idleLongest, "")
		if idleOldest != nil {
			put("idle_trx_age_max_s", idleOldest.Trx.Age, idleOldest, "")
			put("idle_trx_rows_modified", idleOldest.Trx.RowsModified, idleOldest, "")
		} else {
			put("idle_trx_age_max_s", 0, nil, "")
			put("idle_trx_rows_modified", 0, nil, "")
		}
		var explicit *Session
		xa := 0
		for _, s := range snap.Sessions {
			if s.Trx == nil || !s.app() {
				continue
			}
			if s.Trx.Explicit && (explicit == nil || s.Trx.Age > explicit.Trx.Age) {
				explicit = s
			}
			if strings.EqualFold(s.Trx.XAState, "PREPARED") {
				xa++
			}
		}
		if explicit != nil {
			put("explicit_trx_oldest_s", explicit.Trx.Age, explicit, "")
		} else {
			put("explicit_trx_oldest_s", 0, nil, "")
		}
		put("xa_prepared", float64(xa), nil, "")
		put("row_lock_waiters", float64(waiters), waitLongest, "")
		put("row_lock_wait_max_s", waitMax, waitLongest, "")
	}

	measureMDL(snap, put)
	measureFlush(snap, stmts, put)
	if snap.HaveMDL {
		measureLocks(snap, put)
	}
	measureApplier(snap, put)
	return out
}

func first(ss []*Session) *Session {
	if len(ss) == 0 {
		return nil
	}
	return ss[0]
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// measureMDL finds who waits for a metadata lock and who, at the root,
// holds what they wait for.
func measureMDL(snap Snapshot, put func(string, float64, *Session, string)) {
	var waiters []*Session
	waiting := map[string]bool{}
	for _, s := range snap.Sessions {
		if s.waitingForMDL() {
			waiters = append(waiters, s)
			waiting[s.ID] = true
		}
	}
	sort.SliceStable(waiters, func(i, j int) bool { return waiters[i].Time > waiters[j].Time })
	put("mdl_waiters", float64(len(waiters)), first(waiters), "")
	maxWait := 0.0
	if len(waiters) > 0 {
		maxWait = waiters[0].Time
	}
	put("mdl_wait_max_s", maxWait, first(waiters), "")

	var ddl []*Session
	for _, s := range waiters {
		if ddlStmt.MatchString(s.Info) {
			ddl = append(ddl, s)
		}
	}
	put("mdl_ddl_waiting", float64(len(ddl)), first(ddl), "")
	behind := 0
	if len(ddl) > 0 {
		behind = len(waiters) - len(ddl)
	}
	put("mdl_queued_behind_ddl", float64(behind), first(ddl), fmt.Sprintf("%d sessions queued behind it", behind))

	if len(waiters) == 0 {
		for _, k := range []string{"mdl_blocker_found", "mdl_blocker_idle_trx", "mdl_blocker_running", "mdl_blocker_age_s"} {
			put(k, 0, nil, "")
		}
		return
	}
	blocker, certain := mdlBlocker(snap, waiters, waiting)
	if blocker == nil {
		for _, k := range []string{"mdl_blocker_found", "mdl_blocker_idle_trx", "mdl_blocker_running", "mdl_blocker_age_s"} {
			put(k, 0, nil, "")
		}
		return
	}
	found := 1.0
	how := "holds the metadata lock"
	if !certain {
		found = 0.5
		how = "probably holds the metadata lock (inferred: metadata_locks was not captured)"
	}
	why := fmt.Sprintf("%s that %d session(s) wait for", how, len(waiters))
	if objs := wantedObjects(waiters); objs != "" {
		why += " on " + objs
	}
	put("mdl_blocker_found", found, blocker, why)
	put("mdl_blocker_idle_trx", b2f(blocker.idleInTrx()), blocker, why)
	put("mdl_blocker_running", b2f(blocker.runningStatement()), blocker, why)
	held := blocker.Time
	if blocker.Trx != nil && blocker.Trx.Age > held {
		held = blocker.Trx.Age
	}
	put("mdl_blocker_age_s", held, blocker, why)
}

// mdlBlocker finds the session at the root of a metadata-lock wait. With
// metadata_locks it is a session holding a lock on an object someone waits
// for, which is not itself waiting; without it, the session most likely to
// be holding one: the oldest transaction, or the longest statement, that
// began before the longest wait did.
func mdlBlocker(snap Snapshot, waiters []*Session, waiting map[string]bool) (*Session, bool) {
	better := func(a, b *Session) bool {
		if b == nil {
			return true
		}
		return holdAge(a) > holdAge(b)
	}
	if snap.HaveMDL {
		wanted := map[string]bool{}
		for _, w := range waiters {
			for _, l := range w.Want {
				wanted[l.Object()] = true
			}
		}
		var best *Session
		for _, s := range snap.Sessions {
			if waiting[s.ID] || s.Own {
				continue
			}
			for _, l := range s.Held {
				if wanted[l.Object()] && better(s, best) {
					best = s
				}
			}
		}
		if best != nil {
			return best, true
		}
	}
	longestWait := waiters[0].Time
	var best *Session
	for _, s := range snap.Sessions {
		if waiting[s.ID] || !s.app() {
			continue
		}
		if (s.Trx != nil || s.runningStatement()) && holdAge(s) >= longestWait && better(s, best) {
			best = s
		}
	}
	return best, false
}

// holdAge is how long a session has been holding what it holds: its
// transaction, or the statement it runs.
func holdAge(s *Session) float64 {
	a := 0.0
	if s.runningStatement() {
		a = s.Time
	}
	if s.Trx != nil && s.Trx.Age > a {
		a = s.Trx.Age
	}
	return a
}

func wantedObjects(waiters []*Session) string {
	seen := map[string]bool{}
	var objs []string
	for _, w := range waiters {
		for _, l := range w.Want {
			if o := l.Object(); !seen[o] {
				seen[o] = true
				objs = append(objs, o)
			}
		}
	}
	sort.Strings(objs)
	if len(objs) > 3 {
		objs = append(objs[:3], "…")
	}
	return strings.Join(objs, ", ")
}

// measureFlush finds sessions waiting for a table flush (FLUSH TABLES, a
// backup's FLUSH TABLES WITH READ LOCK) and the statement keeping the tables
// in use: the flush waits for every statement that had them open when it
// began.
func measureFlush(snap Snapshot, stmts []*Session, put func(string, float64, *Session, string)) {
	var waiters []*Session
	for _, s := range snap.Sessions {
		if !s.System && flushWait.MatchString(s.State) {
			waiters = append(waiters, s)
		}
	}
	put("flush_waiters", float64(len(waiters)), first(waiters), "")
	var blocker *Session
	for _, s := range stmts {
		if !flushWait.MatchString(s.State) && (len(waiters) == 0 || s.Time > waiters[0].Time) {
			blocker = s
			break
		}
	}
	if len(waiters) == 0 || blocker == nil {
		put("flush_blocker_age_s", 0, nil, "")
		return
	}
	put("flush_blocker_age_s", blocker.Time, blocker,
		fmt.Sprintf("keeps tables in use that %d session(s) waiting for a table flush need", len(waiters)))
}

// describe says who a session is and what it is doing, in one line.
func describe(s *Session, why string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "thread %s", s.ID)
	if s.User != "" {
		b.WriteString(" " + s.User)
		if h := hostOnly(s.Host); h != "" {
			b.WriteString("@" + h)
		}
	}
	if s.DB != "" {
		b.WriteString(" db " + s.DB)
	}
	b.WriteString(": ")
	var parts []string
	switch {
	case strings.EqualFold(s.Command, "Sleep") && s.Trx != nil:
		parts = append(parts, fmt.Sprintf("idle %s inside a transaction open %s", dur(s.Time), dur(s.Trx.Age)))
	case strings.EqualFold(s.Command, "Sleep"):
		parts = append(parts, "idle "+dur(s.Time))
	default:
		p := s.Command + " for " + dur(s.Time)
		if s.State != "" {
			p += fmt.Sprintf(" (%s)", s.State)
		}
		parts = append(parts, p)
		if s.Trx != nil && s.Trx.Age > s.Time+1 {
			parts = append(parts, "in a transaction open "+dur(s.Trx.Age))
		}
	}
	if s.Trx != nil && s.Trx.Explicit && !strings.EqualFold(s.Command, "Sleep") {
		parts = append(parts, "explicit transaction")
	}
	if s.Trx != nil && s.Trx.XAState != "" {
		parts = append(parts, "XA "+s.Trx.XAState)
	}
	// A running statement always has its tables' handles locked; an idle
	// session still holding them is the one worth naming.
	if len(s.Tables) > 0 && strings.EqualFold(s.Command, "Sleep") {
		parts = append(parts, "table locks on "+strings.Join(dedupe(s.Tables), ", "))
	}
	if s.Trx != nil && s.Trx.RowsModified > 0 {
		parts = append(parts, fmt.Sprintf("%.0f rows modified", s.Trx.RowsModified))
	}
	if why != "" {
		parts = append(parts, why)
	}
	b.WriteString(strings.Join(parts, ", "))
	q := s.Info
	if q == "" && s.Trx != nil {
		q = s.Trx.Query
	}
	if q != "" {
		b.WriteString(" -- " + oneLine(q, 300))
	}
	return b.String()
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
	case s < 2*3600:
		return fmt.Sprintf("%.0f min", s/60)
	case s < 2*86400:
		return fmt.Sprintf("%.1f h", s/3600)
	}
	return fmt.Sprintf("%.1f days", s/86400)
}

var spaces = regexp.MustCompile(`\s+`)

func oneLine(q string, max int) string {
	q = strings.TrimSpace(spaces.ReplaceAllString(q, " "))
	if len(q) > max {
		q = q[:max] + "…"
	}
	return q
}

var (
	fpComment = regexp.MustCompile(`(?s)/\*.*?\*/|--[^\n]*|#[^\n]*`)
	fpString  = regexp.MustCompile(`'(?:[^'\\]|\\.|'')*'|"(?:[^"\\]|\\.|"")*"`)
	fpNumber  = regexp.MustCompile(`\b(?:0x[0-9a-fA-F]+|\d+(?:\.\d+)?(?:e[+-]?\d+)?)\b`)
	fpList    = regexp.MustCompile(`\(\s*\?(?:\s*,\s*\?)*\s*\)`)
	fpValues  = regexp.MustCompile(`(\(\?\+\))(?:\s*,\s*\(\?\+\))+`)
)

// maxInfo bounds the statement text kept per session. A multi-row INSERT
// can be megabytes; its first few kilobytes say what it is, and reading all
// of it per snapshot would cost minutes.
const maxInfo = 4096

func capText(s string) string {
	if len(s) > maxInfo {
		return s[:maxInfo]
	}
	return s
}

// fingerprint is the session's statement fingerprint, computed once.
func (s *Session) fingerprint() string {
	if s.fp == "" && s.Info != "" {
		s.fp = Fingerprint(s.Info)
	}
	return s.fp
}

// SessionOf is the "thread N account" head of a culprit's text: two
// culprits with the same head are the same session.
func SessionOf(text string) string {
	if i := strings.Index(text, ":"); i > 0 {
		return text[:i]
	}
	return text
}

// Fingerprint is a statement with its literals removed, so the same query
// with different values is one statement: "SELECT * FROM t WHERE id = 7" and
// "... id = 9" are "select * from t where id = ?".
func Fingerprint(q string) string {
	if len(q) > maxInfo {
		q = q[:maxInfo]
	}
	q = fpComment.ReplaceAllString(q, " ")
	q = fpString.ReplaceAllString(q, "?")
	q = fpNumber.ReplaceAllString(q, "?")
	q = fpList.ReplaceAllString(q, "(?+)")
	q = fpValues.ReplaceAllString(q, "$1")
	q = strings.ToLower(strings.TrimSpace(spaces.ReplaceAllString(q, " ")))
	if len(q) > 400 {
		q = q[:400]
	}
	return q
}

// measureLocks reads the locks sessions took on purpose, from
// performance_schema.metadata_locks and table_handles: GET_LOCK user locks,
// LOCK TABLES, FLUSH TABLES WITH READ LOCK and the backup lock, and table
// locks held by sessions that have gone idle.
func measureLocks(snap Snapshot, put func(string, float64, *Session, string)) {
	// User locks: who waits on a GET_LOCK, and who holds that name.
	var uw []*Session
	for _, s := range snap.Sessions {
		if s.waitKind() == "user" {
			uw = append(uw, s)
		}
	}
	sort.SliceStable(uw, func(i, j int) bool { return uw[i].Time > uw[j].Time })
	put("user_lock_waiters", float64(len(uw)), first(uw), "")
	wait := 0.0
	if len(uw) > 0 {
		wait = uw[0].Time
	}
	put("user_lock_wait_max_s", wait, first(uw), "")
	names := map[string]bool{}
	for _, w := range uw {
		for _, l := range w.Want {
			if l.userLock() {
				names[l.Object()] = true
			}
		}
	}
	var holder *Session
	for _, s := range snap.Sessions {
		for _, l := range s.Held {
			if l.userLock() && names[l.Object()] && s.waitKind() == "" && (holder == nil || s.Time > holder.Time) {
				holder = s
			}
		}
	}
	if holder != nil {
		why := fmt.Sprintf("holds the user lock (GET_LOCK) that %d session(s) wait for", len(uw))
		put("user_lock_blocker_found", 1, holder, why)
		put("user_lock_blocker_idle", b2f(strings.EqualFold(holder.Command, "Sleep")), holder, why)
	} else {
		put("user_lock_blocker_found", 0, nil, "")
		put("user_lock_blocker_idle", 0, nil, "")
	}

	// A global read lock or backup lock held on purpose, and the writers it
	// stops.
	var gh *Session
	for _, s := range snap.Sessions {
		for _, l := range s.Held {
			if l.global() && !s.System && (gh == nil || s.Time > gh.Time) {
				gh = s
			}
		}
	}
	gw := 0
	for _, s := range snap.Sessions {
		if s.waitKind() == "global" {
			gw++
		}
	}
	put("global_lock_waiters", float64(gw), nil, "")
	if gh != nil {
		put("global_lock_held_s", math.Max(gh.Time, 1), gh,
			fmt.Sprintf("holds a global read or backup lock that %d session(s) wait behind", gw))
	} else {
		put("global_lock_held_s", 0, nil, "")
	}

	// LOCK TABLES, and the sessions queued on the tables it holds.
	locked := map[string]*Session{}
	var th *Session
	for _, s := range snap.Sessions {
		if !s.app() {
			continue
		}
		// table_handles alone does not prove LOCK TABLES: InnoDB marks the
		// handles a statement or transaction uses with an external lock too.
		// An explicit-duration table metadata lock does.
		explicit := false
		for _, l := range s.Held {
			if l.explicitTable() {
				explicit = true
				locked[l.Object()] = s
			}
		}
		if explicit && (th == nil || s.Time > th.Time) {
			th = s
		}
	}
	tw := 0
	for _, s := range snap.Sessions {
		if !s.app() {
			continue
		}
		if tableState.MatchString(s.State) {
			tw++
			continue
		}
		for _, l := range s.Want {
			if h, ok := locked[l.Object()]; ok && h != s {
				tw++
				break
			}
		}
	}
	put("table_lock_waiters", float64(tw), nil, "")
	if th != nil {
		why := "holds tables locked with LOCK TABLES"
		if tw > 0 {
			why += fmt.Sprintf(" while %d session(s) wait for a table lock", tw)
		}
		put("table_lock_holder_s", math.Max(th.Time, 1), th, why)
	} else {
		put("table_lock_holder_s", 0, nil, "")
	}

	// Idle sessions still holding table metadata locks: nothing waits on
	// them yet, but the next ALTER on those tables will, and everything
	// after it will queue behind the ALTER.
	var idle *Session
	n := 0
	for _, s := range snap.Sessions {
		if !s.app() || !strings.EqualFold(s.Command, "Sleep") {
			continue
		}
		for _, l := range s.Held {
			if strings.EqualFold(l.Type, "TABLE") && strings.EqualFold(l.Duration, "TRANSACTION") && !systemSchema(l.Schema) {
				n++
				if idle == nil || s.Time > idle.Time {
					idle = s
				}
				break
			}
		}
	}
	put("idle_mdl_holders", float64(n), idle, "")
	if idle != nil {
		put("idle_mdl_max_s", idle.Time, idle, "holds table metadata locks on "+heldTables(idle)+" while idle")
	} else {
		put("idle_mdl_max_s", 0, nil, "")
	}
}

// measureApplier looks at the replication applier's own transactions: a
// worker that has held one transaction for a long time is not applying.
func measureApplier(snap Snapshot, put func(string, float64, *Session, string)) {
	var oldest *Session
	for _, s := range snap.Sessions {
		if s.System && s.Trx != nil && (oldest == nil || s.Trx.Age > oldest.Trx.Age) {
			oldest = s
		}
	}
	if !snap.HaveTrx {
		return
	}
	if oldest == nil {
		put("applier_trx_oldest_s", 0, nil, "")
		return
	}
	put("applier_trx_oldest_s", oldest.Trx.Age, oldest, "a replication applier thread holding one transaction")
}

func heldTables(s *Session) string {
	seen := map[string]bool{}
	var out []string
	for _, l := range s.Held {
		if strings.EqualFold(l.Type, "TABLE") && !systemSchema(l.Schema) && !seen[l.Object()] {
			seen[l.Object()] = true
			out = append(out, l.Object())
		}
	}
	sort.Strings(out)
	if len(out) > 3 {
		out = append(out[:3], fmt.Sprintf("and %d more", len(out)-3))
	}
	return strings.Join(out, ", ")
}

// systemSchema is a schema whose tables no DDL waits on: a client browsing
// them holds metadata locks that matter to nobody.
func systemSchema(s string) bool {
	switch strings.ToLower(s) {
	case "information_schema", "performance_schema", "sys", "mysql":
		return true
	}
	return false
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range in {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}
