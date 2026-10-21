package parse

import (
	"testing"
	"time"
)

func TestErrorLogFormats(t *testing.T) {
	utc := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatal(err)
		}
		return v.UTC()
	}
	for _, tc := range []struct {
		line                              string
		at                                time.Time
		zoned                             bool
		severity, code, subsystem, prefix string
	}{
		{"2026-07-17T09:49:46.581439Z 0 [Warning] [MY-010068] [Server] CA certificate ca.pem is self signed.",
			utc("2026-07-17T09:49:46.581439Z"), true, "Warning", "MY-010068", "Server", "CA certificate"},
		{"2026-07-17T09:49:46.373716Z mysqld_safe Logging to '/data/msandbox.err'.",
			utc("2026-07-17T09:49:46.373716Z"), true, "", "", "mysqld_safe", "Logging to"},
		{"2019-01-01T12:00:00.123456Z 0 [Note] InnoDB: Buffer pool(s) load completed at 190101 12:00:00",
			utc("2019-01-01T12:00:00.123456Z"), true, "Note", "", "InnoDB", "Buffer pool(s)"},
		{"2019-01-01T12:00:00.123456+01:00 0 [ERROR] Slave SQL for channel '': Error 'Duplicate entry'",
			utc("2019-01-01T11:00:00.123456Z"), true, "Error", "", "", "Slave SQL"},
		{"2014-03-04 12:10:31 12345 [Note] InnoDB: Completed initialization of buffer pool",
			utc("2014-03-04T12:10:31Z"), false, "Note", "", "InnoDB", "Completed"},
		{"2014-03-04 12:10:31 7f7d0e1bd700 InnoDB: Error: Table \"mysql\".\"innodb_table_stats\" not found.",
			utc("2014-03-04T12:10:31Z"), false, "", "", "InnoDB", "Error: Table"},
		{"140304 12:10:31 [Note] Plugin 'FEDERATED' is disabled.",
			utc("2014-03-04T12:10:31Z"), false, "Note", "", "", "Plugin"},
		{"140304  2:10:31  InnoDB: Initializing buffer pool, size = 128.0M",
			utc("2014-03-04T02:10:31Z"), false, "", "", "InnoDB", "Initializing"},
		{"2019-01-01 12:00:00 0 [Warning] WSREP: Failed to prepare for incremental state transfer",
			utc("2019-01-01T12:00:00Z"), false, "Warning", "", "WSREP", "Failed"},
	} {
		ev, ok := ParseLogLine(tc.line)
		if !ok {
			t.Errorf("not parsed: %s", tc.line)
			continue
		}
		if !ev.Time.Equal(tc.at) || ev.Zoned != tc.zoned || ev.Severity != tc.severity || ev.Code != tc.code ||
			ev.Subsystem != tc.subsystem || len(ev.Message) < len(tc.prefix) || ev.Message[:len(tc.prefix)] != tc.prefix {
			t.Errorf("%s\n  got %+v", tc.line, ev)
		}
	}
	for _, not := range []string{
		"2026_09_10_10_16_20 Threads_running 4",
		"12:00:00 UTC - mysqld got signal 11 ;",
		"TS 1757499380.004958457 2026-09-10 10:16:20",
		"2019-01-01 12:00:00 just a timestamped line",
	} {
		if _, ok := ParseLogLine(not); ok {
			t.Errorf("parsed as an error-log entry: %s", not)
		}
	}
}

func TestErrorLogEntriesSpanContinuations(t *testing.T) {
	lines := []string{
		"2019-01-01T12:00:00.000000Z 0 [ERROR] mysqld got signal 11 ;",
		"12:00:00 UTC - mysqld got signal 11 ;",
		"stack_bottom = 0 thread_stack 0x40000",
		"",
		"2019-01-01T12:00:05.000000Z 0 [Note] InnoDB: Starting crash recovery.",
	}
	evs := ParseErrorLog(lines)
	if len(evs) != 2 || evs[0].Lines != 3 || evs[1].Line != 4 {
		t.Fatalf("entries = %+v", evs)
	}
	if !LooksLikeErrorLog(lines) {
		t.Error("a crash log is an error log")
	}
	if LooksLikeErrorLog([]string{"TS 1757499380.0 2026-09-10 10:16:20", "Threads_running 4", "TS 1757499381.0 2026-09-10 10:16:21"}) {
		t.Error("a pt-stalk sample file is not an error log")
	}
}
