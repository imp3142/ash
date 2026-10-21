package extract_test

import (
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"ash/internal/derive"
	"ash/internal/extract"
	"ash/internal/feature"
	"ash/internal/testfixture"
)

func writeDump(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := testfixture.WritePMMDump(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func loadFeatures(t *testing.T) *feature.Registry {
	t.Helper()
	reg := feature.NewRegistry()
	dir := filepath.Join("..", "..", "features")
	fsys := os.DirFS(dir)
	names, _ := fs.Glob(fsys, "*.json")
	sort.Strings(names)
	for _, n := range names {
		data, err := fs.ReadFile(fsys, n)
		if err != nil {
			t.Fatal(err)
		}
		if err := reg.LoadPack(n, data); err != nil {
			t.Fatal(err)
		}
	}
	return reg
}

func TestPMMDumpServices(t *testing.T) {
	dir := writeDump(t)
	if !extract.IsPMMDump(dir) {
		t.Fatal("not recognised as a pmm-dump")
	}
	svcs, err := extract.PMMServices(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(svcs) != 2 || svcs[0] != (extract.PMMService{Name: "db1", Node: "n1"}) || svcs[1].Name != "db2" {
		t.Fatalf("services = %+v, want db1 on n1 and db2 (PostgreSQL ignored)", svcs)
	}
	if _, err := extract.Open(dir); err == nil || !strings.Contains(err.Error(), "db1, db2") {
		t.Errorf("opening a two-service dump without naming one: %v", err)
	}
}

func TestPMMFeaturesThroughThePacks(t *testing.T) {
	dir := writeDump(t)
	c, err := extract.OpenCapture(dir, "db1")
	if err != nil {
		t.Fatal(err)
	}
	if !c.IsPMM() || c.Service != "db1" {
		t.Fatalf("capture = %+v", c)
	}
	res := derive.Install(extract.NewEngine(c, loadFeatures(t)))
	if got := c.Interval(); got != 1 {
		t.Errorf("interval = %v, want 1 s, the finest resolution in the dump", got)
	}
	num := func(sel string) float64 {
		t.Helper()
		v, err := res.Eval("{" + sel + "}")
		if err != nil || v.Missing {
			t.Fatalf("%s: %v %s", sel, err, v.Note)
		}
		f, err := v.ScalarOr(1, "avg")
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	near := func(sel string, want float64) {
		t.Helper()
		if got := num(sel); math.Abs(got-want) > 1e-6*math.Max(1, math.Abs(want)) {
			t.Errorf("%s = %v, want %v", sel, got, want)
		}
	}
	near("mysql.status.Threads_running", 4)        // not db2's 99
	near("mysql.status.Com_select.rate", 100)      // a counter, per second
	near("mysql.var.max_connections", 151)         // 60 s resolution
	near("os.load.1m", 1.5)                        // n1's, not n2's 50
	near("os.cpu.idle_pct", 70)                    // node_cpu_seconds_total by mode
	near("os.cpu.iowait_pct", 10)                  //
	near("os.cpu.virtual", 2)                      // one idle series per CPU
	near("os.disk.read_await_ms{sda}", 5)          // read time / reads, in ms
	near("os.disk.whole_reads.rate", 50)           // sda only: dm-0 is not a whole disk
	near("os.fs.max_used_pct", 90)                 // /data, the fullest; tmpfs ignored
	near("mysql.replication.is_replica", 0)        // no replica series: not a replica
	near("collection.has_iostat", 1)               // device series present
	near("mysql.status.Threads_running.count", 60) // 1 s for a minute, across two chunks
	near("os.load.1m.count", 12)                   // 5 s for a minute

	vals, err := res.Resolve("mysql.var.version")
	if err != nil || len(vals) != 1 || vals[0].Str != "8.0.36-28" {
		t.Errorf("version = %+v, %v", vals, err)
	}

	// An expression across resolutions pairs by time: a 1 s series against a
	// 5 s one yields the 5 s timeline, not the first twelve 1 s samples.
	v, err := res.Eval("{mysql.status.Threads_running} * {os.load.1m}")
	if err != nil || v.Missing || len(v.Points) != 12 {
		t.Fatalf("mixed-resolution product: %d points, %v %s", len(v.Points), err, v.Note)
	}
	for _, p := range v.Points {
		if p.V != 6 {
			t.Errorf("4 x 1.5 = %v at %v", p.V, p.T)
		}
	}

	// What a PMM capture cannot have stays missing, not zero.
	if vals, _ := res.Resolve("os.thp"); len(vals) == 0 || !vals[0].Missing {
		t.Errorf("os.thp on a PMM capture = %+v, want missing", vals)
	}
}
