package queries

import (
	"fmt"
	"sort"
)

// Measure is one figure of the catalog, with the statements it is about.
type Measure struct {
	Value float64
	// Culprits name the statements behind the figure, strongest first.
	Culprits []Named
}

// Named is a statement a measure points at.
type Named struct {
	Text string
	At   Sight
}

// Needs says which source a measure reads: "processlist" for the shares and
// ages only the processlist can give, "" for a measure any source can feed.
// A measure whose source was not captured is missing, never zero.
var Needs = map[string]string{
	"identified_share":      "processlist",
	"top_share":             "processlist",
	"ddl_running_max_s":     "processlist",
	"ddl_running_share":     "processlist",
	"ddl_blocked_sessions":  "processlist",
	"ddl_toi":               "processlist",
	"unbounded_write_max_s": "processlist",
	"killed_sessions":       "processlist",
	"killed_max_s":          "processlist",
	"waiting_share":         "processlist",
	"ddl_copying":           "processlist",
	"ddl_applied":           "processlist",
}

// Keys are the measures a catalog provides, with what each means.
var Keys = map[string]string{
	"distinct":               "distinct statements (literals removed) seen in any source",
	"flagged":                "distinct statements with at least one flag: a risky shape, a long run, a lock wait, a deadlock",
	"identified_share":       "share of the running application thread-samples whose statement text the processlist showed",
	"top_share":              "share of the running application thread-samples taken by the one most common statement",
	"waiting_share":          "share of the running application thread-samples spent waiting for a metadata, table, global or user lock",
	"long_running":           "distinct statements seen running, or logged as running, for 60 s or more",
	"ddl_seen":               "distinct schema changes (ALTER, CREATE/DROP INDEX, DROP, TRUNCATE, OPTIMIZE, RENAME, CREATE ... SELECT) seen in any source",
	"ddl_running":            "distinct schema changes seen running rather than waiting for a lock",
	"ddl_running_max_s":      "how long the longest-running schema change had been running",
	"ddl_running_share":      "share of the processlist snapshots in which a schema change was running",
	"ddl_copying":            "1 when a schema change was seen copying the table (\"copy to tmp table\", or ALGORITHM=COPY)",
	"ddl_applied":            "schema changes being run by a replication or wsrep applier thread: a DDL that came from elsewhere",
	"ddl_blocked_sessions":   "the most sessions waiting for a metadata lock in one snapshot while a schema change ran",
	"ddl_toi":                "distinct schema changes seen in a Galera Total Order Isolation state: the DDL every node runs at once, stalling the cluster's writes",
	"ddl_rebuild":            "distinct schema changes that rebuild the whole table (column type, primary key, charset, engine, partitioning, OPTIMIZE)",
	"long_writes":            "distinct writes (INSERT, UPDATE, DELETE, REPLACE, LOAD) seen running, or logged as running, for 60 s or more: one large transaction, purge lag behind it, and on Galera a write set every node must apply",
	"dml_subqueries":         "distinct UPDATE or DELETE statements filtered by IN/EXISTS (SELECT ...)",
	"schema_change_tool":     "1 when an online schema change tool (pt-online-schema-change, gh-ost) was at work",
	"backup_statements":      "distinct backup statements seen: a logical dump's table scans, FLUSH TABLES WITH READ LOCK, a backup lock",
	"locking_read_share":     "share of the running application thread-samples running a locking read (FOR UPDATE / FOR SHARE); with no processlist, its share of the slow log's time",
	"locking_reads":          "distinct locking reads (SELECT ... FOR UPDATE / FOR SHARE) seen in any source",
	"unbounded_writes":       "distinct UPDATE or DELETE statements with no WHERE: every row of the table",
	"unbounded_write_max_s":  "how long the longest such statement had been running",
	"unordered_limit_writes": "distinct UPDATE or DELETE ... LIMIT without ORDER BY: rows picked in no set order, unsafe for statement replication",
	"insert_selects":         "distinct INSERT/REPLACE ... SELECT statements: shared locks on every row read",
	"create_selects":         "distinct CREATE TABLE ... SELECT statements",
	"explicit_locks":         "distinct LOCK TABLES, GET_LOCK() and FLUSH TABLES statements",
	"in_list_max":            "literals in the largest IN (...) list seen",
	"offset_max":             "the largest LIMIT offset seen: rows read and thrown away",
	"values_rows_max":        "rows in the largest multi-row INSERT seen",
	"leading_wildcard_share": "share of the running application thread-samples running a LIKE '%...' search; with no processlist, its share of the slow log's time",
	"order_by_rand":          "distinct statements sorting by RAND()",
	"sleep_calls":            "distinct statements calling SLEEP()",
	"load_data":              "distinct LOAD DATA statements",
	"xa_statements":          "distinct XA statements",
	"killed_sessions":        "the most application sessions killed and still rolling back in one snapshot",
	"killed_max_s":           "how long the oldest killed session had been rolling back",
	"lock_wait_statements":   "distinct statements InnoDB showed waiting for a record lock",
	"deadlock_statements":    "distinct statements that took part in a deadlock",
	"examines_many":          "distinct slow-log statements that examined 1000 or more rows per row sent",
}

// sources says whether the catalog holds what a measure reads.
func (c *Catalog) has(key string) bool {
	if Needs[key] == "processlist" {
		return c.Snapshots > 0
	}
	return c.Snapshots > 0 || c.HaveInnoDB || c.HaveSlow
}

// Measures computes every measure the catalog can; one it cannot is absent.
func (c *Catalog) Measures() map[string]Measure {
	out := map[string]Measure{}
	put := func(k string, v float64, qs []*Query) {
		if !c.has(k) {
			return
		}
		m := Measure{Value: v}
		for _, q := range qs {
			if len(m.Culprits) == 3 {
				break
			}
			at := q.Longest
			if at.File == "" {
				at = q.First
			}
			m.Culprits = append(m.Culprits, Named{Text: c.Describe(q), At: at})
		}
		out[k] = m
	}
	share := func(n int) float64 {
		if c.Active == 0 {
			return 0
		}
		return float64(n) / float64(c.Active)
	}
	where := func(ok func(*Query) bool) []*Query {
		var qs []*Query
		for _, q := range c.Queries {
			if ok(q) {
				qs = append(qs, q)
			}
		}
		return qs
	}
	byAge := func(qs []*Query) []*Query {
		sort.SliceStable(qs, func(i, j int) bool { return qs[i].MaxAge > qs[j].MaxAge })
		return qs
	}
	samples := func(qs []*Query) int {
		n := 0
		for _, q := range qs {
			n += q.Samples
		}
		return n
	}

	put("distinct", float64(len(c.Queries)), nil)
	flagged := where(func(q *Query) bool { return len(c.Flags(q)) > 0 })
	put("flagged", float64(len(flagged)), flagged)
	put("identified_share", share(c.Identified), nil)
	if c.Active == 0 && c.Snapshots > 0 {
		// Nothing ran: every share is a definite zero.
		put("identified_share", 0, nil)
	}
	var top []*Query
	if len(c.Queries) > 0 && c.Queries[0].Samples > 0 {
		top = c.Queries[:1]
	}
	put("top_share", share(samples(top)), top)
	waiting := 0
	var waiters []*Query
	for _, q := range c.Queries {
		waiting += q.Waiting
		if q.Waiting > 0 {
			waiters = append(waiters, q)
		}
	}
	put("waiting_share", share(waiting), waiters)
	long := byAge(where(func(q *Query) bool { return q.MaxAge >= 60 || q.SlowMax >= 60 }))
	put("long_running", float64(len(long)), long)

	ddl := where(func(q *Query) bool { return q.Traits.DDL != "" })
	put("ddl_seen", float64(len(ddl)), ddl)
	running := byAge(where(func(q *Query) bool { return q.Traits.DDL != "" && q.Samples+q.Applier > q.Waiting }))
	put("ddl_running", float64(len(running)), running)
	maxAge := 0.0
	for _, q := range running {
		if q.MaxAge > maxAge {
			maxAge = q.MaxAge
		}
	}
	put("ddl_running_max_s", maxAge, running)
	if c.Snapshots > 0 {
		put("ddl_running_share", float64(len(c.ddlSnaps))/float64(c.Snapshots), running)
	}
	copyq := where(func(q *Query) bool { return q.Traits.DDL != "" && copying(q) })
	put("ddl_copying", b2f(len(copyq) > 0), copyq)
	applied := where(func(q *Query) bool { return q.Traits.DDL != "" && q.Applier > 0 })
	put("ddl_applied", float64(len(applied)), applied)
	blocked := 0
	for _, n := range c.ddlSnaps {
		if n > blocked {
			blocked = n
		}
	}
	put("ddl_blocked_sessions", float64(blocked), running)
	tq := where(func(q *Query) bool { return q.Traits.DDL != "" && toi(q) })
	put("ddl_toi", float64(len(tq)), tq)
	rb := byAge(where(func(q *Query) bool { return q.Traits.Rebuild }))
	put("ddl_rebuild", float64(len(rb)), rb)
	lwq := byAge(where(func(q *Query) bool { return q.Traits.Kind == "write" && (q.MaxAge >= 60 || q.SlowMax >= 60) }))
	put("long_writes", float64(len(lwq)), lwq)
	ds := where(func(q *Query) bool { return q.Traits.DMLSubquery })
	put("dml_subqueries", float64(len(ds)), ds)
	osc := where(func(q *Query) bool { return q.Traits.SchemaChangeTool != "" })
	put("schema_change_tool", b2f(len(osc) > 0), osc)
	backup := where(func(q *Query) bool { return q.Traits.Kind == "backup" })
	put("backup_statements", float64(len(backup)), backup)

	// A shape's share of the work: of the running thread-samples, or, with
	// no processlist, of the slow log's time.
	shapeShare := func(qs []*Query) float64 {
		if c.Snapshots > 0 {
			return share(samples(qs))
		}
		total, part := 0.0, 0.0
		for _, q := range c.Queries {
			total += q.SlowTime
		}
		for _, q := range qs {
			part += q.SlowTime
		}
		if total == 0 {
			return 0
		}
		return part / total
	}
	lr := where(func(q *Query) bool { return q.Traits.LockingRead })
	put("locking_read_share", shapeShare(lr), lr)
	put("locking_reads", float64(len(lr)), lr)
	nw := byAge(where(func(q *Query) bool { return q.Traits.NoWhere }))
	put("unbounded_writes", float64(len(nw)), nw)
	nwAge := 0.0
	if len(nw) > 0 {
		nwAge = nw[0].MaxAge
	}
	put("unbounded_write_max_s", nwAge, nw)
	ul := where(func(q *Query) bool { return q.Traits.LimitNoOrder })
	put("unordered_limit_writes", float64(len(ul)), ul)
	is := where(func(q *Query) bool { return q.Traits.InsertSelect })
	put("insert_selects", float64(len(is)), is)
	cs := where(func(q *Query) bool { return q.Traits.DDL == "create_select" })
	put("create_selects", float64(len(cs)), cs)
	el := where(func(q *Query) bool { return q.Traits.LockTables || q.Traits.GetLock || q.Traits.Flush })
	put("explicit_locks", float64(len(el)), el)

	maxOf := func(key string, f func(*Query) int) {
		var best *Query
		for _, q := range c.Queries {
			if best == nil || f(q) > f(best) {
				best = q
			}
		}
		if best == nil || f(best) == 0 {
			put(key, 0, nil)
			return
		}
		put(key, float64(f(best)), []*Query{best})
	}
	maxOf("in_list_max", func(q *Query) int { return q.Traits.InList })
	maxOf("offset_max", func(q *Query) int { return q.Traits.Offset })
	maxOf("values_rows_max", func(q *Query) int { return q.Traits.ValuesRows })

	lw := where(func(q *Query) bool { return q.Traits.LeadingWildcard })
	put("leading_wildcard_share", shapeShare(lw), lw)
	rnd := where(func(q *Query) bool { return q.Traits.OrderByRand })
	put("order_by_rand", float64(len(rnd)), rnd)
	sl := where(func(q *Query) bool { return q.Traits.Sleep })
	put("sleep_calls", float64(len(sl)), sl)
	ld := where(func(q *Query) bool { return q.Traits.LoadData })
	put("load_data", float64(len(ld)), ld)
	xa := where(func(q *Query) bool { return q.Traits.XA })
	put("xa_statements", float64(len(xa)), xa)

	put("killed_sessions", float64(c.killedPeak), nil)
	put("killed_max_s", c.killedAge, nil)
	if c.killedText != "" {
		m := out["killed_max_s"]
		m.Culprits = []Named{{Text: c.killedText, At: c.killedAt}}
		out["killed_max_s"] = m
		m = out["killed_sessions"]
		m.Culprits = []Named{{Text: c.killedText, At: c.killedAt}}
		out["killed_sessions"] = m
	}

	if c.HaveInnoDB {
		w := where(func(q *Query) bool { return q.LockWaits > 0 })
		sort.SliceStable(w, func(i, j int) bool { return w[i].LockWaits > w[j].LockWaits })
		put("lock_wait_statements", float64(len(w)), w)
		d := where(func(q *Query) bool { return q.Deadlocks > 0 })
		put("deadlock_statements", float64(len(d)), d)
	}
	if c.HaveSlow {
		em := where(func(q *Query) bool { return q.Slow > 0 && q.RowsExamined/maxf(q.RowsSent, 1) >= 1000 })
		sort.SliceStable(em, func(i, j int) bool { return em[i].SlowTime > em[j].SlowTime })
		put("examines_many", float64(len(em)), em)
	}
	return out
}

func maxf(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// String is a one-line summary of a measure, for debugging.
func (m Measure) String() string {
	if len(m.Culprits) == 0 {
		return fmt.Sprintf("%g", m.Value)
	}
	return fmt.Sprintf("%g (%s)", m.Value, m.Culprits[0].Text)
}
