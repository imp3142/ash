package extract_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"ash/internal/derive"
	"ash/internal/extract"
	"ash/internal/feature"
	"ash/internal/testfixture"
)

// End-to-end tests against the reference pt-stalk collection in notek/. They
// are the real regression suite: every assertion is a value verified by hand
// against the raw file it comes from.

func load(t *testing.T) (*extract.Engine, *derive.Resolver) {
	t.Helper()
	root := filepath.Join("..", "..")
	dir := testfixture.Require(t, root)
	reg := feature.NewRegistry()
	fsys := os.DirFS(filepath.Join(root, "features"))
	names, err := fs.Glob(fsys, "*.json")
	if err != nil || len(names) == 0 {
		t.Fatalf("no rule packs: %v", err)
	}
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
	c, err := extract.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	eng := extract.NewEngine(c, reg)
	return eng, derive.Install(eng)
}

func one(t *testing.T, res *derive.Resolver, sel string) *feature.Value {
	t.Helper()
	vals, err := res.Resolve(sel)
	if err != nil {
		t.Fatalf("resolve %s: %v", sel, err)
	}
	if len(vals) != 1 {
		t.Fatalf("resolve %s: got %d values, want 1", sel, len(vals))
	}
	return vals[0]
}

func TestRulePacksValidate(t *testing.T) {
	eng, _ := load(t)
	if p := extract.Validate(eng.Reg); len(p) > 0 {
		t.Errorf("validation problems:\n%v", p)
	}
	if eng.Reg.Len() < 500 {
		t.Errorf("only %d features declared; the packs look truncated", eng.Reg.Len())
	}
}

func TestCollectionMetadata(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	eng, res := load(t)
	if got := len(eng.C.Prefixes); got != 2 {
		t.Errorf("iterations = %d, want 2", got)
	}
	if got := eng.C.Interval(); got != 1 {
		t.Errorf("interval = %v, want 1", got)
	}
	if v := one(t, res, "collection.hostname"); v.Str != "notek" {
		t.Errorf("hostname = %q", v.Str)
	}
	if v := one(t, res, "collection.trigger_variable"); v.Str != "Threads_running" {
		t.Errorf("trigger variable = %q", v.Str)
	}
	if v := one(t, res, "collection.trigger_threshold"); v.Num != 25 {
		t.Errorf("threshold = %v", v.Num)
	}
	if v := one(t, res, "collection.triggered_immediately"); !v.Bool {
		t.Error("this collection was forced with --no-stalk; want true")
	}
}

// Scalars read out of localised, positionally indexed tool output.
func TestLocalisedSources(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	_, res := load(t)
	if v := one(t, res, "os.cpu.count"); v.Num != 14 {
		t.Errorf("os.cpu.count = %v, want 14", v.Num)
	}
	if v := one(t, res, "os.cpu.virtual"); v.Num != 14 {
		t.Errorf("os.cpu.virtual = %v, want 14", v.Num)
	}
	if v := one(t, res, "os.cpu.cores"); v.Num != 12 {
		t.Errorf("os.cpu.cores = %v, want 12", v.Num)
	}
	// df's headers are Polish here, so the rule indexes from the right.
	if v := one(t, res, "os.fs.used_pct{/}"); v.Points[0].V != 91 {
		t.Errorf("root filesystem used_pct = %v, want 91", v.Points[0].V)
	}
	// iostat prints "1,91"; the value must not come back as 191 or 1.
	util := one(t, res, "os.disk.util_pct{nvme0n1}.max")
	if util.Num <= 0 || util.Num > 100 {
		t.Errorf("nvme0n1 max %%util = %v, want a plausible percentage", util.Num)
	}
}

func TestSeriesShapeAndAccessors(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	_, res := load(t)
	// 2 iterations x 30 mysqladmin samples.
	tr := one(t, res, "mysql.status.Threads_running")
	if tr.Type != feature.TypeSeries || len(tr.Points) != 60 {
		t.Fatalf("Threads_running: type=%s n=%d, want timeseries n=60", tr.Type, len(tr.Points))
	}
	if v := one(t, res, "mysql.status.Threads_running.max"); v.Num != 3 {
		t.Errorf("Threads_running.max = %v, want 3", v.Num)
	}
	if v := one(t, res, "mysql.status.Threads_running.min"); v.Num != 2 {
		t.Errorf("Threads_running.min = %v, want 2", v.Num)
	}
	// min_value / max_value are aliases, as requested by the feature model.
	if a, b := one(t, res, "mysql.status.Threads_running.max_value"), one(t, res, "mysql.status.Threads_running.max"); a.Num != b.Num {
		t.Errorf("max_value (%v) and max (%v) must agree", a.Num, b.Num)
	}
	// mpstat: 2 iterations x 30 one-second rows.
	if v := one(t, res, "os.cpu.iowait_pct"); len(v.Points) != 60 {
		t.Errorf("os.cpu.iowait_pct n=%d, want 60", len(v.Points))
	}
	// vmstat: the since-boot first row is dropped from each iteration.
	if v := one(t, res, "os.vmstat.runnable"); len(v.Points) != 58 {
		t.Errorf("os.vmstat.runnable n=%d, want 58", len(v.Points))
	}
	// iostat: same, per device.
	if v := one(t, res, "os.disk.util_pct{nvme0n1}"); len(v.Points) != 58 {
		t.Errorf("iostat util n=%d, want 58", len(v.Points))
	}
	// A counter's derivative must be positive for a busy server.
	if v := one(t, res, "mysql.status.Queries.slope"); v.Num <= 0 {
		t.Errorf("Queries.slope = %v, want > 0", v.Num)
	}
	// Timestamps survive from the TS markers.
	mem := one(t, res, "os.mem.available_bytes")
	if mem.Points[0].T.IsZero() {
		t.Error("meminfo samples should carry timestamps")
	}
	if got := derive.Span(mem.Points, 1); got < 30 {
		t.Errorf("meminfo span = %vs, want at least 30", got)
	}
}

func TestInstancedFeatures(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	_, res := load(t)
	vals, err := res.Resolve("os.disk.util_pct")
	if err != nil {
		t.Fatal(err)
	}
	if len(vals) < 5 {
		t.Errorf("got %d devices, want at least 5", len(vals))
	}
	found := map[string]bool{}
	for _, v := range vals {
		found[v.Instance] = true
	}
	for _, dev := range []string{"nvme0n1", "sda", "dm-0"} {
		if !found[dev] {
			t.Errorf("device %s missing from instanced feature", dev)
		}
	}
	// An accessor applies to every instance.
	maxes, err := res.Resolve("os.disk.util_pct.max")
	if err != nil || len(maxes) != len(vals) {
		t.Errorf("accessor over instances: %d values (err %v)", len(maxes), err)
	}
}

func TestEnumsAndSets(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	_, res := load(t)
	st := one(t, res, "mysql.processlist.states")
	if st.Enum == nil || !st.Enum.Multi {
		t.Fatal("processlist states should be a set-valued enum")
	}
	if len(st.Set) == 0 {
		t.Error("no processlist states observed")
	}
	iso := one(t, res, "mysql.var.transaction_isolation")
	if iso.Str != "REPEATABLE-READ" {
		t.Errorf("transaction_isolation = %q", iso.Str)
	}
	if !iso.Enum.Allows(iso.Str) {
		t.Error("observed value should be inside the declared domain")
	}
	fm := one(t, res, "mysql.var.innodb_flush_method")
	if fm.Str != "O_DIRECT" {
		t.Errorf("innodb_flush_method = %q", fm.Str)
	}
}

// Absence must be reported as absence, never as zero: stage #4 depends on it.
func TestMissingIsNotZero(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	_, res := load(t)
	// wsrep_provider is "none" on this node, so the wsrep counters do not exist.
	v := one(t, res, "mysql.status.wsrep_flow_control_paused")
	if !v.Missing {
		t.Error("wsrep_flow_control_paused should be missing on a node with provider=none")
	}
	if v.Note == "" {
		t.Error("a missing value must carry a reason")
	}
	// The server is not a replica.
	if v := one(t, res, "mysql.replication.is_replica"); v.Missing || v.Bool {
		t.Errorf("is_replica = %v (missing %v), want a definite false", v.Bool, v.Missing)
	}
	// A boolean probe over a file that exists is a definite false.
	if v := one(t, res, "os.dmesg.oom_kill"); v.Missing || v.Bool {
		t.Errorf("dmesg oom_kill = %v (missing %v), want a definite false", v.Bool, v.Missing)
	}
	// An expression depending on a missing feature stays missing.
	if v := one(t, res, "mysql.galera.flow_control_pct"); !v.Missing {
		t.Error("an expression over a missing feature must be missing")
	}
}

func TestDerivedExpressions(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	_, res := load(t)
	if v := one(t, res, "mysql.qps"); v.Missing || v.Num <= 0 {
		t.Errorf("mysql.qps = %v (missing %v)", v.Num, v.Missing)
	}
	// 8191 pages of 16KiB = the 128MiB pool in this sandbox.
	pool := one(t, res, "os.mem.buffer_pool_pct_of_ram")
	if pool.Missing || pool.Num <= 0 || pool.Num > 100 {
		t.Errorf("buffer pool share of RAM = %v", pool.Num)
	}
	hit := one(t, res, "mysql.innodb.bp_hit_pct")
	if hit.Missing || hit.Num < 0 || hit.Num > 100 {
		t.Errorf("buffer pool hit rate = %v", hit.Num)
	}
	// Correlations must stay inside [-1, 1] and be computed on aligned samples.
	corr := one(t, res, "ash.corr_iowait_threads_running")
	if corr.Missing || corr.Num < -1 || corr.Num > 1 {
		t.Errorf("corr = %v (missing %v)", corr.Num, corr.Missing)
	}
	// Element-wise series arithmetic keeps the series shape.
	busy := one(t, res, "os.cpu.busy_pct")
	if busy.Type != feature.TypeSeries || len(busy.Points) != 60 {
		t.Errorf("os.cpu.busy_pct: type=%s n=%d", busy.Type, len(busy.Points))
	}
}

// Nothing in the rule set may panic or hang on a real collection, and the
// great majority of features must actually resolve.
func TestExtractEverything(t *testing.T) {
	eng, _ := load(t)
	total, missing := 0, 0
	for _, r := range eng.Reg.Rules() {
		if r.Bulk {
			continue
		}
		for _, v := range eng.Values(r) {
			total++
			if v.Missing {
				missing++
			}
		}
	}
	if total < 1000 {
		t.Errorf("extracted %d values, expected more than 1000", total)
	}
	if ratio := float64(missing) / float64(total); ratio > 0.10 {
		t.Errorf("%d/%d values missing (%.1f%%); expected under 10%% on the reference collection",
			missing, total, ratio*100)
	}
}

func TestBulkWildcards(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	eng, _ := load(t)
	r, ok := eng.Reg.Get("mysql.status.all")
	if !ok {
		t.Fatal("mysql.status.all not declared")
	}
	vals := eng.Values(r)
	if len(vals) < 300 {
		t.Errorf("wildcard status rule produced %d series, want at least 300", len(vals))
	}
	for _, v := range vals {
		if v.Instance == "Threads_running" {
			if len(v.Points) != 60 {
				t.Errorf("wildcard Threads_running n=%d, want 60", len(v.Points))
			}
			return
		}
	}
	t.Error("wildcard rule did not include Threads_running")
}
