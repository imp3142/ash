package extract

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"

	"ash/internal/feature"
	"ash/internal/parse"
)

// ---------------------------------------------------------------------------
// columnar: whitespace-aligned tables, indexed positionally so that localised
// headers (pl_PL "Średnia:", "System plików", "UŻYTK.") cannot break a rule.
// ---------------------------------------------------------------------------

func (e *Engine) columnar(rs *rawSet, r *feature.Rule, f *File, lines []string) {
	s := &r.Source
	base := e.baseIndex(rs)
	switch s.Time {
	case "clock":
		// Each row carries its own HH:MM:SS (mpstat, sar). Rows whose first
		// field is not a clock are headers or the localised average block.
		seen := map[string]int{}
		for _, ln := range lines {
			if !e.lineOK(s, ln) {
				continue
			}
			t, fields, ok := parse.StripClock(ln)
			if !ok {
				continue // a header line, or the localised trailing average block
			}
			e.columnarRow(rs, r, f, fields, func(inst string) (int, time.Time) {
				i := seen[inst]
				seen[inst] = i + 1
				return base + i, parse.ClockOn(e.C.Day, t.Format("15:04:05"))
			})
		}
	case "row":
		// One sample per data row and no timestamps at all (vmstat). The
		// first row of vmstat output holds since-boot averages, so rules on
		// it set skip_first.
		i, skipped := 0, !s.SkipFirst
		for _, ln := range lines {
			if !e.lineOK(s, ln) {
				continue
			}
			if !skipped {
				if len(parse.Fields(ln)) > 0 {
					skipped = true
					continue
				}
			}
			fields := parse.Fields(ln)
			if len(fields) == 0 {
				continue
			}
			idx := base + i
			ok := e.columnarRow(rs, r, f, fields, func(string) (int, time.Time) { return idx, time.Time{} })
			if ok {
				i++
			}
		}
	default:
		for _, b := range e.samples(f, lines, s) {
			if s.SkipFirst && b.Index == 0 {
				continue
			}
			idx := base + b.Index
			if s.SkipFirst {
				idx--
			}
			if s.Agg != "" {
				e.columnarAgg(rs, r, f, b, idx)
				continue
			}
			seen := map[string]bool{}
			for _, ln := range b.Lines {
				if !e.lineOK(s, ln) {
					continue
				}
				fields := parse.Fields(ln)
				if len(fields) == 0 {
					continue
				}
				e.columnarRow(rs, r, f, fields, func(inst string) (int, time.Time) {
					if seen[inst] {
						return -1, time.Time{} // duplicate row key inside one snapshot
					}
					seen[inst] = true
					return idx, b.Time
				})
			}
		}
	}
}

// columnarRow selects one row, resolves its instance and appends the value.
func (e *Engine) columnarRow(rs *rawSet, r *feature.Rule, f *File, fields []string, at func(string) (int, time.Time)) bool {
	s := &r.Source
	inst := ""
	if s.RowKeyField != nil {
		key, ok := parse.FieldAt(fields, *s.RowKeyField)
		if !ok {
			return false
		}
		key = strings.TrimSuffix(key, ":")
		var match bool
		if s.RowKey == "" {
			match = true
		} else {
			inst, match = keyMatches(s, s.RowKey, key)
		}
		if !match {
			return false
		}
	}
	val, ok := e.rowValue(fields, s)
	if !ok {
		return false
	}
	idx, t := at(inst)
	if idx < 0 {
		return false
	}
	rw := rs.get(inst)
	rw.source = f.Rel
	rw.points = append(rw.points, feature.Point{I: idx, T: t, V: val})
	rw.tokens = append(rw.tokens, trimNum(val))
	return true
}

// columnarAgg aggregates every matching row of one snapshot into a single
// sample: "sum of RSS over all mysqld processes", "number of mounted
// filesystems over 90% full".
func (e *Engine) columnarAgg(rs *rawSet, r *feature.Rule, f *File, b parse.Block, idx int) {
	s := &r.Source
	var vals []float64
	for _, ln := range b.Lines {
		if !e.lineOK(s, ln) {
			continue
		}
		fields := parse.Fields(ln)
		if len(fields) == 0 {
			continue
		}
		if s.RowKeyField != nil && s.RowKey != "" && s.RowKey != "*" {
			key, ok := parse.FieldAt(fields, *s.RowKeyField)
			if !ok {
				continue
			}
			if _, m := keyMatches(s, s.RowKey, strings.TrimSuffix(key, ":")); !m {
				continue
			}
		}
		v, ok := e.rowValue(fields, s)
		if !ok {
			if s.Agg == "count" {
				vals = append(vals, 1) // counting rows needs no numeric field
			}
			continue
		}
		vals = append(vals, v)
	}
	agg, ok := reduce(s.Agg, vals)
	if !ok {
		return
	}
	rw := rs.get("")
	rw.source = f.Rel
	rw.points = append(rw.points, feature.Point{I: idx, T: b.Time, V: agg})
	rw.tokens = append(rw.tokens, trimNum(agg))
}

// rowValue reads the value out of one row: a single field, or a reduction over
// a field range (used for /proc/interrupts, where a counter is spread over one
// column per CPU).
func (e *Engine) rowValue(fields []string, s *feature.Source) (float64, bool) {
	if s.Reduce != "" {
		from, to := s.Field, -1
		if s.FieldTo != nil {
			to = *s.FieldTo
		}
		if from < 0 {
			from += len(fields)
		}
		if to < 0 {
			to += len(fields)
		}
		var vals []float64
		for i := from; i <= to && i < len(fields); i++ {
			if i < 0 {
				continue
			}
			if v, err := parse.Number(fields[i]); err == nil {
				vals = append(vals, v)
			}
		}
		return reduce(s.Reduce, vals)
	}
	tok, ok := parse.FieldAt(fields, s.Field)
	if !ok {
		return 0, false
	}
	v, err := parse.Number(tok)
	if err != nil {
		return 0, false
	}
	return v, true
}

func reduce(how string, vals []float64) (float64, bool) {
	if how == "count" {
		return float64(len(vals)), true
	}
	if len(vals) == 0 {
		return 0, false
	}
	switch how {
	case "sum", "":
		t := 0.0
		for _, v := range vals {
			t += v
		}
		return t, true
	case "max":
		t := math.Inf(-1)
		for _, v := range vals {
			t = math.Max(t, v)
		}
		return t, true
	case "min":
		t := math.Inf(1)
		for _, v := range vals {
			t = math.Min(t, v)
		}
		return t, true
	case "avg", "mean":
		t := 0.0
		for _, v := range vals {
			t += v
		}
		return t / float64(len(vals)), true
	case "first":
		return vals[0], true
	case "last":
		return vals[len(vals)-1], true
	}
	return 0, false
}

// region narrows lines to the bracket a rule declared. An unmatched opening
// marker yields nothing: a rule scoped to a section that this version of the
// output does not print should report no value rather than silently reading
// the whole file.
func (e *Engine) region(s *feature.Source, lines []string) []string {
	if s.RegionFrom == "" && s.RegionUntil == "" {
		return lines
	}
	from, until := e.re(s.RegionFrom), e.re(s.RegionUntil)
	var out []string
	inside := from == nil
	for _, ln := range lines {
		if !inside {
			if from.MatchString(ln) {
				inside = true
			}
			continue
		}
		if until != nil && until.MatchString(ln) {
			inside = false
			if from == nil {
				break
			}
			continue
		}
		out = append(out, ln)
	}
	return out
}

// samples splits a file into snapshots according to the rule's time model.
func (e *Engine) samples(f *File, lines []string, s *feature.Source) []parse.Block {
	switch s.Time {
	case "ts_line":
		return parse.TSBlocks(lines)
	case "delim":
		if s.SampleDelim == "" {
			return []parse.Block{{Index: 0, Lines: lines}}
		}
		return parse.DelimBlocks(lines, e.re(s.SampleDelim), e.C.Day)
	case "single":
		return []parse.Block{{Index: 0, Time: f.Time, Lines: lines}}
	}
	for _, ln := range lines {
		if _, ok := parse.IsTSLine(ln); ok {
			return parse.TSBlocks(lines)
		}
	}
	return []parse.Block{{Index: 0, Time: f.Time, Lines: lines}}
}

func trimNum(v float64) string {
	fv := &feature.Value{Type: feature.TypeNumeric, Num: v}
	return fv.String()
}

// ---------------------------------------------------------------------------
// boxtable: the repeated `mysqladmin ext -v` box tables (30 SHOW GLOBAL STATUS
// snapshots per pt-stalk iteration) -- the richest time-series in a collection.
// ---------------------------------------------------------------------------

func (e *Engine) boxtable(rs *rawSet, r *feature.Rule, f *File, lines []string) {
	s := &r.Source
	base := e.baseIndex(rs)
	blocks := parse.BoxBlocks(lines)
	times := sampleTimes(f, blocks)
	for i, block := range blocks {
		for _, kv := range block {
			inst, ok := keyMatches(s, s.Key, kv.Key)
			if !ok {
				continue
			}
			rw := rs.get(inst)
			rw.source = f.Rel
			rw.tokens = append(rw.tokens, kv.Value)
			if v, err := parse.Number(kv.Value); err == nil {
				rw.points = append(rw.points, feature.Point{I: base + i, T: times[i], V: v})
			}
		}
	}
}

// sampleTimes dates each sample of a mysqladmin capture. The samples are
// requested every --interval seconds, but on a struggling server one
// `mysqladmin ext` can take longer than that, and assuming the nominal step
// inflates every rate exactly when it matters. The server's own Uptime in
// each sample is the true clock: a sample is the iteration's start plus the
// uptime elapsed since the first. Without a usable Uptime in every sample,
// or with a restart in the file (uptime going backwards), the samples stay
// undated and are spaced by the interval as before.
func sampleTimes(f *File, blocks [][]parse.KV) []time.Time {
	out := make([]time.Time, len(blocks))
	if f.Time.IsZero() || len(blocks) == 0 {
		return out
	}
	ups := make([]float64, len(blocks))
	for i, b := range blocks {
		found := false
		for _, kv := range b {
			if kv.Key == "Uptime" {
				if v, err := parse.Number(kv.Value); err == nil {
					ups[i], found = v, true
				}
				break
			}
		}
		if !found || (i > 0 && ups[i] < ups[i-1]) {
			return make([]time.Time, len(blocks))
		}
	}
	for i := range blocks {
		out[i] = f.Time.Add(time.Duration((ups[i] - ups[0]) * float64(time.Second)))
	}
	return out
}

// ---------------------------------------------------------------------------
// record: MySQL \G output (processlist, performance_schema.threads,
// metadata_locks, data_locks, events_transactions_*, SHOW REPLICA STATUS).
// ---------------------------------------------------------------------------

func (e *Engine) record(rs *rawSet, r *feature.Rule, f *File, lines []string) {
	s := &r.Source
	recs := parse.Records(lines)
	blockRe := e.re(s.Block)
	var kept []parse.Record
	for _, rec := range recs {
		if blockRe != nil && !blockRe.MatchString(rec.Block) {
			continue
		}
		if !matchWhere(rec, s.Where) {
			continue
		}
		kept = append(kept, rec)
	}
	rw := rs.get("")
	rw.source = f.Rel

	agg := s.Agg
	if agg == "" {
		agg = "count"
	}
	// An "age_*" aggregate reduces the age of a timestamp field rather than a
	// numeric column.
	reduceAs := agg
	ageField := false
	if base, ok := ageAggregate(agg); ok {
		reduceAs, ageField = base, true
	}
	valueOf := func(rec parse.Record) (float64, bool) {
		if ageField {
			return recAge(rec, s.AggField)
		}
		return recNumber(rec, s.AggField), true
	}
	if agg == "distinct" || agg == "values" {
		for _, rec := range kept {
			if v, ok := rec.Get(s.AggField); ok {
				rw.tokens = append(rw.tokens, strings.TrimSpace(v))
			}
		}
		return
	}
	if r.Type == feature.TypeSeries {
		base := e.baseIndex(rs)
		bySample := map[int][]float64{}
		times := map[int]time.Time{}
		maxS := -1
		// Every snapshot keeps its time, including those with no matching
		// row: their zero is a real reading, and an undated point breaks
		// pairing by time and splitting into shards.
		for _, rec := range recs {
			if _, ok := times[rec.Sample]; !ok && (blockRe == nil || blockRe.MatchString(rec.Block)) {
				times[rec.Sample] = rec.Time
			}
		}
		for _, rec := range kept {
			if v, ok := valueOf(rec); ok {
				bySample[rec.Sample] = append(bySample[rec.Sample], v)
			}
			if rec.Sample > maxS {
				maxS = rec.Sample
			}
		}
		// Snapshots with no matching row are real zeros, not gaps: count how
		// many snapshots the file holds so the series keeps its shape.
		total := countSnapshots(recs)
		if total <= maxS {
			total = maxS + 1
		}
		for i := 0; i < total; i++ {
			v, ok := reduce(reduceAs, bySample[i])
			if !ok {
				v = 0
			}
			rw.points = append(rw.points, feature.Point{I: base + i, T: times[i], V: v})
		}
		return
	}
	// Scalar aggregate over every matching row in the collection.
	var vals []float64
	for _, rec := range kept {
		if v, ok := valueOf(rec); ok {
			vals = append(vals, v)
		}
	}
	if v, ok := reduce(reduceAs, vals); ok {
		rw.tokens = append(rw.tokens, trimNum(v))
		rw.points = append(rw.points, feature.Point{I: 0, V: v})
	} else if agg == "any" {
		rw.tokens = append(rw.tokens, boolTok(len(kept) > 0))
	}
	if agg == "any" {
		rw.tokens = []string{boolTok(len(kept) > 0)}
		rw.points = nil
	}
}

func boolTok(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func countSnapshots(recs []parse.Record) int {
	n := 0
	for _, r := range recs {
		if r.Sample+1 > n {
			n = r.Sample + 1
		}
	}
	return n
}

// recAge is how long ago a record's timestamp field was, measured from the
// snapshot that captured it. "How old is the oldest open transaction" is the
// single most useful figure in INNODB_TRX, and it is a datetime column rather
// than a number.
func recAge(rec parse.Record, field string) (float64, bool) {
	if field == "" || rec.Time.IsZero() {
		return 0, false
	}
	v, ok := rec.Get(field)
	if !ok {
		return 0, false
	}
	// Wall clock against wall clock where the TS marker carries it: both are
	// the captured host's clock, so no zone enters the subtraction (see
	// parse.TSWall). Only a marker without its wall-clock half falls back to
	// the epoch, which needs the column read in some zone.
	var age float64
	if !rec.Wall.IsZero() {
		when, ok := parse.DateTimeIn(v, time.UTC)
		if !ok {
			return 0, false
		}
		age = rec.Wall.Sub(when).Seconds()
	} else {
		when, ok := parse.DateTime(v)
		if !ok {
			return 0, false
		}
		age = rec.Time.Sub(when).Seconds()
	}
	if age < 0 {
		// Clock skew between the capture and the server; an age cannot be
		// negative, and pretending otherwise would produce nonsense maxima.
		return 0, true
	}
	return age, true
}

// ageAggregate reports whether an agg is one of the age forms, and the
// reduction it maps onto.
func ageAggregate(agg string) (string, bool) {
	if !strings.HasPrefix(agg, "age_") {
		return "", false
	}
	return strings.TrimPrefix(agg, "age_"), true
}

func recNumber(rec parse.Record, field string) float64 {
	if field == "" {
		return 1
	}
	if v, ok := rec.Get(field); ok {
		if f, err := parse.Number(v); err == nil {
			return f
		}
	}
	return 0
}

// maxWhereText bounds the text a where-regex reads. A multi-row INSERT's
// Info can be megabytes; its first kilobytes say what it is, and matching a
// pattern over all of it, per row and per rule, cost minutes on a capture.
// The session model reads statements the same way.
const maxWhereText = 4096

func matchWhere(rec parse.Record, where []feature.Where) bool {
	for _, w := range where {
		got, present := rec.Get(w.Field)
		if len(got) > maxWhereText {
			got = got[:maxWhereText]
		}
		got = strings.TrimSpace(got)
		switch w.Op {
		case "present":
			if !present || got == "" || got == "NULL" {
				return false
			}
		case "absent":
			if present && got != "" && got != "NULL" {
				return false
			}
		case "eq":
			if !strings.EqualFold(got, w.Value) {
				return false
			}
		case "ne":
			if strings.EqualFold(got, w.Value) {
				return false
			}
		case "re":
			if !reMatch(w.Value, got) {
				return false
			}
		case "nre":
			if reMatch(w.Value, got) {
				return false
			}
		case "gt", "ge", "lt", "le":
			a, err1 := parse.Number(got)
			b, err2 := parse.Number(w.Value)
			if err1 != nil || err2 != nil {
				return false
			}
			switch w.Op {
			case "gt":
				if !(a > b) {
					return false
				}
			case "ge":
				if !(a >= b) {
					return false
				}
			case "lt":
				if !(a < b) {
					return false
				}
			case "le":
				if !(a <= b) {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// regex, section_kv, file_state
// ---------------------------------------------------------------------------

func (e *Engine) regex(rs *rawSet, r *feature.Rule, f *File, lines []string) {
	s := &r.Source
	switch s.Mode {
	case "sum", "max", "min", "avg":
		e.regexReduce(rs, r, f, lines)
		return
	case "count":
		e.regexCount(rs, r, f, lines)
		return
	case "age":
		e.regexAge(rs, r, f, lines)
		return
	}
	lines = e.region(s, lines)
	re := e.re(s.Pattern)
	if re == nil {
		return
	}
	base := e.baseIndex(rs)
	group := s.Group
	skip := e.re(s.Skip)
	blocks := e.samples(f, lines, s)

	// Collect first, timestamp after: a file split into snapshots gives each
	// match its snapshot's time, but several matches inside a single
	// unsplittable file (the repeated "load average:" lines in top) share no
	// meaningful time, and stamping them all with the file's start time would
	// invent one. The sample index still orders them.
	type hit struct {
		inst string
		tok  string
		idx  int
		t    time.Time
	}
	var hits []hit
	n := 0
	for _, b := range blocks {
		for _, ln := range b.Lines {
			if skip != nil && skip.MatchString(ln) {
				continue
			}
			m := re.FindStringSubmatch(ln)
			if m == nil {
				continue
			}
			g := group
			if g >= len(m) {
				g = 0
			}
			tok := strings.TrimSpace(m[g])
			inst := ""
			if s.RowKey == "*" && len(m) > 2 {
				inst = strings.TrimSpace(m[1])
				if group == 0 || group == 1 {
					tok = strings.TrimSpace(m[2])
				}
			}
			idx := n
			if len(blocks) > 1 {
				idx = b.Index
			}
			hits = append(hits, hit{inst: inst, tok: tok, idx: base + idx, t: b.Time})
			n++
			if s.Mode == "first" {
				goto done
			}
		}
	}
done:
	multiPerBlock := len(blocks) == 1 && len(hits) > 1
	for _, h := range hits {
		rw := rs.get(h.inst)
		rw.source = f.Rel
		rw.tokens = append(rw.tokens, h.tok)
		if v, err := parse.Number(h.tok); err == nil {
			t := h.t
			if multiPerBlock {
				t = time.Time{}
			}
			rw.points = append(rw.points, feature.Point{I: h.idx, T: t, V: v})
		}
	}
}

// regexCount counts matching lines: one point per file, and a token carrying
// the running total.
//
// Counting per file and keeping only the last one was wrong, and quietly so:
// a rule documented as "ACTIVE transactions across all captures" reported
// whatever the final capture happened to contain, which on a 20-file
// collection is a twentieth of the answer. The series is per capture and the
// scalar is the total, which is what both readings should mean.
func (e *Engine) regexCount(rs *rawSet, r *feature.Rule, f *File, lines []string) {
	s := &r.Source
	lines = e.region(s, lines)
	re := e.re(s.Pattern)
	if re == nil {
		return
	}
	skip := e.re(s.Skip)
	n := 0
	for _, ln := range lines {
		if skip != nil && skip.MatchString(ln) {
			continue
		}
		if re.MatchString(ln) {
			n++
		}
	}
	rw := rs.get("")
	rw.source = f.Rel
	// The two declared types want different answers, so give each the one it
	// asked for rather than leaving finalize to guess: a time-series gets one
	// count per capture, a scalar gets the total across them.
	if r.Type == feature.TypeSeries {
		rw.points = append(rw.points, feature.Point{I: len(rw.points), T: f.Time, V: float64(n)})
		rw.tokens = []string{trimNum(float64(n))}
		return
	}
	total := float64(n)
	if len(rw.tokens) > 0 {
		if prev, err := parse.Number(rw.tokens[len(rw.tokens)-1]); err == nil {
			total += prev
		}
	}
	rw.tokens = []string{trimNum(total)}
}

// regexAge reads a captured timestamp as an age in seconds, measured back
// from the end of the collection window.
//
// A timestamp inside a capture says nothing on its own. InnoDB retains its
// latest deadlock report indefinitely, so the question is never "was there a
// deadlock" -- there is almost always one on record -- but "did it happen
// during this incident". Turning the timestamp into an age answers that, and a
// rule can then band it.
func (e *Engine) regexAge(rs *rawSet, r *feature.Rule, f *File, lines []string) {
	s := &r.Source
	lines = e.region(s, lines)
	re := e.re(s.Pattern)
	if re == nil {
		return
	}
	end := e.C.End()
	if end.IsZero() {
		return
	}
	base := e.baseIndex(rs)
	for _, ln := range lines {
		m := re.FindStringSubmatch(ln)
		if m == nil {
			continue
		}
		g := s.Group
		if g >= len(m) {
			g = 0
		}
		when, ok := parse.DateTimeIn(strings.TrimSpace(m[g]), e.C.HostLoc())
		if !ok {
			continue
		}
		age := end.Sub(when).Seconds()
		if age < 0 {
			// Inside the window, or a second of clock skew at its edge.
			age = 0
		}
		rw := rs.get("")
		rw.source = f.Rel
		rw.points = append(rw.points, feature.Point{I: base + len(rw.points), T: f.Time, V: age})
		rw.tokens = append(rw.tokens, trimNum(age))
	}
}

// regexReduce collapses one file's matches into a single value, so a glob over
// several files yields one point per file. SHOW ENGINE INNODB MUTEX prints one
// row per mutex instance with its own "waits=N"; the useful figures are the
// total and the worst, not the individual rows.
//
// With row_key "*", group 1 is an instance key and group 2 the value, and the
// reduction is per key: one point per key per file. That is how per-site
// counters are built from a listing that repeats a site once per lock instance.
func (e *Engine) regexReduce(rs *rawSet, r *feature.Rule, f *File, lines []string) {
	s := &r.Source
	lines = e.region(s, lines)
	re := e.re(s.Pattern)
	if re == nil {
		return
	}
	skip := e.re(s.Skip)
	base := e.baseIndex(rs)
	group := s.Group
	vals := map[string][]float64{}
	var keys []string
	for _, ln := range lines {
		if skip != nil && skip.MatchString(ln) {
			continue
		}
		m := re.FindStringSubmatch(ln)
		if m == nil {
			continue
		}
		g, inst := group, ""
		if g >= len(m) {
			g = 0
		}
		if s.RowKey == "*" && len(m) > 2 {
			inst, g = strings.TrimSpace(m[1]), 2
		}
		if v, err := parse.Number(strings.TrimSpace(m[g])); err == nil {
			if _, seen := vals[inst]; !seen {
				keys = append(keys, inst)
			}
			vals[inst] = append(vals[inst], v)
		}
	}
	if s.RowKey != "*" && len(keys) == 0 {
		keys = []string{""}
	}
	for _, k := range keys {
		rw := rs.get(k)
		rw.source = f.Rel
		if v, ok := reduce(s.Mode, vals[k]); ok {
			rw.points = append(rw.points, feature.Point{I: base, T: f.Time, V: v})
			rw.tokens = append(rw.tokens, trimNum(v))
		}
	}
}

func (e *Engine) sectionKV(rs *rawSet, r *feature.Rule, f *File, lines []string) {
	s := &r.Source
	secRe := e.re(s.Section)
	for _, sec := range parse.Sections(lines) {
		if secRe != nil && !secRe.MatchString(sec.Name) {
			continue
		}
		for _, ln := range sec.Lines {
			if !e.lineOK(s, ln) {
				continue
			}
			label, val, ok := parse.LabelValue(ln)
			if !ok {
				continue
			}
			inst, ok := keyMatches(s, s.Label, label)
			if !ok {
				continue
			}
			rw := rs.get(inst)
			rw.source = f.Rel
			rw.tokens = append(rw.tokens, val)
		}
	}
}

func (e *Engine) fileState(r *feature.Rule, files []*File) *feature.Value {
	s := &r.Source
	rw := &raw{}
	switch s.State {
	case "exists", "":
		rw.tokens = []string{boolTok(len(files) > 0)}
	case "nonempty":
		nonEmpty := false
		for _, f := range files {
			lines, err := f.Lines()
			if err != nil {
				continue
			}
			for _, ln := range lines {
				if strings.TrimSpace(ln) != "" {
					nonEmpty = true
					break
				}
			}
		}
		rw.tokens = []string{boolTok(nonEmpty)}
	case "lines", "lines_total":
		// "lines" is the largest single capture, which is the meaningful
		// number when pt-stalk wrote the same file once per iteration;
		// "lines_total" sums them.
		best, total := 0, 0
		for _, f := range files {
			lines, err := f.Lines()
			if err != nil {
				continue
			}
			n := 0
			for _, ln := range lines {
				if strings.TrimSpace(ln) != "" {
					n++
				}
			}
			total += n
			if n > best {
				best = n
			}
		}
		if s.State == "lines_total" {
			rw.tokens = []string{trimNum(float64(total))}
		} else {
			rw.tokens = []string{trimNum(float64(best))}
		}
	case "bytes":
		var n int64
		for _, f := range files {
			n += f.Size
		}
		rw.tokens = []string{trimNum(float64(n))}
	case "count":
		rw.tokens = []string{trimNum(float64(len(files)))}
	default:
		return missing(r, "", "unknown file_state "+s.State)
	}
	if len(files) > 0 {
		rw.source = files[0].Rel
	}
	return e.finalize(r, rw)
}

// reMatch is the where-clause regex helper. It keeps its own cache because
// where clauses are evaluated per record.
var whereRe sync.Map

func reMatch(pat, s string) bool {
	if v, ok := whereRe.Load(pat); ok {
		re, _ := v.(*regexp.Regexp)
		return re != nil && re.MatchString(s)
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		whereRe.Store(pat, (*regexp.Regexp)(nil))
		return false
	}
	whereRe.Store(pat, re)
	return re.MatchString(s)
}

// MatchedLine is one line a regex feature matched: where it is and what it
// says.
type MatchedLine struct {
	File string `json:"file"`
	Line int    `json:"line"` // 1-based
	Text string `json:"text"`
	// At is when the error-log entry holding the line was written: a stack
	// trace or a monitor dump continues an entry and has no date of its own.
	At string `json:"at,omitempty"`
}

// dmesgTime is a kernel-log line's time, as its stamp gave it.
func dmesgTime(line string) string {
	st, ok := parse.ParseDmesgLine(line, 0)
	switch {
	case !ok:
		return ""
	case st.Kind == parse.DmesgUptime:
		return fmt.Sprintf("%.0f s after boot", st.Uptime)
	case st.Time.IsZero():
		return ""
	case st.Kind == parse.DmesgZoned:
		return st.Time.Format("2006-01-02 15:04:05Z")
	}
	return st.Time.Format("2006-01-02 15:04:05")
}

// entryTime finds the time of the error-log entry line i belongs to.
func entryTime(lines []string, i int) string {
	for j := i; j >= 0 && j > i-500; j-- {
		if ev, ok := parse.ParseLogLine(lines[j]); ok {
			if ev.Zoned {
				return ev.Time.Format("2006-01-02 15:04:05Z")
			}
			return ev.Time.Format("2006-01-02 15:04:05")
		}
	}
	return ""
}

// Matches returns up to max lines a regex-sourced feature matched, and how
// many there were in all. An explanation quotes them: "has_crash = 1" says
// that a crash was logged, the line says when and how.
func (e *Engine) Matches(name string, max int) ([]MatchedLine, int) {
	r, ok := e.Reg.Get(name)
	if !ok {
		return nil, 0
	}
	srcs := append([]feature.Source{r.Source}, r.Sources...)
	for i := range srcs {
		s := &srcs[i]
		// A session measure's "lines" are the sessions behind it: the
		// thread, its account and the statement, where the measure peaked.
		if s.Kind == "lockdump" || s.Kind == "slowlog" || s.Kind == "queries" {
			if out := e.Culprits(name, max); len(out) > 0 {
				return out, len(out)
			}
			continue
		}
		if s.Kind == "sessions" {
			var out []MatchedLine
			for _, c := range e.Sessions().Culprits(s.Key, max) {
				ml := MatchedLine{File: c.File, Line: c.Line, Text: c.Text}
				if !c.At.IsZero() {
					ml.At = c.At.Format("2006-01-02 15:04:05")
				}
				out = append(out, ml)
			}
			if len(out) > 0 {
				return out, len(out)
			}
			continue
		}
		if s.Kind != "regex" || s.Pattern == "" {
			continue
		}
		re, skip := e.re(s.Pattern), e.re(s.Skip)
		if re == nil {
			continue
		}
		var out []MatchedLine
		total := 0
		for _, f := range e.C.Match(s.File) {
			lines, err := f.Lines()
			if err != nil {
				continue
			}
			for i, ln := range lines {
				if (skip != nil && skip.MatchString(ln)) || !re.MatchString(ln) {
					continue
				}
				total++
				if len(out) < max {
					if len(ln) > 240 {
						ln = ln[:240] + "…"
					}
					ml := MatchedLine{File: f.Rel, Line: i + 1, Text: ln}
					switch f.Kind {
					case "log_error":
						ml.At = entryTime(lines, i)
					case "dmesg":
						ml.At = dmesgTime(lines[i])
					}
					out = append(out, ml)
				}
			}
		}
		if total > 0 {
			return out, total
		}
	}
	return nil, 0
}
