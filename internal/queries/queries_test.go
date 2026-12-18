package queries_test

import (
	"fmt"
	"slices"
	"testing"

	"ash/internal/lockdump"
	"ash/internal/queries"
	"ash/internal/sessions"
)

type row struct {
	id, user, cmd string
	time          int
	state, info   string
}

func processlist(snaps ...[]row) []string {
	var out []string
	for i, rs := range snaps {
		out = append(out, fmt.Sprintf("TS 1791261114.%09d 2026-10-06 00:31:%02d", i, 10+i))
		for j, r := range rs {
			info := r.info
			if info == "" {
				info = "NULL"
			}
			out = append(out,
				fmt.Sprintf("*************************** %d. row ***************************", j+1),
				"     Id: "+r.id, "   User: "+r.user, "   Host: app:5000", "     db: shop",
				"Command: "+r.cmd, fmt.Sprintf("   Time: %d", r.time), "  State: "+r.state, "   Info: "+info)
		}
	}
	return out
}

func TestAnalyze(t *testing.T) {
	cases := []struct {
		q     string
		check func(queries.Traits) bool
	}{
		{"ALTER TABLE orders ADD COLUMN note varchar(20), ALGORITHM=COPY", func(t queries.Traits) bool {
			return t.DDL == "alter" && t.Algorithm == "copy" && slices.Contains(t.AlterOps, "add_column")
		}},
		{"alter table t add index ix (a), lock=none", func(t queries.Traits) bool {
			return t.DDL == "alter" && t.Lock == "none" && slices.Contains(t.AlterOps, "add_index")
		}},
		{"ALTER TABLE t ENGINE=InnoDB", func(t queries.Traits) bool { return slices.Contains(t.AlterOps, "rebuild") }},
		{"/* app */ OPTIMIZE TABLE t", func(t queries.Traits) bool { return t.DDL == "optimize" }},
		{"CREATE TABLE t2 AS SELECT * FROM t", func(t queries.Traits) bool { return t.DDL == "create_select" }},
		{"CREATE TABLE t2 (id int primary key)", func(t queries.Traits) bool { return t.DDL == "create_table" }},
		{"delete from a", func(t queries.Traits) bool { return t.NoWhere }},
		{"UPDATE t SET a=1 WHERE b=2 LIMIT 10", func(t queries.Traits) bool { return !t.NoWhere && t.LimitNoOrder }},
		{"UPDATE t SET a='where' ", func(t queries.Traits) bool { return t.NoWhere }},
		{"SELECT * FROM t WHERE id=1 FOR UPDATE SKIP LOCKED", func(t queries.Traits) bool { return t.LockingRead && t.SkipLocked && t.SelectStar }},
		{"select a from t where id=1 lock in share mode", func(t queries.Traits) bool { return t.LockingRead }},
		{"SELECT a FROM t WHERE note = 'for update'", func(t queries.Traits) bool { return !t.LockingRead }},
		{"INSERT INTO t2 SELECT * FROM t", func(t queries.Traits) bool { return t.InsertSelect && t.Kind == "write" }},
		{"SELECT a FROM t WHERE name LIKE '%foo'", func(t queries.Traits) bool { return t.LeadingWildcard }},
		{"SELECT a FROM t WHERE name LIKE 'foo%'", func(t queries.Traits) bool { return !t.LeadingWildcard }},
		{"SELECT a FROM t ORDER BY RAND() LIMIT 1", func(t queries.Traits) bool { return t.OrderByRand }},
		{"SELECT a FROM t LIMIT 500000, 20", func(t queries.Traits) bool { return t.Offset == 500000 }},
		{"SELECT a FROM t LIMIT 20 OFFSET 7000", func(t queries.Traits) bool { return t.Offset == 7000 }},
		{"SELECT a FROM t WHERE id IN (1,2,3,4,5)", func(t queries.Traits) bool { return t.InList == 5 }},
		{"SELECT a FROM t WHERE id IN (SELECT id FROM u)", func(t queries.Traits) bool { return t.InSubquery && t.InList == 0 }},
		{"INSERT INTO t VALUES (1,'a'),(2,'b'),(3,'(c)')", func(t queries.Traits) bool { return t.ValuesRows == 3 }},
		{"SELECT /*!40001 SQL_NO_CACHE */ * FROM `orders`", func(t queries.Traits) bool { return t.DumpScan && t.Kind == "backup" }},
		{"FLUSH TABLES WITH READ LOCK", func(t queries.Traits) bool { return t.GlobalReadLock && t.Kind == "backup" }},
		{"LOCK INSTANCE FOR BACKUP", func(t queries.Traits) bool { return t.BackupLock }},
		{"LOCK TABLES t WRITE", func(t queries.Traits) bool { return t.LockTables && !t.BackupLock }},
		{"SELECT GET_LOCK('x', 10)", func(t queries.Traits) bool { return t.GetLock }},
		{"SELECT SLEEP(5)", func(t queries.Traits) bool { return t.Sleep }},
		{"INSERT LOW_PRIORITY IGNORE INTO `shop`.`_orders_new` (`id`) SELECT `id` FROM `shop`.`orders` FORCE INDEX(`PRIMARY`) WHERE ((`id` >= '1')) AND ((`id` <= '1000')) LOCK IN SHARE MODE /*pt-online-schema-change 123 copy nibble*/",
			func(t queries.Traits) bool { return t.SchemaChangeTool == "pt-online-schema-change" && t.InsertSelect }},
		{"insert /* gh-ost `shop`.`orders` */ ignore into `shop`.`_orders_gho` (`id`) (select `id` from `shop`.`orders` force index (`PRIMARY`))",
			func(t queries.Traits) bool { return t.SchemaChangeTool == "gh-ost" }},
		{"LOAD DATA LOCAL INFILE '/tmp/x' INTO TABLE t", func(t queries.Traits) bool { return t.LoadData }},
		{"XA PREPARE 'x'", func(t queries.Traits) bool { return t.XA }},
		{"SELECT COUNT(*) FROM orders", func(t queries.Traits) bool { return t.CountStar }},
	}
	for _, c := range cases {
		if got := queries.Analyze(c.q, false); !c.check(got) {
			t.Errorf("%q: traits %+v", c.q, got)
		}
	}
	if tr := queries.Analyze("UPDATE t SET a=1", true); tr.NoWhere {
		t.Errorf("a truncated UPDATE may have lost its WHERE")
	}
}

// An ALTER copying a table while sessions queue for its metadata lock: the
// catalog names the ALTER, sees it copying, and counts the queue.
func TestRunningDDL(t *testing.T) {
	alter := "ALTER TABLE orders ADD COLUMN note varchar(20)"
	var snaps [][]row
	for i := 0; i < 4; i++ {
		rs := []row{
			{"10", "dba", "Query", 300 + i, "copy to tmp table", alter},
			{"11", "app", "Query", i, "Waiting for table metadata lock", "SELECT * FROM orders WHERE id = 7"},
			{"12", "app", "Query", i, "Waiting for table metadata lock", "SELECT * FROM orders WHERE id = 9"},
			{"13", "app", "Sleep", 3, "", ""},
			{"14", "root", "Query", 0, "init", "SHOW FULL PROCESSLIST"},
		}
		if i == 3 {
			rs = append(rs, row{"15", "app", "Killed", 40, "updating", "UPDATE orders SET a = 1"})
		}
		snaps = append(snaps, rs)
	}
	m := sessions.Build([]sessions.Input{{Processlist: processlist(snaps...), ProcesslistFile: "x-processlist"}})
	c := queries.Build(queries.Input{Sessions: m})
	ms := c.Measures()
	want := map[string]float64{
		"ddl_seen": 1, "ddl_running": 1, "ddl_running_max_s": 303, "ddl_running_share": 1,
		"ddl_copying": 1, "ddl_blocked_sessions": 2, "distinct": 3, "unbounded_writes": 1,
		"killed_sessions": 1, "killed_max_s": 40,
	}
	for k, v := range want {
		if got := ms[k].Value; got != v {
			t.Errorf("%s = %g, want %g", k, got, v)
		}
	}
	if got := ms["waiting_share"].Value; got < 0.6 || got > 0.62 {
		t.Errorf("waiting_share = %g, want 8/13", got)
	}
	if len(ms["ddl_running"].Culprits) == 0 || ms["ddl_running"].Culprits[0].At.File != "x-processlist" {
		t.Errorf("ddl_running names no statement: %+v", ms["ddl_running"])
	}
	if _, ok := ms["lock_wait_statements"]; ok {
		t.Errorf("lock_wait_statements needs InnoDB status, which was not captured")
	}
	if _, ok := ms["examines_many"]; ok {
		t.Errorf("examines_many needs a slow log")
	}
	var flags []string
	for _, q := range c.Queries {
		if q.Traits.DDL != "" {
			flags = c.Flags(q)
		}
	}
	for _, f := range []string{"ddl:alter", "ddl_running", "copying_table", "long_running"} {
		if !slices.Contains(flags, f) {
			t.Errorf("ALTER flags %v lack %s", flags, f)
		}
	}
}

// With no processlist, the processlist-only measures are missing, not 0.
func TestMissingSources(t *testing.T) {
	ms := queries.Build(queries.Input{}).Measures()
	if len(ms) != 0 {
		t.Errorf("nothing captured, yet measured %v", ms)
	}
	ms = queries.Build(queries.Input{Dumps: []*lockdump.Dump{{}}}).Measures()
	if _, ok := ms["top_share"]; ok {
		t.Errorf("top_share needs a processlist")
	}
	if v, ok := ms["lock_wait_statements"]; !ok || v.Value != 0 {
		t.Errorf("an InnoDB status with no waits is a definite 0, got %v %v", v, ok)
	}
}

func TestDocDerivedTraits(t *testing.T) {
	if tr := queries.Analyze("DELETE FROM t WHERE id IN (SELECT id FROM u)", false); !tr.DMLSubquery {
		t.Errorf("DML with a subquery not seen")
	}
	for _, q := range []string{"ALTER TABLE t MODIFY c bigint", "ALTER TABLE t CONVERT TO CHARACTER SET utf8mb4", "OPTIMIZE TABLE t", "ALTER TABLE t DROP PRIMARY KEY"} {
		if !queries.Analyze(q, false).Rebuild {
			t.Errorf("%q rebuilds the table", q)
		}
	}
	if queries.Analyze("ALTER TABLE t ADD INDEX i (a)", false).Rebuild {
		t.Errorf("a secondary index does not rebuild the table")
	}
	if tr := queries.Analyze("ALTER TABLE t DISCARD TABLESPACE", false); !slices.Contains(tr.AlterOps, "tablespace") {
		t.Errorf("tablespace op not seen: %v", tr.AlterOps)
	}
}

// A DDL in a TOI state on a PXC node.
func TestTOI(t *testing.T) {
	alter := "ALTER TABLE orders ADD INDEX ix (a)"
	snaps := [][]row{
		{{"10", "dba", "Query", 40, "wsrep: TO isolation initiated", alter}, {"11", "app", "Query", 3, "wsrep: replicating and certifying write set", "UPDATE orders SET a=1 WHERE id=2"}},
		{{"10", "dba", "Query", 41, "altering table", alter}},
	}
	c := queries.Build(queries.Input{Sessions: sessions.Build([]sessions.Input{{Processlist: processlist(snaps...)}})})
	if v := c.Measures()["ddl_toi"].Value; v != 1 {
		t.Errorf("ddl_toi = %g, want 1", v)
	}
}
