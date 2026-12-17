package extract

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"ash/internal/feature"
)

// A pmm-dump is what PMM exports for a host and a time range: VictoriaMetrics
// series under vm/, one gzipped JSON-lines file per time chunk, and a meta.json
// describing the export. (QAN data from ClickHouse, when present, lives under
// ch/ and is not read yet.) Each line is one series:
//
//	{"metric":{"__name__":"mysql_global_status_threads_running","service_name":...},
//	 "values":[...],"timestamps":[ms,...]}
//
// A dump can hold several services -- the MySQL instances of a cluster, or a
// PostgreSQL service next to them. Each MySQL service is one capture, read
// together with the node_exporter series of the node it runs on, so that every
// feature is about one MySQL instance and its host, exactly as a pt-stalk
// capture is.

// IsPMMDump reports whether dir is an unpacked pmm-dump.
func IsPMMDump(dir string) bool {
	if st, err := os.Stat(filepath.Join(dir, "vm")); err != nil || !st.IsDir() {
		return false
	}
	_, err := os.Stat(filepath.Join(dir, "meta.json"))
	return err == nil
}

// PMMService is one MySQL service found in a dump.
type PMMService struct {
	Name string // service_name
	Node string // node_name it runs on
}

// PMMServices lists the MySQL services a dump holds data for. It reads only
// the label part of each series, so it is cheap next to loading values.
func PMMServices(dir string) ([]PMMService, error) {
	seen := map[string]string{}
	err := eachSeriesLine(dir, func(name string, line []byte) bool {
		if !strings.HasPrefix(name, "mysql_") {
			return true
		}
		labels := quickLabels(line)
		if labels["service_type"] != "mysql" || labels["service_name"] == "" {
			return true
		}
		if _, ok := seen[labels["service_name"]]; !ok {
			seen[labels["service_name"]] = labels["node_name"]
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	var out []PMMService
	for s, n := range seen {
		out = append(out, PMMService{Name: s, Node: n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// pmmDump is the VictoriaMetrics side of a collection opened from a dump.
type pmmDump struct {
	dir     string
	service string
	node    string

	loaded bool
	err    error
	series map[string][]*vmSeries // by metric name
	step   float64                // median scrape interval, seconds
	first  time.Time
	last   time.Time
}

type vmSeries struct {
	labels map[string]string
	ts     []int64 // milliseconds
	vals   []float64
}

// openPMM opens a dump as the capture of one MySQL service. An empty service
// is accepted when the dump holds exactly one.
func openPMM(dir, service string) (*Collection, error) {
	services, err := PMMServices(dir)
	if err != nil {
		return nil, err
	}
	if len(services) == 0 {
		return nil, fmt.Errorf("%s: pmm-dump holds no MySQL service data (only MySQL services are analysed)", dir)
	}
	var pick *PMMService
	for i := range services {
		if service == "" && len(services) == 1 || services[i].Name == service {
			pick = &services[i]
		}
	}
	if pick == nil {
		var names []string
		for _, s := range services {
			names = append(names, s.Name)
		}
		if service == "" {
			return nil, fmt.Errorf("%s: pmm-dump holds %d MySQL services (%s); name one", dir, len(services), strings.Join(names, ", "))
		}
		return nil, fmt.Errorf("%s: no MySQL service %q in the pmm-dump (it has %s)", dir, service, strings.Join(names, ", "))
	}
	c := &Collection{Dir: dir, byKind: map[string][]*File{}, Service: pick.Name,
		pmm: &pmmDump{dir: dir, service: pick.Name, node: pick.Node}}
	if st, err := os.Stat(filepath.Join(dir, "meta.json")); err == nil {
		c.Day = st.ModTime()
	}
	return c, nil
}

// load reads every chunk once, keeping only the metrics in want and only the
// series that belong to this capture: the service's own, and its node's.
// Dumps cover hours or days, so holding everything would cost gigabytes.
func (p *pmmDump) load(want map[string]bool) error {
	if p.loaded {
		return p.err
	}
	p.loaded = true
	p.series = map[string][]*vmSeries{}
	p.err = eachSeriesLine(p.dir, func(name string, line []byte) bool {
		if !want[name] {
			return true
		}
		var rec struct {
			Metric     map[string]string `json:"metric"`
			Values     []json.Number     `json:"values"`
			Timestamps []int64           `json:"timestamps"`
		}
		if err := json.Unmarshal(line, &rec); err != nil {
			return true
		}
		if !p.belongs(rec.Metric) {
			return true
		}
		s := &vmSeries{labels: rec.Metric}
		for i, v := range rec.Values {
			if i >= len(rec.Timestamps) {
				break
			}
			f, err := v.Float64()
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				continue
			}
			s.ts = append(s.ts, rec.Timestamps[i])
			s.vals = append(s.vals, f)
		}
		if len(s.ts) == 0 {
			return true
		}
		p.series[name] = append(p.series[name], s)
		return true
	})
	// Chunks split one series into several records; join them in time order.
	// A dump mixes resolutions -- PMM scrapes at 1 s, 5 s and 60 s -- so the
	// collection's interval is the finest any series has.
	p.step = 0
	for name, list := range p.series {
		p.series[name] = mergeSeries(list)
		for _, s := range p.series[name] {
			pts := make([]vmPoint, len(s.ts))
			for i := range s.ts {
				pts[i] = vmPoint{s.ts[i], s.vals[i]}
			}
			if st := vmStep(pts); st > 0 && (p.step == 0 || st < p.step) {
				p.step = st
			}
			t0, t1 := time.UnixMilli(s.ts[0]), time.UnixMilli(s.ts[len(s.ts)-1])
			if p.first.IsZero() || t0.Before(p.first) {
				p.first = t0
			}
			if t1.After(p.last) {
				p.last = t1
			}
		}
	}
	return p.err
}

// belongs keeps the service's own series and its node's node_exporter series.
func (p *pmmDump) belongs(l map[string]string) bool {
	if sn := l["service_name"]; sn != "" {
		return sn == p.service
	}
	return p.node != "" && l["node_name"] == p.node
}

// mergeSeries joins records with identical labels (one per chunk) into one
// series in time order.
func mergeSeries(list []*vmSeries) []*vmSeries {
	byKey := map[string]*vmSeries{}
	var order []string
	for _, s := range list {
		k := labelKey(s.labels)
		if cur, ok := byKey[k]; ok {
			cur.ts = append(cur.ts, s.ts...)
			cur.vals = append(cur.vals, s.vals...)
			continue
		}
		byKey[k] = s
		order = append(order, k)
	}
	out := make([]*vmSeries, 0, len(order))
	for _, k := range order {
		s := byKey[k]
		idx := make([]int, len(s.ts))
		for i := range idx {
			idx[i] = i
		}
		sort.SliceStable(idx, func(a, b int) bool { return s.ts[idx[a]] < s.ts[idx[b]] })
		ts, vals := make([]int64, 0, len(idx)), make([]float64, 0, len(idx))
		for _, i := range idx {
			if len(ts) > 0 && ts[len(ts)-1] == s.ts[i] {
				continue
			}
			ts, vals = append(ts, s.ts[i]), append(vals, s.vals[i])
		}
		s.ts, s.vals = ts, vals
		out = append(out, s)
	}
	return out
}

func labelKey(l map[string]string) string {
	keys := make([]string, 0, len(l))
	for k := range l {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(l[k])
		b.WriteByte(0)
	}
	return b.String()
}

// eachSeriesLine calls fn with each series line of every vm chunk, and the
// metric name read from the line's start without parsing the rest. fn
// returning false stops early. Empty chunks -- an export that matched nothing
// -- are skipped.
func eachSeriesLine(dir string, fn func(name string, line []byte) bool) error {
	files, err := filepath.Glob(filepath.Join(dir, "vm", "*"))
	if err != nil {
		return err
	}
	sort.Strings(files)
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil || st.IsDir() || st.Size() == 0 {
			continue
		}
		cont, err := eachLine(f, fn)
		if err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		if !cont {
			return nil
		}
	}
	return nil
}

func eachLine(path string, fn func(name string, line []byte) bool) (bool, error) {
	fh, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer fh.Close()
	var r io.Reader = fh
	if gz, err := gzip.NewReader(fh); err == nil {
		defer gz.Close()
		r = gz
	} else if _, serr := fh.Seek(0, io.SeekStart); serr != nil {
		return false, serr
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 256<<20)
	for sc.Scan() {
		line := sc.Bytes()
		name := metricName(line)
		if name == "" {
			continue
		}
		if !fn(name, line) {
			return false, nil
		}
	}
	return true, sc.Err()
}

var nameKey = []byte(`"__name__":"`)

func metricName(line []byte) string {
	i := bytes.Index(line, nameKey)
	if i < 0 {
		return ""
	}
	rest := line[i+len(nameKey):]
	j := bytes.IndexByte(rest, '"')
	if j < 0 {
		return ""
	}
	return string(rest[:j])
}

// quickLabels reads the "metric" object of a series line without its values.
func quickLabels(line []byte) map[string]string {
	end := bytes.Index(line, []byte(`},"values"`))
	if end < 0 {
		return nil
	}
	start := bytes.Index(line, []byte(`"metric":`))
	if start < 0 || start > end {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal(line[start+len(`"metric":`):end+1], &m); err != nil {
		return nil
	}
	return m
}

// ---------------------------------------------------------------------------
// the vm source kind
// ---------------------------------------------------------------------------

// vmWanted is every metric the registry's vm sources name, so a dump is read
// once for all of them.
func (e *Engine) vmWanted() map[string]bool {
	want := map[string]bool{}
	var add func(s *feature.Source)
	add = func(s *feature.Source) {
		if s == nil || s.Kind != "vm" {
			return
		}
		want[s.Metric] = true
		add(s.Per)
	}
	for _, r := range e.Reg.Rules() {
		add(&r.Source)
		for i := range r.Sources {
			add(&r.Sources[i])
		}
	}
	return want
}

// vmPoint is one sample on its way through a vm source.
type vmPoint struct {
	t int64
	v float64
}

// vmInstances evaluates a vm source to one time series per instance.
func (e *Engine) vmInstances(s *feature.Source) (map[string][]vmPoint, string, error) {
	p := e.C.pmm
	if err := p.load(e.vmWanted()); err != nil {
		return nil, "", err
	}
	matchers := map[string]*regexp.Regexp{}
	for k, v := range s.Labels {
		matchers[k] = e.re("^(?:" + v + ")$")
	}
	groups := map[string][]*vmSeries{}
	label := ""
	for _, ser := range p.series[s.Metric] {
		ok := true
		for k, re := range matchers {
			if !re.MatchString(ser.labels[k]) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		inst := ""
		if s.InstanceLabel != "" {
			inst = ser.labels[s.InstanceLabel]
		}
		if s.ValueLabel != "" {
			label = ser.labels[s.ValueLabel]
		}
		groups[inst] = append(groups[inst], ser)
	}
	out := map[string][]vmPoint{}
	for inst, list := range groups {
		var per [][]vmPoint
		for _, ser := range list {
			pts := make([]vmPoint, len(ser.ts))
			for i := range ser.ts {
				pts[i] = vmPoint{ser.ts[i], ser.vals[i]}
			}
			if s.RateMax > 0 {
				pts = vmSpreadLumps(pts, s.RateMax)
			}
			if s.Rate {
				pts = vmRate(pts)
				if s.RateMax > 0 {
					for i := range pts {
						pts[i].v = math.Min(pts[i].v, s.RateMax)
					}
				}
			}
			per = append(per, pts)
		}
		out[inst] = vmAggregate(per, s.Agg)
	}
	if s.Per != nil {
		den, _, err := e.vmInstances(s.Per)
		if err != nil {
			return nil, "", err
		}
		for inst, pts := range out {
			d, ok := den[inst]
			if !ok {
				d = den[""]
			}
			out[inst] = vmDivide(pts, d)
		}
	}
	// Reduce collapses the instances once each is complete -- the fullest
	// filesystem is a ratio per mount first, a maximum across mounts second.
	if s.Reduce != "" && len(out) > 0 {
		var all [][]vmPoint
		for _, pts := range out {
			all = append(all, pts)
		}
		out = map[string][]vmPoint{"": vmAggregate(all, s.Reduce)}
	}
	return out, label, nil
}

// vmSpreadLumps repairs a counter that is kept lazily. Where one interval
// gains more than max per second -- more busy time than the interval has --
// the gain cannot have happened in it: the counter stood still, or nearly,
// while the time accrued and was brought up to date at once. The gain is
// spread evenly over that quiet stretch just before it, so the total is kept
// and each interval shows its share. An interval that gains what it can
// hold is left alone, however idle the stretch before it: idle, then busy,
// is a real thing to see.
func vmSpreadLumps(pts []vmPoint, max float64) []vmPoint {
	// quiet is the share of what an interval can hold below which it counts
	// as standing still.
	const quiet = 0.01
	for i := 1; i < len(pts); i++ {
		dt := float64(pts[i].t-pts[i-1].t) / 1000
		dv := pts[i].v - pts[i-1].v
		if dt <= 0 || dv <= max*dt*1.001 {
			continue
		}
		j := i - 1
		for j > 0 {
			d := float64(pts[j].t-pts[j-1].t) / 1000
			if g := pts[j].v - pts[j-1].v; d <= 0 || g < 0 || g > quiet*max*d {
				break
			}
			j--
		}
		span := float64(pts[i].t-pts[j].t) / 1000
		if j == i-1 || span <= 0 {
			continue
		}
		for k := j + 1; k < i; k++ {
			pts[k].v += dv * float64(pts[k].t-pts[j].t) / 1000 / span
		}
	}
	return pts
}

// vmRate turns a counter into a per-second rate, skipping resets.
func vmRate(pts []vmPoint) []vmPoint {
	var out []vmPoint
	for i := 1; i < len(pts); i++ {
		dt := float64(pts[i].t-pts[i-1].t) / 1000
		dv := pts[i].v - pts[i-1].v
		if dt <= 0 || dv < 0 {
			continue
		}
		out = append(out, vmPoint{pts[i].t, dv / dt})
	}
	return out
}

// vmAggregate combines several series into one by timestamp: sum (default
// when there is more than one), avg, max, min or count.
func vmAggregate(series [][]vmPoint, how string) []vmPoint {
	if len(series) == 1 && how != "count" {
		return series[0]
	}
	acc := map[int64][]float64{}
	for _, s := range series {
		for _, p := range s {
			acc[p.t] = append(acc[p.t], p.v)
		}
	}
	ts := make([]int64, 0, len(acc))
	for t := range acc {
		ts = append(ts, t)
	}
	sort.Slice(ts, func(i, j int) bool { return ts[i] < ts[j] })
	out := make([]vmPoint, 0, len(ts))
	for _, t := range ts {
		vs := acc[t]
		var v float64
		switch how {
		case "avg":
			for _, x := range vs {
				v += x
			}
			v /= float64(len(vs))
		case "max":
			v = math.Inf(-1)
			for _, x := range vs {
				v = math.Max(v, x)
			}
		case "min":
			v = math.Inf(1)
			for _, x := range vs {
				v = math.Min(v, x)
			}
		case "count":
			v = float64(len(vs))
		default:
			for _, x := range vs {
				v += x
			}
		}
		out = append(out, vmPoint{t, v})
	}
	return out
}

// vmDivide divides two series sample by sample. The two may come from
// different exporters, scraped at different instants and resolutions, so each
// sample of the coarser series is matched with the nearest sample of the other
// within half a coarse step, and at least one fine step (derive's pairByTime
// does the same for expressions). A zero denominator drops the sample rather than inventing a
// value.
func vmDivide(num, den []vmPoint) []vmPoint {
	if len(num) == 0 || len(den) == 0 {
		return nil
	}
	coarse, fine, numIsCoarse := num, den, true
	if vmStep(den) > vmStep(num) {
		coarse, fine, numIsCoarse = den, num, false
	}
	tol := math.Max(vmStep(coarse)/2, vmStep(fine))
	var out []vmPoint
	for _, p := range coarse {
		j := sort.Search(len(fine), func(i int) bool { return fine[i].t >= p.t })
		best, bestD := -1, int64(math.MaxInt64)
		for _, k := range []int{j - 1, j} {
			if k < 0 || k >= len(fine) {
				continue
			}
			d := fine[k].t - p.t
			if d < 0 {
				d = -d
			}
			if d < bestD {
				best, bestD = k, d
			}
		}
		if best < 0 || (tol > 0 && float64(bestD)/1000 > tol) {
			continue
		}
		n, d := p.v, fine[best].v
		if !numIsCoarse {
			n, d = fine[best].v, p.v
		}
		if d == 0 {
			continue
		}
		out = append(out, vmPoint{p.t, n / d})
	}
	return out
}

// vmStep is a series' median sampling interval in seconds.
func vmStep(pts []vmPoint) float64 {
	var gaps []float64
	for i := 1; i < len(pts); i++ {
		if d := pts[i].t - pts[i-1].t; d > 0 {
			gaps = append(gaps, float64(d)/1000)
		}
	}
	if len(gaps) == 0 {
		return 0
	}
	sort.Float64s(gaps)
	return gaps[len(gaps)/2]
}

// vm extracts a rule from the dump.
func (e *Engine) vm(r *feature.Rule, s *feature.Source) []*feature.Value {
	if e.C.pmm == nil {
		return []*feature.Value{missing(r, "", "not a PMM capture")}
	}
	insts, label, err := e.vmInstances(s)
	if err != nil {
		return []*feature.Value{missing(r, "", err.Error())}
	}
	rs := newRawSet()
	if s.ValueLabel != "" {
		if label == "" {
			return []*feature.Value{missing(r, "", "label "+s.ValueLabel+" not found on "+s.Metric)}
		}
		rw := rs.get("")
		rw.source = "pmm:" + s.Metric
		rw.tokens = append(rw.tokens, label)
	} else {
		for inst, pts := range insts {
			if len(pts) == 0 {
				continue
			}
			rw := rs.get(inst)
			rw.source = "pmm:" + s.Metric
			for i, p := range pts {
				rw.points = append(rw.points, feature.Point{I: i, T: time.UnixMilli(p.t), V: p.v})
				rw.tokens = append(rw.tokens, trimFloat(p.v))
			}
		}
	}
	raws := rs.all()
	if len(raws) == 0 {
		// Some facts are "absent means no": a dump without replica status
		// series is not a replica.
		if s.Default != nil {
			return []*feature.Value{e.finalizeWith(r, s, &raw{tokens: []string{*s.Default}, source: "default"})}
		}
		return []*feature.Value{missing(r, "", "no "+s.Metric+" series for this service")}
	}
	if s.InstanceLabel == "" && len(raws) > 1 {
		raws = raws[:1]
	}
	out := make([]*feature.Value, 0, len(raws))
	for _, rw := range raws {
		out = append(out, e.finalizeWith(r, s, rw))
	}
	return out
}

func trimFloat(f float64) string {
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.6f", f), "0"), ".")
}

// scrapeStep is the dump's finest sampling interval in seconds. Before the
// series are loaded it is measured from the first chunk; it is only a fallback
// for series without timestamps, since every vm sample carries its own.
func (p *pmmDump) scrapeStep() float64 {
	if p.step > 0 {
		return p.step
	}
	var finest float64
	seen := 0
	_ = eachSeriesLine(p.dir, func(_ string, line []byte) bool {
		var rec struct {
			Timestamps []int64 `json:"timestamps"`
		}
		if json.Unmarshal(line, &rec) == nil && len(rec.Timestamps) > 1 {
			pts := make([]vmPoint, len(rec.Timestamps))
			for i, t := range rec.Timestamps {
				pts[i] = vmPoint{t: t}
			}
			if st := vmStep(pts); st > 0 && (finest == 0 || st < finest) {
				finest = st
			}
		}
		seen++
		return seen < 5000
	})
	if finest <= 0 {
		finest = 1
	}
	p.step = finest
	return finest
}

// PMMWhyNoMySQL explains a dump that holds no MySQL service: an export that
// matched nothing, or one of other services only.
func PMMWhyNoMySQL(dir string) string {
	files, _ := filepath.Glob(filepath.Join(dir, "vm", "*"))
	nonEmpty := 0
	for _, f := range files {
		if st, err := os.Stat(f); err == nil && !st.IsDir() && st.Size() > 0 {
			nonEmpty++
		}
	}
	if nonEmpty == 0 {
		return fmt.Sprintf("the pmm-dump is empty: all %d VictoriaMetrics chunks have no data "+
			"(the export's --instance or --dashboard filter probably matched nothing)", len(files))
	}
	types := map[string]bool{}
	_ = eachSeriesLine(dir, func(_ string, line []byte) bool {
		if l := quickLabels(line); l != nil && l["service_type"] != "" {
			types[l["service_type"]] = true
		}
		return len(types) < 10
	})
	var ts []string
	for t := range types {
		ts = append(ts, t)
	}
	sort.Strings(ts)
	if len(ts) == 0 {
		return "the pmm-dump holds no MySQL service data"
	}
	return "the pmm-dump holds no MySQL service data, only " + strings.Join(ts, ", ")
}

var pmmRangeRe = regexp.MustCompile(`--(start|end)-ts[= ](\S+)`)

// requested is the time range the dump was exported for, from the
// pmm-dump invocation recorded in meta.json.
func (p *pmmDump) requested() (from, to time.Time, ok bool) {
	b, err := os.ReadFile(filepath.Join(p.dir, "meta.json"))
	if err != nil {
		return from, to, false
	}
	var meta struct {
		Arguments string `json:"arguments"`
	}
	if json.Unmarshal(b, &meta) != nil {
		return from, to, false
	}
	for _, m := range pmmRangeRe.FindAllStringSubmatch(meta.Arguments, -1) {
		t, err := time.Parse(time.RFC3339, strings.Trim(m[2], `"'`))
		if err != nil {
			continue
		}
		if m[1] == "start" {
			from = t.UTC()
		} else {
			to = t.UTC()
		}
	}
	return from, to, !from.IsZero() && !to.IsZero()
}

// PMMNode is the node a pmm-dump capture's MySQL service runs on; empty for
// any other collection.
func (c *Collection) PMMNode() string {
	if c == nil || c.pmm == nil {
		return ""
	}
	return c.pmm.node
}
