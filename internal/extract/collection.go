// Package extract turns a pt-stalk collection directory into feature values,
// driven by the JSON rules in features/.
package extract

import (
	"bufio"
	"fmt"
	"math"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"ash/internal/parse"
)

// tsPrefix matches the "2026_09_10_10_16_20-" prefix pt-stalk puts on every
// per-iteration file.
var tsPrefix = regexp.MustCompile(`^(\d{4}_\d{2}_\d{2}_\d{2}_\d{2}_\d{2})-(.*)$`)

// File is one file of a collection.
type File struct {
	Rel    string // path relative to the collection root
	Prefix string // pt-stalk iteration prefix, "" for one-off files
	Kind   string // file name with the prefix stripped, e.g. "iostat"
	Time   time.Time
	Size   int64

	lines []string
	path  string
	read  bool
	err   error
}

// Lines reads and caches the file's contents.
func (f *File) Lines() ([]string, error) {
	if !f.read {
		f.read = true
		b, err := readMaybeGzip(f.path)
		if err != nil {
			f.err = err
		} else {
			text := strings.ReplaceAll(string(b), "\r\n", "\n")
			text = strings.TrimSuffix(text, "\n")
			if text == "" {
				f.lines = nil
			} else {
				f.lines = strings.Split(text, "\n")
			}
		}
	}
	return f.lines, f.err
}

// Collection is a pt-stalk (or pt-pmp/pt-summary) output directory.
type Collection struct {
	Dir      string
	Files    []*File
	Prefixes []string
	Day      time.Time // date of the first iteration, anchors HH:MM:SS clocks
	// Service is the MySQL service a PMM capture is about; empty for pt-stalk.
	Service string
	// Zone is the captured host's time zone as a fixed offset, read from a
	// TS marker; time.Local when no marker says (see HostZone).
	Zone *time.Location

	byKind map[string][]*File
	pmm    *pmmDump  // set when the collection is a pmm-dump
	errlog *errorLog // set when the collection is an attached error log
	dmesg  *dmesgLog // set when the collection is an attached kernel log
	slow   *slowLog  // set when the collection is an attached slow query log
}

// single reports whether the capture is one attached file -- an error log,
// a kernel log, a slow query log -- rather than a collection of captures.
func (c *Collection) single() bool { return c.errlog != nil || c.dmesg != nil || c.slow != nil }

// IsPMM reports whether the collection is a pmm-dump rather than pt-stalk output.
func (c *Collection) IsPMM() bool { return c.pmm != nil }

// OpenCapture opens one capture: a pt-stalk directory, or one MySQL service of
// a pmm-dump. service is ignored for pt-stalk, and may be empty for a dump
// that holds a single MySQL service.
func OpenCapture(dir, service string) (*Collection, error) {
	if st, err := os.Stat(dir); err == nil && st.Mode().IsRegular() {
		switch LogKind(dir) {
		case "slow-log":
			return openSlowLog(dir)
		case "dmesg":
			return openDmesg(dir)
		}
		return openErrorLog(dir)
	}
	if IsPMMDump(dir) {
		return openPMM(dir, service)
	}
	return Open(dir)
}

// Open indexes a collection directory. Sub-directories (samples/) are indexed
// too, one level deep, which is where pt-mysql-summary keeps its raw captures.
func Open(dir string) (*Collection, error) {
	if IsPMMDump(dir) {
		return openPMM(dir, "")
	}
	st, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("%s: not a directory", dir)
	}
	c := &Collection{Dir: dir, byKind: map[string][]*File{}}
	seen := map[string]bool{}
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path == dir {
				return nil
			}
			if strings.Count(strings.TrimPrefix(path, dir), string(os.PathSeparator)) > 1 {
				return fs.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		info, ierr := d.Info()
		f := &File{Rel: rel, path: path, Kind: filepath.Base(rel)}
		if ierr == nil {
			f.Size = info.Size()
		}
		if m := tsPrefix.FindStringSubmatch(filepath.Base(rel)); m != nil {
			f.Prefix = m[1]
			f.Kind = m[2]
			if !seen[f.Prefix] {
				seen[f.Prefix] = true
				c.Prefixes = append(c.Prefixes, f.Prefix)
			}
		}
		c.Files = append(c.Files, f)
		return nil
	})
	if err != nil {
		return nil, err
	}
	// File-name prefixes are the captured host's wall clock. Read in the
	// zone of the machine running ASH they would sit hours away from the
	// TS-dated captures of the same iteration whenever the zones differ.
	c.Zone = HostZone(c.Files)
	for _, f := range c.Files {
		if f.Prefix == "" {
			continue
		}
		if t, perr := time.ParseInLocation("2006_01_02_15_04_05", f.Prefix, c.Zone); perr == nil {
			f.Time = t
		}
	}
	sort.Strings(c.Prefixes)
	sort.Slice(c.Files, func(i, j int) bool {
		if c.Files[i].Prefix != c.Files[j].Prefix {
			return c.Files[i].Prefix < c.Files[j].Prefix
		}
		return c.Files[i].Rel < c.Files[j].Rel
	})
	for _, f := range c.Files {
		c.byKind[f.Kind] = append(c.byKind[f.Kind], f)
	}
	if len(c.Prefixes) > 0 {
		if t, perr := time.ParseInLocation("2006_01_02_15_04_05", c.Prefixes[0], c.Zone); perr == nil {
			c.Day = t
		}
	}
	if c.Day.IsZero() {
		c.Day = st.ModTime()
	}
	return c, nil
}

// Match resolves a rule's `file` glob, in iteration order. The glob is matched
// against the prefix-stripped name ("iostat"), the plain base name and the
// path relative to the collection root, so a rule can say "*-iostat",
// "iostat" or "samples/mysql-status".
func (c *Collection) Match(glob string) []*File {
	if glob == "" {
		return nil
	}
	if fs, ok := c.byKind[strings.TrimPrefix(glob, "*-")]; ok && !strings.ContainsAny(strings.TrimPrefix(glob, "*-"), "*?[") {
		return fs
	}
	var out []*File
	for _, f := range c.Files {
		if globMatch(glob, f.Kind) || globMatch(glob, filepath.Base(f.Rel)) || globMatch(glob, f.Rel) {
			out = append(out, f)
		}
	}
	return out
}

func globMatch(pat, name string) bool {
	ok, err := filepath.Match(pat, name)
	return err == nil && ok
}

// End is the time of the newest iteration: the far edge of the window the
// collection observed. It is what a timestamp found inside a capture has to be
// compared against to decide whether the thing it describes happened during
// the incident or long before it.
func (c *Collection) End() time.Time {
	if c.single() {
		return c.Span().To
	}
	end := c.Day
	for _, f := range c.Files {
		if f.Time.After(end) {
			end = f.Time
		}
	}
	return end
}

// Trigger returns the pt-stalk invocation line, which records what the
// collection was watching (--function/--variable/--threshold) and its
// --interval, needed to turn counters into rates.
func (c *Collection) Trigger() string {
	for _, f := range c.Match("*-trigger") {
		lines, err := f.Lines()
		if err != nil {
			continue
		}
		for _, ln := range lines {
			if strings.Contains(ln, "pt-stalk ran with") {
				return ln
			}
		}
	}
	return ""
}

var intervalRe = regexp.MustCompile(`--interval=(\d+(?:\.\d+)?)`)

// Interval is the sampling interval in seconds, read from the trigger line and
// defaulting to pt-stalk's own default of 1s.
func (c *Collection) Interval() float64 {
	if c.pmm != nil {
		return c.pmm.scrapeStep()
	}
	if m := intervalRe.FindStringSubmatch(c.Trigger()); m != nil {
		var v float64
		if _, err := fmt.Sscanf(m[1], "%g", &v); err == nil && v > 0 {
			return v
		}
	}
	return 1
}

// HostZone is the captured host's UTC offset. A pt-stalk TS marker carries
// the same instant twice -- "TS 1686296794.805 2023-06-09 07:46:34", the
// epoch and the host's wall clock -- so their difference is the host's
// offset, rounded to the quarter hour every real zone keeps to. Without a
// marker the offset is unknown and the local zone is the fallback.
func HostZone(files []*File) *time.Location {
	for _, f := range files {
		if f.Prefix == "" || f.path == "" {
			continue
		}
		if off, ok := tsOffset(f.path); ok {
			if off == 0 {
				return time.UTC
			}
			return time.FixedZone(zoneName(off), off)
		}
	}
	return time.Local
}

// tsOffset reads the first TS marker near the top of a file.
func tsOffset(path string) (int, bool) {
	fh, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer fh.Close()
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for n := 0; n < 5 && sc.Scan(); n++ {
		line := sc.Text()
		at, ok := parse.IsTSLine(line)
		if !ok {
			continue
		}
		wall, ok := parse.TSWall(line)
		if !ok {
			return 0, false
		}
		off := int(math.Round(wall.Sub(at).Seconds()/900)) * 900
		if off > 14*3600 || off < -12*3600 {
			return 0, false
		}
		return off, true
	}
	return 0, false
}

func zoneName(off int) string {
	sign := '+'
	if off < 0 {
		sign, off = '-', -off
	}
	return fmt.Sprintf("UTC%c%02d:%02d", sign, off/3600, off%3600/60)
}

// HostLoc is the zone to read the captured host's wall-clock text in.
func (c *Collection) HostLoc() *time.Location {
	if c == nil || c.Zone == nil {
		return time.Local
	}
	return c.Zone
}
