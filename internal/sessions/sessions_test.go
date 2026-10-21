package sessions_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"ash/internal/sessions"
)

// row is one processlist row in pt-stalk's \G form.
type row struct {
	id, user, host, db, cmd string
	time                    int
	state, info             string
}

func processlist(snaps ...[]row) []string {
	var out []string
	for i, rs := range snaps {
		out = append(out, fmt.Sprintf("TS 1791261114.%09d 2026-10-06 00:31:%02d", i, 54+i))
		for j, r := range rs {
			out = append(out,
				fmt.Sprintf("*************************** %d. row ***************************", j+1),
				"     Id: "+r.id, "   User: "+r.user, "   Host: "+r.host, "     db: "+orNull(r.db),
				"Command: "+r.cmd, fmt.Sprintf("   Time: %d", r.time), "  State: "+r.state, "   Info: "+orNull(r.info))
		}
	}
	return out
}

func orNull(s string) string {
	if s == "" {
		return "NULL"
	}
	return s
}

// trx is one INNODB_TRX row, started some seconds before the snapshot.
type trx struct {
	thread       string
	ago          int
	state        string
	rowsModified int
}

func transactions(snaps ...[]trx) []string {
	var out []string
	for i, ts := range snaps {
		out = append(out, fmt.Sprintf("TS 1791261114.%09d 2026-10-06 00:31:%02d", i, 54+i))
		for j, t := range ts {
			state := t.state
			if state == "" {
				state = "RUNNING"
			}
			started := time.Date(2026, 10, 6, 0, 31, 54+i, 0, time.UTC).Add(-time.Duration(t.ago) * time.Second)
			out = append(out,
				fmt.Sprintf("*************************** %d. row ***************************", j+1),
				"           trx_id: "+fmt.Sprint(1000+j), "        trx_state: "+state,
				"      trx_started: "+started.Format("2006-01-02 15:04:05"),
				"trx_mysql_thread_id: "+t.thread, "        trx_query: NULL",
				fmt.Sprintf("trx_rows_modified: %d", t.rowsModified))
		}
	}
	return out
}

// mdl is one performance_schema.metadata_locks row.
type mdl struct {
	pid, typ, schema, name, lockType, duration, status string
}

const mdlQuery = "select t.processlist_id, ml.* from performance_schema.metadata_locks ml join performance_schema.threads t on (ml.owner_thread_id=t.thread_id)"

func locks(snaps ...[]mdl) []string {
	var out []string
	for _, ls := range snaps {
		out = append(out, "", mdlQuery, "")
		for j, l := range ls {
			out = append(out,
				fmt.Sprintf("*************************** %d. row ***************************", j+1),
				"processlist_id: "+l.pid, "   OBJECT_TYPE: "+l.typ, " OBJECT_SCHEMA: "+orNull(l.schema),
				"   OBJECT_NAME: "+orNull(l.name), "     LOCK_TYPE: "+l.lockType,
				" LOCK_DURATION: "+l.duration, "   LOCK_STATUS: "+l.status)
		}
	}
	return out
}

func peak(t *testing.T, m *sessions.Model, key string) float64 {
	t.Helper()
	vals, _, ok := m.Series(key)
	if !ok {
		t.Fatalf("%s was not measured", key)
	}
	p := vals[0]
	for _, v := range vals {
		if v > p {
			p = v
		}
	}
	return p
}

func culprit(t *testing.T, m *sessions.Model, key string) string {
	t.Helper()
	cs := m.Culprits(key, 1)
	if len(cs) == 0 {
		t.Fatalf("%s names no session", key)
	}
	return cs[0].Text
}

// The classic: an application touched a table inside a transaction and went
// quiet; an ALTER waits for the table, and queries queue behind the ALTER.
// metadata_locks says who holds the table.
func TestMDLBlockedByIdleTransaction(t *testing.T) {
	rows := []row{
		{"1", "system user", "", "", "Connect", 900000, "Waiting for source to send event", ""},
		{"10", "app", "10.0.0.5:4410", "shop", "Sleep", 600, "", ""},
		{"11", "dba", "localhost", "shop", "Query", 300, "Waiting for table metadata lock", "ALTER TABLE orders ADD COLUMN x INT"},
		{"12", "app", "10.0.0.6:5120", "shop", "Query", 200, "Waiting for table metadata lock", "SELECT * FROM orders WHERE id = 7"},
		{"13", "app", "10.0.0.7:5121", "shop", "Query", 100, "Waiting for table metadata lock", "SELECT * FROM orders WHERE id = 9"},
	}
	m := sessions.Build([]sessions.Input{{
		Processlist:  processlist(rows),
		Transactions: transactions([]trx{{"10", 900, "", 3}}),
		Locks: locks([]mdl{
			{"10", "TABLE", "shop", "orders", "SHARED_WRITE", "TRANSACTION", "GRANTED"},
			{"11", "TABLE", "shop", "orders", "SHARED_UPGRADABLE", "TRANSACTION", "GRANTED"},
			{"11", "TABLE", "shop", "orders", "EXCLUSIVE", "TRANSACTION", "PENDING"},
			{"12", "TABLE", "shop", "orders", "SHARED_READ", "TRANSACTION", "PENDING"},
			{"13", "TABLE", "shop", "orders", "SHARED_READ", "TRANSACTION", "PENDING"},
		}),
	}})
	for key, want := range map[string]float64{
		"mdl_waiters": 3, "mdl_ddl_waiting": 1, "mdl_queued_behind_ddl": 2,
		"mdl_blocker_found": 1, "mdl_blocker_idle_trx": 1, "mdl_blocker_running": 0,
		"mdl_blocker_age_s": 900, "idle_in_trx": 1, "idle_trx_age_max_s": 900, "idle_mdl_max_s": 600,
	} {
		if got := peak(t, m, key); got != want {
			t.Errorf("%s = %v, want %v", key, got, want)
		}
	}
	who := culprit(t, m, "mdl_blocker_found")
	for _, w := range []string{"thread 10 app@10.0.0.5", "idle 10 min inside a transaction open 15 min", "3 session(s) wait for on shop.orders"} {
		if !strings.Contains(who, w) {
			t.Errorf("blocker culprit %q lacks %q", who, w)
		}
	}
	if ddl := culprit(t, m, "mdl_queued_behind_ddl"); !strings.Contains(ddl, "ALTER TABLE orders") {
		t.Errorf("the DDL culprit is %q", ddl)
	}
}

// Without metadata_locks the holder is inferred, and said to be.
func TestMDLBlockerInferredWithoutMetadataLocks(t *testing.T) {
	rows := []row{
		{"20", "report", "10.0.0.9:1", "dw", "Query", 3000, "Sending data", "SELECT SUM(x) FROM facts"},
		{"21", "dba", "localhost", "dw", "Query", 120, "Waiting for table metadata lock", "TRUNCATE TABLE facts"},
	}
	m := sessions.Build([]sessions.Input{{Processlist: processlist(rows)}})
	if got := peak(t, m, "mdl_blocker_found"); got != 0.5 {
		t.Errorf("mdl_blocker_found = %v, want 0.5 for an inferred holder", got)
	}
	if got := peak(t, m, "mdl_blocker_running"); got != 1 {
		t.Errorf("mdl_blocker_running = %v", got)
	}
	if who := culprit(t, m, "mdl_blocker_found"); !strings.Contains(who, "thread 20") || !strings.Contains(who, "inferred") {
		t.Errorf("culprit %q", who)
	}
}

// System threads' Time is how long the thread has existed, so it must not
// make a "long statement"; pt-stalk's own statements do not count either.
func TestRunawayStatementIgnoresSystemThreads(t *testing.T) {
	rows := []row{
		{"5", "system user", "", "", "Query", 1118883, "Waiting for replica workers to process their queues", ""},
		{"6", "event_scheduler", "localhost", "", "Daemon", 500000, "Waiting on empty queue", ""},
		{"30", "root", "localhost", "", "Query", 0, "init", "SHOW FULL PROCESSLIST"},
		{"31", "app", "10.0.0.1:2", "shop", "Query", 2, "executing", "SELECT 1 FROM t WHERE a = 5"},
		{"32", "bi", "10.0.0.2:3", "shop", "Query", 5400, "Sending data", "SELECT * FROM orders o JOIN items i ON i.o = o.id"},
	}
	m := sessions.Build([]sessions.Input{{Processlist: processlist(rows)}})
	if got := peak(t, m, "longest_statement_s"); got != 5400 {
		t.Errorf("longest_statement_s = %v, want 5400", got)
	}
	if got := peak(t, m, "longest_statement_ratio"); got != 2700 {
		t.Errorf("longest_statement_ratio = %v, want 5400/2", got)
	}
	if got := peak(t, m, "active_statements"); got != 2 {
		t.Errorf("active_statements = %v; system threads and SHOW are not application statements", got)
	}
	if who := culprit(t, m, "longest_statement_s"); !strings.HasPrefix(who, "thread 32 bi@10.0.0.2 db shop: Query for 90 min (Sending data) -- SELECT * FROM orders") {
		t.Errorf("culprit %q", who)
	}
}

func TestQueryConcentration(t *testing.T) {
	var rows []row
	for i := 0; i < 6; i++ {
		rows = append(rows, row{fmt.Sprint(100 + i), "app", "10.0.0.1:1", "shop", "Query", i, "executing",
			fmt.Sprintf("SELECT * FROM cart WHERE user_id = %d AND sku IN (%d, %d)", i, i+1, i+2)})
	}
	rows = append(rows, row{"200", "app", "10.0.0.1:1", "shop", "Query", 1, "executing", "UPDATE stock SET n = n - 1 WHERE sku = 'x'"})
	m := sessions.Build([]sessions.Input{{Processlist: processlist(rows)}})
	if got := peak(t, m, "top_query_count"); got != 6 {
		t.Errorf("top_query_count = %v, want 6", got)
	}
	if got := peak(t, m, "top_query_share"); got < 0.85 || got > 0.86 {
		t.Errorf("top_query_share = %v, want 6/7", got)
	}
}

func TestFingerprint(t *testing.T) {
	a := sessions.Fingerprint("SELECT * FROM t WHERE id = 7 AND name = 'bob' AND x IN (1,2,3) /* c */")
	b := sessions.Fingerprint("select *  from t where id = 12 and name = \"al\" and x in (4, 5)")
	if a != b || a != "select * from t where id = ? and name = ? and x in (?+)" {
		t.Errorf("fingerprints %q and %q", a, b)
	}
	if sessions.Fingerprint("INSERT INTO t VALUES (1,'a'),(2,'b')") != "insert into t values (?+)" {
		t.Error("multi-row VALUES should collapse")
	}
}

// Locks taken on purpose: a GET_LOCK, FLUSH TABLES WITH READ LOCK and LOCK
// TABLES, each with sessions waiting.
func TestExplicitLocks(t *testing.T) {
	rows := []row{
		{"40", "job", "10.0.0.3:1", "", "Sleep", 400, "", ""},
		{"41", "job", "10.0.0.4:1", "", "Query", 30, "User lock", "SELECT GET_LOCK('nightly', 60)"},
		{"50", "backup", "localhost", "", "Sleep", 90, "", ""},
		{"51", "app", "10.0.0.5:1", "shop", "Query", 80, "Waiting for global read lock", "INSERT INTO t VALUES (1)"},
		{"60", "legacy", "10.0.0.6:1", "shop", "Sleep", 50, "", ""},
		{"61", "app", "10.0.0.7:1", "shop", "Query", 40, "Waiting for table metadata lock", "UPDATE t2 SET a = 1"},
	}
	m := sessions.Build([]sessions.Input{{
		Processlist: processlist(rows),
		Locks: locks([]mdl{
			{"40", "USER LEVEL LOCK", "", "nightly", "EXCLUSIVE", "EXPLICIT", "GRANTED"},
			{"41", "USER LEVEL LOCK", "", "nightly", "EXCLUSIVE", "EXPLICIT", "PENDING"},
			{"50", "GLOBAL", "", "", "SHARED", "EXPLICIT", "GRANTED"},
			{"51", "GLOBAL", "", "", "INTENTION_EXCLUSIVE", "STATEMENT", "PENDING"},
			{"60", "TABLE", "shop", "t2", "SHARED_NO_READ_WRITE", "EXPLICIT", "GRANTED"},
			{"61", "TABLE", "shop", "t2", "SHARED_WRITE", "TRANSACTION", "PENDING"},
		}),
	}})
	for key, want := range map[string]float64{
		"user_lock_waiters": 1, "user_lock_blocker_found": 1, "user_lock_blocker_idle": 1,
		"global_lock_held_s": 90, "global_lock_waiters": 1,
		"table_lock_holder_s": 50, "table_lock_waiters": 1,
		// The user-lock and global-lock waiters are not table metadata-lock waits.
		"mdl_waiters": 1,
	} {
		if got := peak(t, m, key); got != want {
			t.Errorf("%s = %v, want %v", key, got, want)
		}
	}
	for key, want := range map[string]string{
		"user_lock_blocker_found": "thread 40", "global_lock_held_s": "thread 50", "table_lock_holder_s": "thread 60",
	} {
		if who := culprit(t, m, key); !strings.HasPrefix(who, want) {
			t.Errorf("%s culprit %q, want %s", key, who, want)
		}
	}
}

// A replication worker holding one transaction for hours is reported as the
// applier's, never as an application's transaction.
func TestApplierTransaction(t *testing.T) {
	rows := []row{
		{"15", "system user", "", "", "Query", 50555, "Waiting for preceding transaction to commit", ""},
		{"70", "app", "10.0.0.1:1", "shop", "Query", 1, "executing", "SELECT 1 FROM t"},
	}
	m := sessions.Build([]sessions.Input{{Processlist: processlist(rows), Transactions: transactions([]trx{{"15", 3000, "", 2}})}})
	if got := peak(t, m, "applier_trx_oldest_s"); got != 3000 {
		t.Errorf("applier_trx_oldest_s = %v", got)
	}
	if got := peak(t, m, "oldest_trx_s"); got != 0 {
		t.Errorf("oldest_trx_s = %v; the applier's transaction is not the application's", got)
	}
}
