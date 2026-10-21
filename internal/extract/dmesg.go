package extract

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"ash/internal/parse"
)

// A kernel log attached on its own -- dmesg, dmesg -T, the kernel lines of
// syslog -- is presented to the feature rules as the "dmesg" file pt-stalk
// collects, so every os.dmesg.* rule reads it unchanged. Its span is what
// its stamps say: wall clock with no zone for dmesg -T and syslog, exact for
// ISO stamps, and unknown for seconds since boot (the log then says only how
// long after boot each line was written).

// dmesgLog is what a kernel-log capture keeps beyond its file.
type dmesgLog struct {
	from, to time.Time
	zoned    bool
	// boot is set when the log starts with the kernel booting: everything
	// before that moment is not in it.
	boot bool
	// uptime is set when the stamps are seconds since boot.
	uptime bool
}

// IsDmesgFile reports whether path is a kernel log, plain or gzipped.
func IsDmesgFile(path string) bool {
	lines, ok := peekLines(path)
	return ok && parse.LooksLikeDmesg(lines)
}

// peekLines reads the start of a file, decompressing it when gzipped.
func peekLines(path string) ([]string, bool) {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
		return nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	r, err := maybeGunzip(f)
	if err != nil {
		return nil, false
	}
	var lines []string
	sc := bufio.NewScanner(io.LimitReader(r, errorLogPeek))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() && len(lines) < 400 {
		lines = append(lines, sc.Text())
	}
	return lines, true
}

// openDmesg opens a kernel log as a capture.
func openDmesg(path string) (*Collection, error) {
	f := &File{Rel: filepath.Base(path), Kind: "dmesg", path: path}
	if st, err := os.Stat(path); err == nil {
		f.Size = st.Size()
		f.Time = st.ModTime()
	}
	lines, err := f.Lines()
	if err != nil {
		return nil, err
	}
	d := &dmesgLog{}
	year := 0
	if !f.Time.IsZero() {
		year = f.Time.Year()
	}
	seen := false
	for i, ln := range lines {
		st, ok := parse.ParseDmesgLine(ln, year)
		if !ok {
			continue
		}
		if !seen {
			seen = true
			d.boot = i < 5 && bootLine(st.Rest)
		}
		switch st.Kind {
		case parse.DmesgUptime:
			d.uptime = true
		case parse.DmesgClock, parse.DmesgZoned:
			if st.Time.IsZero() {
				continue
			}
			if d.from.IsZero() || st.Time.Before(d.from) {
				d.from = st.Time
			}
			if st.Time.After(d.to) {
				d.to = st.Time
			}
			d.zoned = st.Kind == parse.DmesgZoned
		}
	}
	if !seen {
		return nil, fmt.Errorf("%s: no kernel-log lines", path)
	}
	c := &Collection{Dir: path, Files: []*File{f}, byKind: map[string][]*File{"dmesg": {f}}, dmesg: d}
	c.Day = d.from
	return c, nil
}

func bootLine(msg string) bool {
	return len(msg) >= 13 && msg[:13] == "Linux version"
}

// DmesgFromBoot reports whether a kernel-log capture starts at the kernel's
// boot, so that it cannot hold anything from before it.
func (c *Collection) DmesgFromBoot() bool { return c.dmesg != nil && c.dmesg.boot }
