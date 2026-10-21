package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A ticket of loose logs: a slow log with a pile-up of a new statement, a
// kernel log that starts at a boot two hours after it, and an error log that
// is only a deadlock dump with its dated lines cut away. Each must be read
// as what it is, and the summary must say how they sit in time.
func TestLooseLogsAreReadAndPlacedInTime(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var slow strings.Builder
	z := time.FixedZone("", 2*3600)
	add := func(start time.Time, qt float64, examined, sent int, q string) {
		fmt.Fprintf(&slow, "# Time: %s\n# User@Host: app[app] @  [10.0.0.9]  Id: 7\n", start.Add(time.Duration(qt*1e9)).In(z).Format("2006-01-02T15:04:05.000000-07:00"))
		fmt.Fprintf(&slow, "# Query_time: %f  Lock_time: 0.000010  Rows_sent: %d  Rows_examined: %d\nSET timestamp=%d;\n%s\n", qt, sent, examined, start.Unix(), q)
	}
	t0 := time.Date(2026, 4, 20, 4, 0, 0, 0, time.UTC) // 06:00 +02:00
	for i := 0; i < 12; i++ {
		add(t0.Add(time.Duration(i)*5*time.Minute), 2, 500, 5, "SELECT * FROM rpt WHERE d = 1;")
	}
	for m := 0; m < 30; m++ {
		for k := 0; k < 10; k++ {
			add(t0.Add(time.Hour+time.Duration(m)*time.Minute+time.Duration(k)*6*time.Second), 15, 150000, 40,
				fmt.Sprintf("SELECT * FROM orders WHERE customer = %d;", k))
		}
	}
	write("ticket_slow.log", slow.String())

	var dm strings.Builder
	dm.WriteString("[Mo Apr 20 09:30:00 2026] Linux version 5.14.0 (mockbuild@x) #1 SMP\n")
	for i := 0; i < 8; i++ {
		fmt.Fprintf(&dm, "[Mo Apr 20 09:30:%02d 2026] kernel line %d\n", i+1, i)
	}
	write("ticket_dmesg.txt", dm.String())

	write("ticket_mysqld.log", strings.ReplaceAll(`TRANSACTION 100, ACTIVE 0 sec starting index read
LOCK WAIT 5 lock struct(s), heap size 1128, 4 row lock(s)
MySQL thread id 11, OS thread handle 1, query id 5 10.0.0.1 app executing
SELECT id FROM q WHERE kind = 3 ORDER BY pri FOR UPDATE
RECORD LOCKS space id 9 page no 7 n bits 72 index PRIMARY of table TBL trx id 100 lock_mode X locks rec but not gap
Record lock, heap no 24 PHYSICAL RECORD: n_fields 3; compact format; info bits 0

RECORD LOCKS space id 9 page no 12 n bits 72 index k_kind of table TBL trx id 100 lock_mode X waiting
Record lock, heap no 2 PHYSICAL RECORD: n_fields 2; compact format; info bits 0

TRANSACTION 101, ACTIVE 0 sec fetching rows
LOCK WAIT 7 lock struct(s), heap size 1128, 9 row lock(s)
MySQL thread id 12, OS thread handle 2, query id 6 10.0.0.2 app executing
SELECT id FROM q WHERE kind = 4 ORDER BY pri FOR UPDATE
RECORD LOCKS space id 9 page no 12 n bits 72 index k_kind of table TBL trx id 101 lock_mode X
Record lock, heap no 2 PHYSICAL RECORD: n_fields 2; compact format; info bits 0

RECORD LOCKS space id 9 page no 7 n bits 72 index PRIMARY of table TBL trx id 101 lock_mode X locks rec but not gap waiting
Record lock, heap no 24 PHYSICAL RECORD: n_fields 3; compact format; info bits 0
`, "TBL", "`db`.`q`"))
	// Something that only looks like a log by its name and its stamps.
	write("ticket_tool_log.txt", strings.Repeat("2026-05-07T12:59:14+02:00 INF something happened\n", 20))

	o := options{unpackDir: t.TempDir()}
	p, err := analyseInputs(&o, []string{dir})
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]string{}
	for _, r := range p.captures {
		kinds[filepath.Base(r.Name)] = r.Kind
	}
	want := map[string]string{"ticket_slow.log": "slow-log", "ticket_dmesg.txt": "dmesg", "ticket_mysqld.log": "error-log"}
	for n, k := range want {
		if kinds[n] != k {
			t.Errorf("%s read as %q, want %q (all: %v)", n, kinds[n], k, kinds)
		}
	}
	if _, ok := kinds["ticket_tool_log.txt"]; ok || len(kinds) != 3 {
		t.Errorf("attachments %v; the tool log is not a MySQL or kernel log", kinds)
	}
	degree := map[string]float64{}
	for _, m := range p.memberships {
		degree[m.Cluster] = m.Degree
	}
	for _, c := range []string{"cluster.slowlog_pileup_new_statement", "cluster.slowlog_scan_heavy", "cluster.deadlock_locking_read_index_order"} {
		if degree[c] < 0.4 {
			t.Errorf("%s = %.2f", c, degree[c])
		}
	}
	all := strings.Join(p.caveats, "\n")
	for _, w := range []string{
		"ticket_mysqld.log holds no dated line",
		"ticket_dmesg.txt starts at a kernel boot at 2026-04-20 09:30:00, host clock, after",
		"the slow queries piled up between 2026-04-20 07:00 and 07:30",
		"ticket_dmesg.txt (09:30–09:30) 2 h after it",
	} {
		if !strings.Contains(all, w) {
			t.Errorf("caveats lack %q:\n%s", w, all)
		}
	}
}
