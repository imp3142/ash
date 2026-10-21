package extract

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"ash/internal/lockdump"
	"ash/internal/parse"
)

// A MySQL error log attached to a ticket on its own is a capture like any
// other. It is presented to the feature rules as the file pt-stalk would
// have written, "<prefix>-log_error", so every rule that reads pt-stalk's
// tail of the error log reads the attached log unchanged; what the log
// cannot have -- metrics, status, configuration -- is simply missing, and
// the classifiers that need it say so.
//
// An attached log is usually far longer than pt-stalk's tail, and may reach
// back months: its span is reported with it, and the entries keep their
// times so an explanation can say when something was logged.

// errorLogPeek is how much of a file is read to decide whether it is an
// error log.
const errorLogPeek = 64 << 10

// IsErrorLogFile reports whether path is a MySQL error log, of any version,
// plain or gzipped.
func IsErrorLogFile(path string) bool {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	r, err := maybeGunzip(f)
	if err != nil {
		return false
	}
	var lines []string
	sc := bufio.NewScanner(io.LimitReader(r, errorLogPeek))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() && len(lines) < 400 {
		lines = append(lines, sc.Text())
	}
	// A log can also reach ASH as InnoDB's dumps alone -- deadlocks or the
	// lock monitor, with every dated line cut away when it was pasted or
	// grepped out. It is still the error log's content.
	return parse.LooksLikeErrorLog(lines) || lockdump.Looks(lines)
}

// maybeGunzip returns a reader of the file's content, decompressed when it
// starts with the gzip magic: rotated logs are often compressed.
func maybeGunzip(f *os.File) (io.Reader, error) {
	br := bufio.NewReader(f)
	magic, _ := br.Peek(2)
	if bytes.Equal(magic, []byte{0x1f, 0x8b}) {
		return gzip.NewReader(br)
	}
	return br, nil
}

// errorLog is what an error-log capture keeps beyond its one file.
type errorLog struct {
	events []parse.LogEvent
	zoned  bool
	// undated is set for a log holding only InnoDB dumps, with no dated
	// line left: what it shows is real, but not when.
	undated bool
}

// openErrorLog opens an error log as a capture.
func openErrorLog(path string) (*Collection, error) {
	f := &File{Rel: filepath.Base(path), Kind: "log_error", path: path}
	if st, err := os.Stat(path); err == nil {
		f.Size = st.Size()
	}
	lines, err := f.Lines()
	if err != nil {
		return nil, err
	}
	evs := parse.ParseErrorLog(lines)
	if len(evs) == 0 {
		if !lockdump.Looks(lines) {
			return nil, fmt.Errorf("%s: no MySQL error-log entries", path)
		}
		return &Collection{Dir: path, Files: []*File{f}, byKind: map[string][]*File{"log_error": {f}},
			errlog: &errorLog{undated: true}}, nil
	}
	c := &Collection{Dir: path, Files: []*File{f}, byKind: map[string][]*File{"log_error": {f}},
		errlog: &errorLog{events: evs, zoned: evs[0].Zoned}}
	c.Day = evs[0].Time
	return c, nil
}

// IsErrorLog reports whether the collection is an attached error log.
func (c *Collection) IsErrorLog() bool { return c.errlog != nil }

// LogEvents are an error-log capture's entries; nil for other captures.
func (c *Collection) LogEvents() []parse.LogEvent {
	if c.errlog == nil {
		return nil
	}
	return c.errlog.events
}

// readMaybeGzip reads a whole file, decompressing it when it is gzipped.
func readMaybeGzip(path string) ([]byte, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	r, err := maybeGunzip(fh)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

// Kind names what sort of capture this is: "pt-stalk", "pmm-dump" or
// "error-log".
func (c *Collection) Kind() string {
	switch {
	case c.pmm != nil:
		return "pmm-dump"
	case c.errlog != nil:
		return "error-log"
	case c.dmesg != nil:
		return "dmesg"
	case c.slow != nil:
		return "slow-log"
	}
	return "pt-stalk"
}

// Span is the stretch of time a capture observed. Attachments of one ticket
// are often from different moments -- a dump of the last day, a pt-stalk
// run triggered at the incident, a log reaching back months -- and the span
// says which. Zoned is false when the times are a wall clock of unknown
// zone (5.6 and older error logs), so they cannot be lined up exactly with
// another machine's.
type Span struct {
	From, To time.Time
	Zoned    bool
}

func (c *Collection) Span() Span {
	switch {
	case c.errlog != nil && c.errlog.undated:
		return Span{}
	case c.dmesg != nil:
		return Span{From: c.dmesg.from, To: c.dmesg.to, Zoned: c.dmesg.zoned}
	case c.slow != nil:
		return Span{From: c.slow.from, To: c.slow.to, Zoned: c.slow.zoned}
	case c.errlog != nil:
		evs := c.errlog.events
		return Span{From: evs[0].Time, To: evs[len(evs)-1].Time, Zoned: c.errlog.zoned}
	case c.pmm != nil:
		if from, to, ok := c.pmm.requested(); ok {
			return Span{From: from, To: to, Zoned: true}
		}
		return Span{From: c.Day, To: c.Day, Zoned: true}
	}
	// pt-stalk: its prefixes are the host's wall clock, zone unsaid. The
	// last iteration lasts --run-time, 30 s by default.
	end := c.End()
	if len(c.Prefixes) > 0 {
		end = end.Add(30 * time.Second)
	}
	return Span{From: wall(c.Day), To: wall(end)}
}

// wall keeps a clock reading and drops the zone it was read in: pt-stalk's
// prefixes were parsed in the analyst's zone, but they are the host's clock.
func wall(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
}
