package parse

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Block is one repeated snapshot inside a pt-stalk output file.
type Block struct {
	Index int
	Time  time.Time
	Lines []string
}

var tsLine = regexp.MustCompile(`^TS\s+(\d+)(?:\.(\d+))?\s`)
var clockRe = regexp.MustCompile(`\b(\d{1,2}):(\d{2}):(\d{2})\b`)

var tsWallRe = regexp.MustCompile(`^TS\s+\d+(?:\.\d+)?\s+(\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2})`)

// TSWall reads the wall-clock half of a TS marker -- "2026-09-10 10:16:21" in
// "TS 1789028181.003719328 2026-09-10 10:16:21" -- as a zone-less time,
// stored in UTC.
//
// The epoch half is an absolute instant; the wall-clock half is what the
// captured host's clock read, in that host's zone. MySQL's DATETIME columns
// (trx_started, trx_wait_started) are that same host's wall clock, so the two
// are compared directly. Comparing a DATETIME with the epoch instead needs the
// host's zone, which a capture does not record -- and reading the DATETIME in
// the zone of the machine running ASH makes every age wrong by the
// difference between the two zones.
func TSWall(line string) (time.Time, bool) {
	m := tsWallRe.FindStringSubmatch(line)
	if m == nil {
		return time.Time{}, false
	}
	return DateTimeIn(m[1], time.UTC)
}

// IsTSLine reports whether a line is a pt-stalk snapshot marker, e.g.
// "TS 1789028181.003719328 2026-09-10 10:16:21".
func IsTSLine(line string) (time.Time, bool) {
	m := tsLine.FindStringSubmatch(line)
	if m == nil {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	nsec := int64(0)
	if m[2] != "" {
		frac := (m[2] + "000000000")[:9]
		nsec, _ = strconv.ParseInt(frac, 10, 64)
	}
	return time.Unix(sec, nsec), true
}

// TSBlocks splits a file collected as `while ...; do echo TS $(date ...); cat
// /proc/x; done` into its snapshots. Lines before the first TS marker are
// returned as an untimestamped leading block only when there is no marker at
// all, so single-shot files parse as one block.
func TSBlocks(lines []string) []Block {
	var blocks []Block
	cur := Block{Index: -1}
	for _, ln := range lines {
		if t, ok := IsTSLine(ln); ok {
			if cur.Index >= 0 {
				blocks = append(blocks, cur)
			}
			cur = Block{Index: len(blocks), Time: t}
			continue
		}
		if cur.Index < 0 {
			cur = Block{Index: 0}
		}
		cur.Lines = append(cur.Lines, ln)
	}
	if cur.Index >= 0 || len(cur.Lines) > 0 {
		if cur.Index < 0 {
			cur.Index = 0
		}
		blocks = append(blocks, cur)
	}
	return blocks
}

// DelimBlocks splits on a delimiter line (e.g. "^top - " for top, "^Device"
// for iostat). The delimiter line itself starts the block and is kept as
// Lines[0] so rules can read values out of it. A wall-clock time in the
// delimiter line is used as the block time.
func DelimBlocks(lines []string, delim *regexp.Regexp, day time.Time) []Block {
	var blocks []Block
	cur := Block{Index: -1}
	for _, ln := range lines {
		if delim.MatchString(ln) {
			if cur.Index >= 0 {
				blocks = append(blocks, cur)
			}
			cur = Block{Index: len(blocks), Time: ClockOn(day, ln)}
		}
		if cur.Index < 0 {
			continue // preamble before the first delimiter
		}
		cur.Lines = append(cur.Lines, ln)
	}
	if cur.Index >= 0 {
		blocks = append(blocks, cur)
	}
	return blocks
}

// ClockOn extracts an HH:MM:SS wall clock from a line and anchors it to day.
// Returns the zero time when the line carries no clock.
func ClockOn(day time.Time, line string) time.Time {
	m := clockRe.FindStringSubmatch(line)
	if m == nil {
		return time.Time{}
	}
	h, _ := strconv.Atoi(m[1])
	mi, _ := strconv.Atoi(m[2])
	s, _ := strconv.Atoi(m[3])
	if day.IsZero() {
		day = time.Unix(0, 0).UTC()
	}
	if strings.Contains(line, " PM") && h < 12 {
		h += 12
	}
	return time.Date(day.Year(), day.Month(), day.Day(), h, mi, s, 0, day.Location())
}

// StripClock removes a leading "HH:MM:SS" (plus an "AM"/"PM" token) from a
// line and returns the remaining fields. sysstat tools print the timestamp as
// the first column, and under a 12-hour locale as the first two columns, which
// would otherwise shift every field index.
func StripClock(line string) (time.Time, []string, bool) {
	f := Fields(line)
	if len(f) == 0 {
		return time.Time{}, nil, false
	}
	m := clockRe.FindStringSubmatch(f[0])
	if m == nil || !strings.HasPrefix(f[0], m[0]) {
		return time.Time{}, nil, false
	}
	rest := f[1:]
	h, _ := strconv.Atoi(m[1])
	mi, _ := strconv.Atoi(m[2])
	s, _ := strconv.Atoi(m[3])
	if len(rest) > 0 && (rest[0] == "AM" || rest[0] == "PM") {
		if rest[0] == "PM" && h < 12 {
			h += 12
		}
		rest = rest[1:]
	}
	return time.Date(0, 1, 1, h, mi, s, 0, time.UTC), rest, true
}

// KV is one key/value pair read out of a table or a key/value file.
type KV struct {
	Key   string
	Value string
}

var boxHeader = regexp.MustCompile(`^\|\s*Variable_name\s*\|`)

// BoxBlocks parses the repeated `mysqladmin ext -v` box tables that pt-stalk
// writes to <ts>-mysqladmin: one block per iteration, each a full SHOW GLOBAL
// STATUS. Values that span lines (Caching_sha2_password_rsa_public_key) are
// joined back together.
func BoxBlocks(lines []string) [][]KV {
	var blocks [][]KV
	var cur []KV
	var pending *KV
	flush := func() {
		if cur != nil {
			blocks = append(blocks, cur)
			cur = nil
		}
	}
	for _, ln := range lines {
		if strings.HasPrefix(ln, "+-") {
			continue
		}
		if boxHeader.MatchString(ln) {
			flush()
			cur = []KV{}
			pending = nil
			continue
		}
		if cur == nil {
			continue
		}
		if pending != nil {
			body, done := trimRowEnd(ln)
			pending.Value += "\n" + body
			if done {
				pending.Value = strings.TrimSpace(pending.Value)
				cur = append(cur, *pending)
				pending = nil
			}
			continue
		}
		if !strings.HasPrefix(ln, "|") {
			continue
		}
		inner := strings.TrimPrefix(ln, "|")
		bar := strings.Index(inner, "|")
		if bar < 0 {
			continue
		}
		kv := KV{Key: strings.TrimSpace(inner[:bar])}
		body, done := trimRowEnd(inner[bar+1:])
		kv.Value = body
		if done {
			kv.Value = strings.TrimSpace(kv.Value)
			cur = append(cur, kv)
		} else {
			pending = &kv
		}
	}
	flush()
	return blocks
}

// trimRowEnd strips the closing "|" of a box-table row, reporting whether it
// was there (i.e. whether the row is complete).
func trimRowEnd(s string) (string, bool) {
	t := strings.TrimRight(s, " \t\r")
	if strings.HasSuffix(t, "|") {
		return strings.TrimSuffix(t, "|"), true
	}
	return s, false
}

// Record is one row of MySQL `\G` (vertical) output.
type Record struct {
	Sample int
	Time   time.Time
	// Wall is the snapshot's wall-clock time on the captured host, from the
	// TS marker's second half, as a zone-less reading (stored in UTC). MySQL's
	// DATETIME columns are wall clock on the same host, so an age is Wall
	// minus the column read the same way -- see TSWall.
	Wall   time.Time
	Block  string // the query or statement the rows belong to
	Line   int    // 1-based line of the row's marker in the file
	Fields map[string]string
	Order  []string
}

func (r *Record) Get(name string) (string, bool) {
	if v, ok := r.Fields[name]; ok {
		return v, true
	}
	// Field names differ in case between performance_schema and SHOW output.
	for k, v := range r.Fields {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	return "", false
}

var (
	rowMarker  = regexp.MustCompile(`^\*+\s+(\d+)\.\s+row\s+\*+$`)
	fieldStart = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_@.$]*):\s?(.*)$`)
)

// Records parses vertical output. A file may hold several statements' results
// interleaved (pt-stalk's -ps-locks-transactions and -replica-status cycle
// four queries per iteration); the statement text becomes Record.Block, and
// each repeat of a given statement starts a new sample. Files with TS markers
// take their sample index and timestamp from those instead.
func Records(lines []string) []Record {
	var out []Record
	var cur *Record
	var lastField string
	block := ""
	sampleOf := map[string]int{}
	sample := 0
	haveTS := false
	var ts, wall time.Time

	push := func() {
		if cur != nil {
			out = append(out, *cur)
			cur = nil
		}
	}
	prevBlank := true
	for i, ln := range lines {
		blank := strings.TrimSpace(ln) == ""
		wasBlank := prevBlank
		prevBlank = blank

		if t, ok := IsTSLine(ln); ok {
			push()
			if haveTS {
				sample++
			}
			haveTS, ts = true, t
			wall, _ = TSWall(ln)
			continue
		}
		if blank {
			continue
		}
		if rowMarker.MatchString(ln) {
			push()
			s := sample
			if !haveTS {
				s = sampleOf[block] - 1
				if s < 0 {
					s = 0
				}
			}
			cur = &Record{Sample: s, Time: ts, Wall: wall, Block: block, Line: i + 1, Fields: map[string]string{}}
			lastField = ""
			continue
		}
		isField := fieldStart.MatchString(ln)
		// A statement label: unindented, preceded by a blank line and not a
		// "field: value" pair. pt-stalk echoes each query above its result
		// set, and each repeat of a query starts a new snapshot.
		if wasBlank && !isField && (ln[0] != ' ' && ln[0] != '\t') {
			push()
			block = strings.TrimSpace(ln)
			sampleOf[block]++
			continue
		}
		if cur == nil {
			continue
		}
		if isField {
			m := fieldStart.FindStringSubmatch(ln)
			lastField = m[1]
			cur.Fields[lastField] = m[2]
			cur.Order = append(cur.Order, lastField)
			continue
		}
		if lastField != "" {
			cur.Fields[lastField] += "\n" + ln
		}
	}
	push()
	return out
}

// Section is one "# Name #####" block of a pt-summary style report.
type Section struct {
	Name  string
	Lines []string
}

var sectionHeader = regexp.MustCompile(`^#\s+(.*?)\s*#+\s*$`)

// Sections splits pt-summary.out / pt-mysql-summary.out into its sections.
func Sections(lines []string) []Section {
	var out []Section
	cur := Section{Name: ""}
	for _, ln := range lines {
		if m := sectionHeader.FindStringSubmatch(ln); m != nil {
			if cur.Name != "" || len(cur.Lines) > 0 {
				out = append(out, cur)
			}
			cur = Section{Name: m[1]}
			continue
		}
		cur.Lines = append(cur.Lines, ln)
	}
	if cur.Name != "" || len(cur.Lines) > 0 {
		out = append(out, cur)
	}
	return out
}

// LabelValue reads a pt-summary "        Label | value" line.
func LabelValue(line string) (string, string, bool) {
	i := strings.Index(line, "|")
	if i < 0 {
		return "", "", false
	}
	label := strings.TrimSpace(line[:i])
	if label == "" || strings.ContainsAny(label, "#") {
		return "", "", false
	}
	return label, strings.TrimSpace(line[i+1:]), true
}

// SplitKV splits a key/value line according to a rule's `sep`.
//
//	ws      "MemTotal: 65338732 kB" / "nr_free_pages 7365196"
//	tab     "Aborted_clients\t0"
//	=       "vm.swappiness = 60"
//	:       "Forwarding: 1"
//	netstat "1203079 total packets received" (count first, label after)
func SplitKV(line, sep string, keyField, valField *int, valueRest bool) (KV, bool) {
	switch sep {
	case "netstat":
		t := strings.TrimSpace(line)
		if t == "" || strings.HasSuffix(t, ":") {
			return KV{}, false
		}
		if i := strings.Index(t, ":"); i > 0 && !strings.Contains(t[:i], " ") {
			return KV{Key: t[:i], Value: strings.TrimSpace(t[i+1:])}, true
		}
		f := Fields(t)
		if len(f) < 2 {
			return KV{}, false
		}
		if _, err := Number(f[0]); err != nil {
			return KV{}, false
		}
		return KV{Key: strings.Join(f[1:], " "), Value: f[0]}, true
	case "tab":
		parts := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(parts) < 2 {
			return KV{}, false
		}
		ki, vi := 0, 1
		if keyField != nil {
			ki = *keyField
		}
		if valField != nil {
			vi = *valField
		}
		k, ok1 := FieldAt(parts, ki)
		v, ok2 := FieldAt(parts, vi)
		if !ok1 {
			return KV{}, false
		}
		if !ok2 {
			v = ""
		}
		return KV{Key: strings.TrimSpace(k), Value: strings.TrimSpace(v)}, true
	case "=":
		i := strings.Index(line, "=")
		if i < 0 {
			return KV{}, false
		}
		return KV{Key: strings.TrimSpace(line[:i]), Value: strings.TrimSpace(line[i+1:])}, true
	case ":":
		i := strings.Index(line, ":")
		if i < 0 {
			return KV{}, false
		}
		return KV{Key: strings.TrimSpace(line[:i]), Value: strings.TrimSpace(line[i+1:])}, true
	default: // "ws"
		f := Fields(line)
		if len(f) == 0 {
			return KV{}, false
		}
		ki, vi := 0, 1
		if keyField != nil {
			ki = *keyField
		}
		if valField != nil {
			vi = *valField
		}
		k, ok := FieldAt(f, ki)
		if !ok {
			return KV{}, false
		}
		k = strings.TrimSuffix(strings.TrimSpace(k), ":")
		var v string
		if valueRest {
			if vi < 0 {
				vi = len(f) + vi
			}
			if vi < len(f) {
				v = strings.Join(f[vi:], " ")
			}
		} else if got, ok := FieldAt(f, vi); ok {
			v = got
		}
		return KV{Key: k, Value: strings.TrimSpace(v)}, true
	}
}
