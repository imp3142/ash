package parse

import (
	"testing"
	"time"
)

func TestDmesgStamps(t *testing.T) {
	for _, tc := range []struct {
		line string
		kind DmesgStampKind
		when time.Time
		rest string
	}{
		{"[    3.141590] EXT4-fs (dm-0): mounted", DmesgUptime, time.Time{}, "EXT4-fs (dm-0): mounted"},
		{"[Mo Apr 20 10:58:28 2026] Linux version 5.14", DmesgClock, time.Date(2026, 4, 20, 10, 58, 28, 0, time.UTC), "Linux version 5.14"},
		{"[Mon Apr 20 10:58:28 2026] x", DmesgClock, time.Date(2026, 4, 20, 10, 58, 28, 0, time.UTC), "x"},
		{"[pon kwi 20 10:58:28 2026] x", DmesgClock, time.Date(2026, 4, 20, 10, 58, 28, 0, time.UTC), "x"},
		{"[mar. déc.  1 01:02:03 2026] x", DmesgClock, time.Date(2026, 12, 1, 1, 2, 3, 0, time.UTC), "x"},
		{"2026-04-20T10:58:28,123456+02:00 x", DmesgZoned, time.Date(2026, 4, 20, 8, 58, 28, 0, time.UTC), "x"},
		{"Apr 20 10:58:28 db1 kernel: Out of memory", DmesgClock, time.Date(2026, 4, 20, 10, 58, 28, 0, time.UTC), "Out of memory"},
	} {
		st, ok := ParseDmesgLine(tc.line, 2026)
		if !ok || st.Kind != tc.kind || !st.Time.Equal(tc.when) || st.Rest != tc.rest {
			t.Errorf("%q: got %+v, %v", tc.line, st, ok)
		}
	}
	// Other tools stamp ISO times too; dmesg's ISO form carries microseconds
	// after a comma.
	if _, ok := ParseDmesgLine("2026-05-07T12:59:14+02:00 WRN Verbose and just-key are mutually exclusive", 2026); ok {
		t.Error("a pmm-dump log line is not a kernel-log line")
	}
	if _, ok := ParseDmesgLine("Apr 20 10:58:28 db1 sshd[1]: Accepted", 2026); ok {
		t.Error("a syslog line from another program is not a kernel-log line")
	}
}
