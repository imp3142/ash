package slowlog_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"ash/internal/slowlog"
)

// entry writes one slow-log entry that started at start (UTC) and ran for
// qt seconds, in 8.0's format with a +02:00 offset.
func entry(b *strings.Builder, start time.Time, qt, lock float64, examined, sent int, query string) {
	end := start.Add(time.Duration(qt * float64(time.Second)))
	z := time.FixedZone("", 2*3600)
	fmt.Fprintf(b, "# Time: %s\n", end.In(z).Format("2006-01-02T15:04:05.000000-07:00"))
	b.WriteString("# User@Host: app[app] @  [10.0.0.9]  Id: 42\n")
	fmt.Fprintf(b, "# Query_time: %.6f  Lock_time: %.6f  Rows_sent: %d  Rows_examined: %d\n", qt, lock, sent, examined)
	b.WriteString("use shop;\n")
	fmt.Fprintf(b, "SET timestamp=%d;\n", start.Unix())
	b.WriteString(query + "\n")
}

// An hour of the odd slow report, then twenty minutes in which a statement
// the log never saw before piles up, each copy examining far more rows than
// it returns.
func build() string {
	var b strings.Builder
	b.WriteString("/usr/sbin/mysqld, Version: 8.0.43 (x). started with:\nTcp port: 3306  Unix socket: /tmp/s\nTime                 Id Command    Argument\n")
	t0 := time.Date(2026, 4, 20, 6, 0, 0, 0, time.UTC)
	for i := 0; i < 6; i++ {
		entry(&b, t0.Add(time.Duration(i)*10*time.Minute), 2, 0, 1000, 10, fmt.Sprintf("SELECT * FROM report WHERE day = %d;", i))
	}
	w := t0.Add(time.Hour)
	for m := 0; m < 20; m++ {
		for k := 0; k < 12; k++ {
			entry(&b, w.Add(time.Duration(m)*time.Minute+time.Duration(k)*5*time.Second), 20, 0.5, 200000, 50,
				fmt.Sprintf("SELECT o.* FROM orders o JOIN items i ON i.o = o.id WHERE o.customer = %d;", k))
		}
	}
	entry(&b, w.Add(25*time.Minute), 1, 0, 10, 1, "SELECT 1;")
	return b.String()
}

func TestWindowAndNewStatement(t *testing.T) {
	lines := strings.Split(build(), "\n")
	if !slowlog.Looks(lines) {
		t.Fatal("not recognised")
	}
	l := slowlog.Parse("slow.log", lines)
	if len(l.Entries) != 6+240+1 || !l.Zoned || l.Offset != 7200 {
		t.Fatalf("%d entries, zoned %v, offset %d", len(l.Entries), l.Zoned, l.Offset)
	}
	// SET timestamp is the start; the stamps say the end.
	if e := l.Entries[0]; !e.Start.Equal(time.Date(2026, 4, 20, 6, 0, 0, 0, time.UTC)) || e.End.Sub(e.Start) != 2*time.Second {
		t.Errorf("first entry %v – %v", e.Start, e.End)
	}
	w, ok := l.Profile().Window()
	if !ok || !w.HasBaseline {
		t.Fatalf("window %+v", w)
	}
	if w.From.Before(time.Date(2026, 4, 20, 7, 0, 0, 0, time.UTC)) || w.To.After(time.Date(2026, 4, 20, 7, 21, 0, 0, time.UTC)) {
		t.Errorf("window %v – %v, want about 07:00–07:20 UTC", w.From, w.To)
	}
	ms := l.Measures()
	for k, check := range map[string]func(float64) bool{
		"window_vs_baseline":    func(v float64) bool { return v > 50 },
		"top_share":             func(v float64) bool { return v > 0.95 },
		"top_newness":           func(v float64) bool { return v == 1 },
		"top_examined_per_sent": func(v float64) bool { return v == 4000 },
		"window_lock_share":     func(v float64) bool { return v > 0.02 && v < 0.03 },
	} {
		if !check(ms[k].Value) {
			t.Errorf("%s = %v", k, ms[k].Value)
		}
	}
	c := ms["top_share"].Culprit
	for _, want := range []string{"240 run(s)", "between 2026-04-20 09:00:00 +02:00 and 09:20:00 +02:00", "not in the log before the window", "app@10.0.0.9", "SELECT o.* FROM orders o JOIN items"} {
		if !strings.Contains(c, want) {
			t.Errorf("culprit %q lacks %q", c, want)
		}
	}
}

// A long statement is load in every minute it ran, not one entry in the
// minute it finished.
func TestLoadIsSpreadOverTheMinutesARunTook(t *testing.T) {
	var b strings.Builder
	entry(&b, time.Date(2026, 4, 20, 6, 0, 0, 0, time.UTC), 300, 0, 1, 1, "SELECT SLEEP(300);")
	entry(&b, time.Date(2026, 4, 20, 6, 0, 0, 0, time.UTC), 1, 0, 1, 1, "SELECT 1;")
	p := slowlog.Parse("s", strings.Split(b.String(), "\n")).Profile()
	if len(p.Busy) != 6 {
		t.Fatalf("%d minutes", len(p.Busy))
	}
	for i := 1; i < 5; i++ {
		if p.Busy[i] != 60 {
			t.Errorf("minute %d busy %v, want 60", i, p.Busy[i])
		}
	}
}
