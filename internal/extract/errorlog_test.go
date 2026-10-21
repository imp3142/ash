package extract_test

import (
	"os"
	"path/filepath"
	"testing"

	"ash/internal/derive"
	"ash/internal/extract"
)

// An attached error log is read by the same feature rules as pt-stalk's tail
// of it, in any server version's format, and says nothing about what it
// cannot see.
func TestErrorLogCapture(t *testing.T) {
	for _, tc := range []struct{ name, log, version string }{
		{"8.0", "2026-07-17T09:49:46.932209Z 0 [System] [MY-010931] [Server] /usr/sbin/mysqld: ready for connections. Version: '8.0.36-28'  socket: '/tmp/x.sock'  port: 3306\n" +
			"2026-07-17T09:52:00.000000Z 0 [Warning] [MY-012985] [InnoDB] A long semaphore wait:\n", "8.0.36-28"},
		{"5.7", "2019-01-01T12:00:00.000000Z 0 [Note] /usr/sbin/mysqld: ready for connections.\nVersion: '5.7.44-48'  socket: '/tmp/x.sock'  port: 3306\n" +
			"2019-01-01T12:05:00.000000Z 0 [Warning] InnoDB: A long semaphore wait:\n", "5.7.44-48"},
		{"5.5", "140304 12:10:31 [Note] /usr/sbin/mysqld: ready for connections.\nVersion: '5.5.62'  socket: '/tmp/x.sock'  port: 3306\n" +
			"140304 12:15:00  InnoDB: Warning: a long semaphore wait:\n", "5.5.62"},
	} {
		path := filepath.Join(t.TempDir(), "mysqld.err")
		os.WriteFile(path, []byte(tc.log), 0o644)
		if !extract.IsErrorLogFile(path) {
			t.Errorf("%s: not recognised", tc.name)
			continue
		}
		c, err := extract.OpenCapture(path, "")
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if c.Kind() != "error-log" || c.Span().From.IsZero() || !c.Span().To.After(c.Span().From) {
			t.Errorf("%s: kind %s, span %+v", tc.name, c.Kind(), c.Span())
		}
		res := derive.Install(extract.NewEngine(c, loadFeatures(t)))
		vals, err := res.Resolve("mysql.errorlog.version")
		if err != nil || len(vals) != 1 || vals[0].Str != tc.version {
			t.Errorf("%s: version = %+v %v", tc.name, vals, err)
		}
		v, err := res.Eval("{mysql.errorlog.has_semaphore_wait}")
		if err != nil || v.Missing || v.Num != 1 {
			t.Errorf("%s: semaphore wait = %+v %v", tc.name, v, err)
		}
		subs, _ := res.Resolve("mysql.errorlog.subsystems")
		if len(subs) != 1 || subs[0].Missing {
			t.Errorf("%s: subsystems = %+v", tc.name, subs)
		}
		// Not "no iostat file": there was no collection to have one.
		if vals, _ := res.Resolve("collection.has_iostat"); len(vals) == 0 || !vals[0].Missing {
			t.Errorf("%s: has_iostat = %+v, want missing", tc.name, vals)
		}
	}
}
