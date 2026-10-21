package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A capture holding only the session views -- processlist, INNODB_TRX and
// metadata_locks -- with an ALTER and two queries waiting behind an
// application session that went idle in a transaction. Stages #1 to #3 must
// name the cluster, and the summary must name the session.
func TestSessionClustersNameTheBlocker(t *testing.T) {
	dir := t.TempDir()
	const prefix = "2026_10_06_00_31_52"
	write := func(kind string, lines ...string) {
		if err := os.WriteFile(filepath.Join(dir, prefix+"-"+kind), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var pl, trx, mdl []string
	for i := 0; i < 3; i++ {
		ts := "TS 1791261114.000000000 2026-10-06 00:31:5" + string(rune('4'+i))
		pl = append(pl, ts,
			"*************************** 1. row ***************************",
			"     Id: 10", "   User: app", "   Host: 10.0.0.5:4410", "     db: shop", "Command: Sleep",
			"   Time: 600", "  State: ", "   Info: NULL",
			"*************************** 2. row ***************************",
			"     Id: 11", "   User: dba", "   Host: localhost", "     db: shop", "Command: Query",
			"   Time: 300", "  State: Waiting for table metadata lock", "   Info: ALTER TABLE orders ADD COLUMN x INT",
			"*************************** 3. row ***************************",
			"     Id: 12", "   User: app", "   Host: 10.0.0.6:5120", "     db: shop", "Command: Query",
			"   Time: 200", "  State: Waiting for table metadata lock", "   Info: SELECT * FROM orders WHERE id = 7")
		trx = append(trx, ts,
			"*************************** 1. row ***************************",
			"           trx_id: 1000", "        trx_state: RUNNING", "      trx_started: 2026-10-06 00:16:54",
			"trx_mysql_thread_id: 10", "        trx_query: NULL", "trx_rows_modified: 3")
		mdl = append(mdl, "", "select t.processlist_id, ml.* from performance_schema.metadata_locks ml join performance_schema.threads t on (ml.owner_thread_id=t.thread_id)", "")
		for j, l := range [][]string{
			{"10", "SHARED_WRITE", "GRANTED"}, {"11", "SHARED_UPGRADABLE", "GRANTED"},
			{"11", "EXCLUSIVE", "PENDING"}, {"12", "SHARED_READ", "PENDING"},
		} {
			mdl = append(mdl, "*************************** "+string(rune('1'+j))+". row ***************************",
				"processlist_id: "+l[0], "   OBJECT_TYPE: TABLE", " OBJECT_SCHEMA: shop", "   OBJECT_NAME: orders",
				"     LOCK_TYPE: "+l[1], " LOCK_DURATION: TRANSACTION", "   LOCK_STATUS: "+l[2])
		}
	}
	write("processlist", pl...)
	write("transactions", trx...)
	write("ps-locks-transactions", mdl...)

	o := options{}
	p, err := analyse(&o, dir, "")
	if err != nil {
		t.Fatal(err)
	}
	degree := map[string]float64{}
	for _, m := range p.memberships {
		degree[m.Cluster] = m.Degree
	}
	for _, c := range []string{"cluster.session_mdl_blocked_by_idle_transaction", "cluster.session_ddl_convoy"} {
		if degree[c] < 0.5 {
			t.Errorf("%s = %.2f, want a match", c, degree[c])
		}
	}
	if d := degree["cluster.session_mdl_blocked_by_long_statement"]; d > 0 {
		t.Errorf("session_mdl_blocked_by_long_statement = %.2f; the holder is idle, not running", d)
	}
	text := p.summary(0.4).Text()
	if !strings.Contains(text, "who: thread 10 app@10.0.0.5 db shop: idle 10 min inside a transaction open 15 min") {
		t.Errorf("the summary does not name the idle session:\n%s", text)
	}
}
