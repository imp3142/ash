package lockdump_test

import (
	"strings"
	"testing"

	"ash/internal/lockdump"
)

// Two copies of one SELECT ... FOR UPDATE, each holding the primary-key
// record the other waits for through a secondary index -- as pasted from an
// error log with every dated line cut away.
const headless = `TRANSACTION 100, ACTIVE 0 sec starting index read
mysql tables in use 1, locked 1
LOCK WAIT 5 lock struct(s), heap size 1128, 4 row lock(s)
MySQL thread id 11, OS thread handle 1, query id 5 10.0.0.1 app executing
SELECT id FROM q WHERE kind = 3 ORDER BY pri FOR UPDATE
RECORD LOCKS space id 9 page no 7 n bits 72 index PRIMARY of table ` + "`db`.`q`" + ` trx id 100 lock_mode X locks rec but not gap
Record lock, heap no 24 PHYSICAL RECORD: n_fields 3; compact format; info bits 0

RECORD LOCKS space id 9 page no 12 n bits 72 index k_kind of table ` + "`db`.`q`" + ` trx id 100 lock_mode X waiting
Record lock, heap no 2 PHYSICAL RECORD: n_fields 2; compact format; info bits 0

TRANSACTION 101, ACTIVE 0 sec fetching rows
mysql tables in use 1, locked 1
LOCK WAIT 7 lock struct(s), heap size 1128, 9 row lock(s)
MySQL thread id 12, OS thread handle 2, query id 6 10.0.0.2 app executing
SELECT id FROM q WHERE kind = 4 ORDER BY pri FOR UPDATE
RECORD LOCKS space id 9 page no 12 n bits 72 index k_kind of table ` + "`db`.`q`" + ` trx id 101 lock_mode X
Record lock, heap no 2 PHYSICAL RECORD: n_fields 2; compact format; info bits 0

RECORD LOCKS space id 9 page no 7 n bits 72 index PRIMARY of table ` + "`db`.`q`" + ` trx id 101 lock_mode X locks rec but not gap waiting
Record lock, heap no 24 PHYSICAL RECORD: n_fields 3; compact format; info bits 0
`

func TestHeadlessDeadlock(t *testing.T) {
	lines := strings.Split(headless, "\n")
	if !lockdump.Looks(lines) {
		t.Fatal("a headless dump should be recognised")
	}
	ms := lockdump.Parse("mysqld.log", lines).Measures()
	for k, want := range map[string]float64{
		"transactions": 2, "lock_waits": 2, "deadlocks": 1, "cross_index_share": 1,
		"same_statement_share": 1, "locking_read_share": 1, "hot_table_share": 1,
	} {
		if got := ms[k].Value; got != want {
			t.Errorf("%s = %v, want %v", k, got, want)
		}
	}
	c := ms["deadlocks"].Culprit
	for _, w := range []string{"1 deadlock(s): on `db`.`q`", "transaction 100 (thread 11 app@10.0.0.1)", "index k_kind", "index PRIMARY", "both run -- SELECT id FROM q"} {
		if !strings.Contains(c, w) {
			t.Errorf("culprit %q lacks %q", c, w)
		}
	}
	if f := ms["deadlocks"].File; f != "mysqld.log" {
		t.Errorf("culprit file %q", f)
	}
}

// The same deadlock as innodb_print_all_deadlocks writes it in 8.0: dated
// headers say which lock is held and which awaited, and which transaction
// was rolled back.
func TestDatedDeadlockReport(t *testing.T) {
	stamp := "2026-04-20T08:30:00.000000+02:00 0 [Note] [MY-012469] [InnoDB] "
	var b strings.Builder
	b.WriteString("2026-04-20T08:30:00.000000+02:00 0 [Note] [MY-012468] [InnoDB] Transactions deadlock detected, dumping detailed information.\n")
	parts := strings.SplitAfter(headless, "\n\nTRANSACTION 101")
	first, second := parts[0], "TRANSACTION 101"+parts[1]
	b.WriteString(stamp + "*** (1) TRANSACTION:\n")
	b.WriteString(strings.TrimSuffix(first, "\n\nTRANSACTION 101") + "\n")
	b.WriteString(stamp + "*** (2) TRANSACTION:\n" + second)
	b.WriteString(stamp + "*** WE ROLL BACK TRANSACTION (2)\n")
	d := lockdump.Parse("err.log", strings.Split(b.String(), "\n"))
	if len(d.Deadlocks) != 1 || d.Reported != 1 {
		t.Fatalf("deadlocks %d, reported %d", len(d.Deadlocks), d.Reported)
	}
	if !d.Trx[1].Rolled {
		t.Error("transaction (2) was rolled back")
	}
}

func TestNotADump(t *testing.T) {
	if lockdump.Looks([]string{"2026-04-20T08:30:00Z 0 [Note] ready for connections", "TRANSACTION 5, ACTIVE 3 sec"}) {
		t.Error("one TRANSACTION line is not a dump")
	}
}
