package action_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"ash/internal/action"
	"ash/internal/classify"
	"ash/internal/cluster"
	"ash/internal/derive"
	"ash/internal/extract"
	"ash/internal/feature"
)

const root = "../.."

func loadDir(t *testing.T, dir string, add func(string, []byte) error) {
	t.Helper()
	fsys := os.DirFS(dir)
	names, err := fs.Glob(fsys, "*.json")
	if err != nil || len(names) == 0 {
		t.Fatalf("no packs in %s: %v", dir, err)
	}
	sort.Strings(names)
	for _, n := range names {
		data, err := fs.ReadFile(fsys, n)
		if err != nil {
			t.Fatal(err)
		}
		if err := add(n, data); err != nil {
			t.Fatal(err)
		}
	}
}

type layers struct {
	feats    *feature.Registry
	cls      *classify.Registry
	clusters *cluster.Registry
	actions  *action.Registry
}

func loadAll(t *testing.T) layers {
	t.Helper()
	l := layers{feature.NewRegistry(), classify.NewRegistry(), cluster.NewRegistry(), action.NewRegistry()}
	loadDir(t, filepath.Join(root, "features"), l.feats.LoadPack)
	loadDir(t, filepath.Join(root, "classifiers"), l.cls.LoadPack)
	loadDir(t, filepath.Join(root, "clusters"), l.clusters.LoadPack)
	loadDir(t, filepath.Join(root, "actions"), l.actions.LoadPack)
	return l
}

func (l layers) isCluster(name string) bool {
	_, ok := l.clusters.Get(name)
	return ok
}

func TestPacksValidate(t *testing.T) {
	l := loadAll(t)
	if p := action.Validate(l.actions, l.cls, l.feats, l.isCluster); len(p) > 0 {
		t.Errorf("validation problems:\n%s", strings.Join(p, "\n"))
	}
}

// The validator is what keeps a typo in a pack from turning into an action
// that silently never fires, so it has to catch each kind of mistake.
func TestValidatorCatchesMistakes(t *testing.T) {
	l := loadAll(t)
	reg := action.NewRegistry()
	err := reg.LoadPack("bad.json", []byte(`{"pack": "bad", "actions": [
		{"name": "a.unknown_classifier", "title": "t", "kind": "violation", "severity": "low",
		 "when": "{@no.such_classifier.high}", "do": "d", "why": "w"},
		{"name": "a.unknown_feature", "title": "t", "kind": "remedy", "severity": "low",
		 "when": "{os.no_such_feature} > 1", "do": "d", "why": "w"},
		{"name": "a.unknown_cluster", "title": "t", "kind": "remedy", "severity": "low",
		 "when": "{#cluster.no_such_cluster}", "do": "d", "why": "w"},
		{"name": "a.bad_kind", "title": "t", "kind": "advice", "severity": "urgent",
		 "when": "1", "do": "d", "why": "w"},
		{"name": "a.single_band_negation", "title": "t", "kind": "violation", "severity": "low",
		 "when": "fnot({@cpu.usage.high})", "do": "d", "why": "w"},
		{"name": "a.no_why", "title": "t", "kind": "violation", "severity": "low",
		 "when": "1", "do": "d", "supersedes": ["a.missing"], "evidence": ["os.not_a_feature"]},
		{"name": "a.thumb_unsourced", "title": "t", "kind": "rule_of_thumb", "severity": "low", "labels": ["innodb"],
		 "when": "1", "do": "d", "why": "w"},
		{"name": "a.bad_label", "title": "t", "kind": "remedy", "severity": "low", "labels": ["io"],
		 "source": "percona.com", "when": "1", "do": "d", "why": "w"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	problems := strings.Join(action.Validate(reg, l.cls, l.feats, l.isCluster), "\n")
	for _, want := range []string{
		`a.unknown_classifier [bad]: when references unknown classifier`,
		`a.unknown_feature [bad]: when references unknown feature "os.no_such_feature"`,
		`a.unknown_cluster [bad]: when references unknown cluster "cluster.no_such_cluster"`,
		`a.bad_kind [bad]: unknown kind "advice"`,
		`a.bad_kind [bad]: unknown severity "urgent"`,
		`a.single_band_negation [bad]: when negates "cpu.usage.high"`,
		`a.no_why [bad]: an obvious action needs both what to do and why`,
		`a.no_why [bad]: supersedes unknown action "a.missing"`,
		`a.no_why [bad]: evidence references unknown feature "os.not_a_feature"`,
		`a.no_why [bad]: no labels`,
		`a.thumb_unsourced [bad]: a rule of thumb needs a source`,
		`a.bad_label [bad]: label "io" is not in the vocabulary`,
		`a.bad_label [bad]: source "percona.com" is not a URL`,
	} {
		if !strings.Contains(problems, want) {
			t.Errorf("validator missed %q; it reported:\n%s", want, problems)
		}
	}
}

// When a stronger action fires, the weaker one it supersedes is kept out of
// the report rather than saying the same thing twice; when only the weaker one
// holds, it is reported.
func TestSupersededActionIsNotReported(t *testing.T) {
	reg := action.NewRegistry()
	err := reg.LoadPack("s.json", []byte(`{"pack": "s", "actions": [
		{"name": "a.strong", "title": "strong", "kind": "remedy", "severity": "high",
		 "when": "{#cluster.strong}", "do": "d", "why": "w", "supersedes": ["a.weak"]},
		{"name": "a.weak", "title": "weak", "kind": "violation", "severity": "low",
		 "when": "1", "do": "d", "why": "w"},
		{"name": "a.half", "title": "half", "kind": "violation", "severity": "critical",
		 "when": "0.3", "do": "d", "why": "w"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	ce := classify.NewEngine(&derive.Resolver{Interval: 1}, classify.NewRegistry())

	fired := names(action.Fired(action.Evaluate(reg, ce, map[string]float64{"cluster.strong": 0.9})))
	if fired != "a.strong" {
		t.Errorf("with the strong action holding, fired = %q, want only a.strong", fired)
	}
	all := action.Evaluate(reg, ce, map[string]float64{"cluster.strong": 0.9})
	for _, r := range all {
		if r.Name == "a.weak" && r.SupersededBy != "a.strong" {
			t.Errorf("a.weak superseded by %q, want a.strong", r.SupersededBy)
		}
	}
	fired = names(action.Fired(action.Evaluate(reg, ce, map[string]float64{"cluster.strong": 0.1})))
	if fired != "a.weak" {
		t.Errorf("with the strong action not holding, fired = %q, want a.weak", fired)
	}
}

func names(rs []*action.Result) string {
	var out []string
	for _, r := range rs {
		out = append(out, r.Name)
	}
	return strings.Join(out, ",")
}

func evaluate(t *testing.T, name string) map[string]*action.Result {
	t.Helper()
	dir := filepath.Join(root, name)
	if _, err := os.Stat(dir); err != nil {
		t.Skipf("collection %s is not in this checkout", name)
	}
	l := loadAll(t)
	c, err := extract.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	ce := classify.NewEngine(derive.Install(extract.NewEngine(c, l.feats)), l.cls)
	v := cluster.Vector{Degrees: ce.Vector(ce.EvaluateAll()), Confidence: map[string]float64{}}
	byCluster := map[string]float64{}
	for _, m := range l.clusters.EvaluateAll(v) {
		byCluster[m.Cluster] = m.Degree
	}
	out := map[string]*action.Result{}
	for _, r := range action.Fired(action.Evaluate(l.actions, ce, byCluster)) {
		out[r.Name] = r
	}
	return out
}

func expectFired(t *testing.T, fired map[string]*action.Result, want, notWant []string) {
	t.Helper()
	for _, n := range want {
		if fired[n] == nil {
			t.Errorf("%s did not fire", n)
		}
	}
	for _, n := range notWant {
		if fired[n] != nil {
			t.Errorf("%s fired at %.2f, want it silent", n, fired[n].Degree)
		}
	}
}

// am-icnlnkt-d002: datadir on NFSv3 without nconnect, 88% of RAM in huge
// pages holding the pool with swap left over, and the general log on.
func TestActionsOnNetworkStorage(t *testing.T) {
	fired := evaluate(t, "am-icnlnkt-d002")
	expectFired(t, fired,
		[]string{"action.hugepage_squeeze", "action.nfs_single_connection", "action.general_log_on",
			"action.network_filesystem_full", "action.collection_without_sysstat"},
		[]string{"action.thp_enabled", "action.swappiness_default", "action.hugepages_unused",
			"action.filesystem_full", "action.slow_log_off", "action.buffer_pool_oversubscribed",
			// NFS, so no claim about local flash; O_DIRECT, so no double buffering.
			"action.flush_neighbors_on_flash", "action.change_buffering_on_flash", "action.flush_method_buffered"})
	// innodb_thread_concurrency = 16 on this server: a rule of thumb, with its source.
	if r := fired["action.thread_concurrency_set"]; r == nil || r.Kind != action.RuleOfThumb || r.Source == "" {
		t.Errorf("thread_concurrency_set = %+v, want a fired rule of thumb with a source", r)
	}
	if r := fired["action.hugepage_squeeze"]; r != nil && len(r.Evidence) == 0 {
		t.Error("hugepage_squeeze fired with no evidence shown")
	}
}

// abcd: a local NVMe sandbox with kernel defaults and nothing exotic.
func TestActionsOnLocalStorage(t *testing.T) {
	fired := evaluate(t, "abcd")
	expectFired(t, fired,
		[]string{"action.thp_enabled", "action.swappiness_default"},
		[]string{"action.hugepage_squeeze", "action.nfs_single_connection", "action.network_filesystem_full",
			"action.collection_without_sysstat", "action.general_log_on",
			// innodb_flush_neighbors is already 0 here.
			"action.flush_neighbors_on_flash"})
	// A 128 MiB pool missing reads on a 64 GiB host.
	if fired["action.buffer_pool_small"] == nil {
		t.Error("buffer_pool_small did not fire")
	}
}
