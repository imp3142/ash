package parse

import (
	"regexp"
	"strings"
	"time"
)

// LogEvent is one entry of a MySQL error log. An entry is a line that starts
// with a timestamp, plus the lines after it that do not: a stack trace, an
// InnoDB monitor dump, a multi-line SQL statement.
//
// The log's format changed across versions, and a ticket's attachments come
// from any of them:
//
//	8.0+   2026-07-17T09:49:46.581439Z 0 [Warning] [MY-010068] [Server] CA certificate ca.pem is self signed.
//	5.7    2019-01-01T12:00:00.123456Z 0 [Note] InnoDB: Buffer pool(s) load completed
//	       2019-01-01T12:00:00.123456+01:00 0 [Note] ...        (log_timestamps=SYSTEM)
//	5.6    2014-03-04 12:10:31 12345 [Note] InnoDB: Completed initialization
//	       2014-03-04 12:10:31 7f7d0e1bd700 InnoDB: Error: ...  (InnoDB's own lines)
//	5.5    140304 12:10:31 [Note] Plugin 'FEDERATED' is disabled.
//	       140304  2:10:31  InnoDB: Initializing buffer pool
//	MariaDB 2019-01-01 12:00:00 0 [Note] ...                    (as 5.6)
//
// 8.0 carries an error code and a subsystem in brackets; 5.x carries neither,
// and InnoDB, WSREP and friends prefix the message instead ("InnoDB: ...").
type LogEvent struct {
	Time time.Time
	// Zoned is true when the line said its zone (8.0, and 5.7 with a Z or
	// an offset). 5.6 and older print local time without saying which, so
	// Time is that wall clock read as UTC and cannot be placed exactly
	// against a capture from another machine.
	Zoned bool
	// Thread is the connection or thread id, or the program that wrote the
	// line (mysqld_safe).
	Thread string
	// Severity is Error, Warning, Note or System; empty when the line had
	// none (5.5's InnoDB lines).
	Severity  string
	Code      string // MY-010068; 8.0 only
	Subsystem string // Server, InnoDB, Repl, WSREP, mysqld_safe...
	Message   string
	// Line is the index of the entry's first line in the file, and Lines
	// how many lines it spans.
	Line  int
	Lines int
}

var (
	// ISO dates: 8.0, 5.7, 5.6 and MariaDB.
	logISORe = regexp.MustCompile(`^(\d{4}-\d\d-\d\d)[T ](\d\d:\d\d:\d\d(?:\.\d+)?)(Z|[+-]\d\d:?\d\d)?\s+(.*)$`)
	// 5.5 and older: YYMMDD and an hour that may be space-padded.
	logOldRe = regexp.MustCompile(`^(\d{6})\s+(\d{1,2}:\d\d:\d\d)\s+(.*)$`)
	// What follows the timestamp: a thread id (decimal, or hex for 5.6's
	// InnoDB lines) or the program name.
	logThreadRe   = regexp.MustCompile(`^([0-9a-fA-F]+|mysqld_safe|mysqld)\s+(.*)$`)
	logBracketRe  = regexp.MustCompile(`^\[([A-Za-z]+)\]\s*(.*)$`)
	logCodeRe     = regexp.MustCompile(`^\[(MY-\d+)\]\s*(.*)$`)
	logPrefixedRe = regexp.MustCompile(`^([A-Z][A-Za-z]+):\s+(.*)$`)
)

var logSeverities = map[string]string{
	"error": "Error", "warning": "Warning", "note": "Note", "system": "System", "info": "Note",
}

// ParseLogLine reads one error-log line. ok is false for a line that does not
// start an entry: a continuation, or not an error log at all.
func ParseLogLine(line string) (ev LogEvent, ok bool) {
	var rest string
	if m := logISORe.FindStringSubmatch(line); m != nil {
		ts := m[1] + "T" + m[2]
		zone := m[3]
		if zone != "" && zone != "Z" && !strings.Contains(zone, ":") {
			zone = zone[:3] + ":" + zone[3:]
		}
		if zone == "" {
			t, err := time.ParseInLocation("2006-01-02T15:04:05.999999999", ts, time.UTC)
			if err != nil {
				return ev, false
			}
			ev.Time = t
		} else {
			t, err := time.Parse(time.RFC3339Nano, ts+zone)
			if err != nil {
				return ev, false
			}
			ev.Time, ev.Zoned = t.UTC(), true
		}
		rest = m[4]
	} else if m := logOldRe.FindStringSubmatch(line); m != nil {
		clock := m[2]
		if len(clock) == 7 {
			clock = "0" + clock
		}
		t, err := time.ParseInLocation("060102 15:04:05", m[1]+" "+clock, time.UTC)
		if err != nil {
			return ev, false
		}
		ev.Time = t
		rest = m[3]
	} else {
		return ev, false
	}

	if m := logThreadRe.FindStringSubmatch(rest); m != nil {
		ev.Thread, rest = m[1], m[2]
		if ev.Thread == "mysqld_safe" || ev.Thread == "mysqld" {
			ev.Subsystem = ev.Thread
		}
	}
	if m := logBracketRe.FindStringSubmatch(rest); m != nil {
		if s, known := logSeverities[strings.ToLower(m[1])]; known {
			ev.Severity, rest = s, m[2]
		}
	}
	if m := logCodeRe.FindStringSubmatch(rest); m != nil {
		ev.Code, rest = m[1], m[2]
		if m := logBracketRe.FindStringSubmatch(rest); m != nil {
			ev.Subsystem, rest = m[1], m[2]
		}
	} else if m := logPrefixedRe.FindStringSubmatch(rest); m != nil && ev.Subsystem == "" {
		ev.Subsystem, rest = m[1], m[2]
	}
	ev.Message = rest
	// A timestamp alone is not an error log line: pt-stalk and the OS write
	// timestamps too. It needs a severity, a code, a known writer or a
	// subsystem prefix.
	if ev.Severity == "" && ev.Code == "" && ev.Subsystem == "" {
		return ev, false
	}
	return ev, true
}

// ParseErrorLog reads a whole error log into entries.
func ParseErrorLog(lines []string) []LogEvent {
	var out []LogEvent
	for i, ln := range lines {
		ev, ok := ParseLogLine(ln)
		if !ok {
			if len(out) > 0 && strings.TrimSpace(ln) != "" {
				out[len(out)-1].Lines++
			}
			continue
		}
		ev.Line, ev.Lines = i, 1
		out = append(out, ev)
	}
	return out
}

// LooksLikeErrorLog reports whether the first lines of a file read as a
// MySQL error log of any version: most timestamped lines parse as entries.
func LooksLikeErrorLog(lines []string) bool {
	entries, stamped := 0, 0
	for _, ln := range lines {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		if logISORe.MatchString(ln) || logOldRe.MatchString(ln) {
			stamped++
			if _, ok := ParseLogLine(ln); ok {
				entries++
			}
		}
	}
	return entries >= 2 && entries*2 >= stamped
}
