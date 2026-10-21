package store_test

import (
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"ash/internal/classify"
	"ash/internal/derive"
	"ash/internal/extract"
	"ash/internal/feature"
	"ash/internal/store"
	"ash/internal/testfixture"
)

type harness struct {
	res     *derive.Resolver
	values  []*feature.Value
	results []*classify.Result
	engine  *classify.Engine
	packs   []store.Pack
}

// The harness is built once: extracting 1300 features and evaluating 178
// classifiers takes a few seconds, and every test here wants the same result.
var (
	once   sync.Once
	shared *harness
)

func setup(t *testing.T) *harness {
	t.Helper()
	testfixture.Require(t, filepath.Join("..", ".."))
	once.Do(func() { shared = build(t) })
	if shared == nil {
		t.Skip("reference collection notek/ not present")
	}
	return shared
}

func build(t *testing.T) *harness {
	t.Helper()
	root := filepath.Join("..", "..")
	dir := testfixture.Require(t, root)
	h := &harness{}
	feats := feature.NewRegistry()
	h.packs = append(h.packs, loadPacks(t, filepath.Join(root, "features"), "feature", feats.LoadPack)...)
	cls := classify.NewRegistry()
	h.packs = append(h.packs, loadPacks(t, filepath.Join(root, "classifiers"), "classifier", cls.LoadPack)...)

	c, err := extract.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	eng := extract.NewEngine(c, feats)
	h.res = derive.Install(eng)
	h.engine = classify.NewEngine(h.res, cls)
	for _, r := range feats.Rules() {
		if r.Bulk {
			continue
		}
		h.values = append(h.values, eng.Values(r)...)
	}
	h.results = h.engine.EvaluateAll()
	return h
}

func loadPacks(t *testing.T, dir, kind string, add func(string, []byte) error) []store.Pack {
	t.Helper()
	fsys := os.DirFS(dir)
	names, err := fs.Glob(fsys, "*.json")
	if err != nil || len(names) == 0 {
		t.Fatalf("no packs in %s: %v", dir, err)
	}
	sort.Strings(names)
	var out []store.Pack
	for _, n := range names {
		data, err := fs.ReadFile(fsys, n)
		if err != nil {
			t.Fatal(err)
		}
		if err := add(n, data); err != nil {
			t.Fatal(err)
		}
		out = append(out, store.Pack{Kind: kind, Name: n, Body: data})
	}
	return out
}

func open(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "ash.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func save(t *testing.T, db *store.Store, h *harness, ticket string, opts store.SaveOptions) *store.Result {
	t.Helper()
	fixtureDir, _ := testfixture.Dir(filepath.Join("..", ".."))
	id, err := store.CollectionID(fixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	info := store.RunInfo{
		Ticket: ticket, Dir: "notek", CollectionID: id, PackID: store.PackID(h.packs),
		Hostname: "notek", Iterations: 2, IntervalS: 1,
	}
	res, err := db.SaveRun(info, h.res, h.values, h.results, nil, h.packs, opts)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestSchemaRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ash.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// Re-opening an existing database must accept it, not recreate it.
	db2, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopening: %v", err)
	}
	defer db2.Close()
	if _, err := db2.Exec(`UPDATE ash_meta SET value='99' WHERE key='schema_version'`); err != nil {
		t.Fatal(err)
	}
	db2.Close()
	if _, err := store.Open(path); err == nil {
		t.Error("a database written by another schema version must be refused, not migrated silently")
	}
}

func TestSaveIsIdempotent(t *testing.T) {
	h := setup(t)
	db := open(t)

	first := save(t, db, h, "T-1", store.SaveOptions{})
	if first.Skipped || first.RunID == 0 {
		t.Fatalf("first save: %+v", first)
	}
	if first.Features == 0 || first.Classes == 0 {
		t.Fatalf("nothing stored: %+v", first)
	}

	// The same ticket, collection and packs: nothing to do.
	again := save(t, db, h, "T-1", store.SaveOptions{})
	if !again.Skipped {
		t.Error("re-importing identical data should be a no-op")
	}
	if again.RunID != first.RunID {
		t.Errorf("skip returned run %d, want the existing %d", again.RunID, first.RunID)
	}

	replaced := save(t, db, h, "T-1", store.SaveOptions{Replace: true})
	if !replaced.Replaced {
		t.Error("-replace should overwrite the existing run")
	}
	runs, err := db.Runs("")
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Errorf("replace left %d runs, want 1", len(runs))
	}
	// Replacing must not orphan the old run's rows.
	cols, rows, err := db.Query(`SELECT COUNT(*) FROM feature WHERE run_id NOT IN (SELECT id FROM run)`)
	if err != nil {
		t.Fatal(err)
	}
	if rows[0][0] != "0" {
		t.Errorf("%s = %s orphaned feature rows after replace", cols[0], rows[0][0])
	}
}

// The same collection stored under two ticket numbers must be recognisable,
// because it happens: one capture attached to two cases.
func TestSameCollectionTwoTickets(t *testing.T) {
	h := setup(t)
	db := open(t)
	save(t, db, h, "T-1", store.SaveOptions{})
	save(t, db, h, "T-2", store.SaveOptions{})
	_, rows, err := db.Query(`SELECT COUNT(DISTINCT ticket) FROM run GROUP BY collection_id`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0][0] != "2" {
		t.Errorf("expected one collection under two tickets, got %v", rows)
	}
}

func TestFeaturesRoundTrip(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	h := setup(t)
	db := open(t)
	save(t, db, h, "T-1", store.SaveOptions{})

	check := func(name, col, want string) {
		t.Helper()
		_, rows, err := db.Query(`SELECT `+col+` FROM feature WHERE name = ? AND instance = ''`, name)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 {
			t.Fatalf("%s: got %d rows", name, len(rows))
		}
		if rows[0][0] != want {
			t.Errorf("%s.%s = %q, want %q", name, col, rows[0][0], want)
		}
	}
	check("os.cpu.count", "num", "14")                        // numeric
	check("mysql.var.version", "str", "8.4.5-5.1")            // string
	check("mysql.var.innodb_flush_method", "str", "O_DIRECT") // single enum
	check("os.dmesg.oom_kill", "num", "0")                    // bool as 0/1
	check("mysql.status.Threads_running", "samples", "60")    // series length

	// A missing feature keeps its reason: absence is evidence and has to
	// survive the round trip.
	_, rows, err := db.Query(`SELECT missing, note FROM feature WHERE name='mysql.status.wsrep_flow_control_paused'`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0][0] != "1" || rows[0][1] == "" {
		t.Errorf("missing feature stored as %v, want missing=1 with a reason", rows)
	}

	// Series reducers are stored so clustering need not re-read the capture.
	_, rows, err = db.Query(`SELECT stat, value FROM feature_stat
	                          WHERE name='mysql.status.Threads_running' AND stat IN ('max','min','avg')
	                          ORDER BY stat`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("expected avg/max/min, got %v", rows)
	}
	if rows[1][1] != "3" || rows[2][1] != "2" {
		t.Errorf("Threads_running max/min stored as %v/%v, want 3/2", rows[1][1], rows[2][1])
	}

	// Set-valued enums become rows, so they can be joined on.
	_, rows, err = db.Query(`SELECT COUNT(*) FROM feature_member WHERE name='mysql.processlist.states'`)
	if err != nil {
		t.Fatal(err)
	}
	if rows[0][0] == "0" {
		t.Error("processlist states should be stored as enum members")
	}

	// Raw points only on request.
	_, rows, _ = db.Query(`SELECT COUNT(*) FROM feature_point`)
	if rows[0][0] != "0" {
		t.Errorf("points stored without -series: %v", rows[0][0])
	}
}

func TestSeriesOption(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	h := setup(t)
	db := open(t)
	res := save(t, db, h, "T-1", store.SaveOptions{Series: true})
	if res.Points == 0 {
		t.Fatal("no points stored with Series set")
	}
	_, rows, err := db.Query(`SELECT COUNT(*) FROM feature_point WHERE name='mysql.status.Threads_running'`)
	if err != nil {
		t.Fatal(err)
	}
	if rows[0][0] != "60" {
		t.Errorf("stored %s points for a 60-sample series", rows[0][0])
	}
}

// The invariant that matters most: a classifier that did not apply, or could
// not be decided, contributes no modifiers. Otherwise a later stage could
// match a cluster on evidence nobody ever collected.
func TestInapplicableClassifiersStoreNoModifiers(t *testing.T) {
	h := setup(t)
	db := open(t)
	save(t, db, h, "T-1", store.SaveOptions{})

	_, rows, err := db.Query(`SELECT COUNT(*) FROM modifier m
	                           JOIN classifier c ON c.run_id = m.run_id AND c.name = m.name
	                          WHERE c.applicable = 0 OR c.unknown = 1`)
	if err != nil {
		t.Fatal(err)
	}
	if rows[0][0] != "0" {
		t.Errorf("%s modifiers stored for classifiers that did not apply or were unknown", rows[0][0])
	}

	// The classifier row itself is still stored, with its reason: knowing
	// that Galera was checked and found absent is worth keeping.
	_, rows, err = db.Query(`SELECT applicable, reason FROM classifier WHERE name='galera.flow_control'`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0][0] != "0" || rows[0][1] == "" {
		t.Errorf("galera.flow_control stored as %v, want applicable=0 with a reason", rows)
	}
}

func TestVectorMatchesEngine(t *testing.T) {
	h := setup(t)
	db := open(t)
	r := save(t, db, h, "T-1", store.SaveOptions{})

	want := h.engine.Vector(h.results)
	got, err := db.Vector(r.RunID)
	if err != nil {
		t.Fatal(err)
	}
	// The view drops zero degrees; everything non-zero must match exactly.
	for k, v := range want {
		if v == 0 {
			if _, present := got[k]; present {
				t.Errorf("%s: zero degree should not be in the view", k)
			}
			continue
		}
		g, ok := got[k]
		if !ok {
			t.Errorf("%s missing from the stored vector", k)
			continue
		}
		if diff := g - v; diff > 1e-9 || diff < -1e-9 {
			t.Errorf("%s = %v stored, %v computed", k, g, v)
		}
	}
	if len(got) == 0 {
		t.Fatal("stored vector is empty")
	}
}

func TestClassifierEvidenceStored(t *testing.T) {
	h := setup(t)
	db := open(t)
	save(t, db, h, "T-1", store.SaveOptions{})

	// Algorithm statistics survive, so a verdict can be re-derived later.
	_, rows, err := db.Query(`SELECT stat, value FROM classifier_stat
	                           WHERE name='saturation.profile' AND grp='shape' AND stat='kendall_tau'`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Errorf("shape statistics not stored: %v", rows)
	}
	// And the human-readable evidence line.
	_, rows, err = db.Query(`SELECT evidence FROM classifier_group
	                          WHERE name='cpu.core_balance' AND grp='balance'`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0][0] == "" {
		t.Errorf("imbalance evidence not stored: %v", rows)
	}
	// The label a human reads.
	_, rows, err = db.Query(`SELECT label FROM classifier WHERE name='cpu.usage'`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0][0] == "" {
		t.Errorf("cpu.usage label not stored: %v", rows)
	}
}

func TestPacksStoredOncePerFingerprint(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	h := setup(t)
	db := open(t)
	save(t, db, h, "T-1", store.SaveOptions{})
	save(t, db, h, "T-2", store.SaveOptions{})
	_, rows, err := db.Query(`SELECT COUNT(*) FROM pack`)
	if err != nil {
		t.Fatal(err)
	}
	if rows[0][0] != "23" {
		t.Errorf("stored %s pack rows for two runs of the same packs, want 23", rows[0][0])
	}
	// A stored run can still be interpreted after features/ has moved on.
	_, rows, err = db.Query(`SELECT COUNT(*) FROM pack p JOIN run r ON r.pack_id = p.pack_id
	                          WHERE r.ticket='T-1' AND p.kind='classifier'`)
	if err != nil {
		t.Fatal(err)
	}
	if rows[0][0] == "0" {
		t.Error("classifier packs not linked to the run that used them")
	}
}

func TestFingerprints(t *testing.T) {
	notek := testfixture.Require(t, filepath.Join("..", ".."))
	a, err := store.CollectionID(notek)
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.CollectionID(notek)
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Errorf("collection fingerprint is not stable: %s vs %s", a, b)
	}
	if a == "" || len(a) < 16 {
		t.Errorf("implausible fingerprint %q", a)
	}
	// A different directory must fingerprint differently.
	other := t.TempDir()
	os.WriteFile(filepath.Join(other, "x-trigger"), []byte("nothing"), 0o644)
	c, err := store.CollectionID(other)
	if err != nil {
		t.Fatal(err)
	}
	if c == a {
		t.Error("different collections produced the same fingerprint")
	}

	// The pack fingerprint must change when a pack changes: that is the
	// signal that stored runs need re-scanning.
	p1 := []store.Pack{{Kind: "feature", Name: "a.json", Body: []byte(`{"pack":"a"}`)}}
	p2 := []store.Pack{{Kind: "feature", Name: "a.json", Body: []byte(`{"pack":"b"}`)}}
	if store.PackID(p1) == store.PackID(p2) {
		t.Error("changing a pack must change the pack fingerprint")
	}
	// And it must not depend on load order.
	x := []store.Pack{
		{Kind: "feature", Name: "a.json", Body: []byte("1")},
		{Kind: "classifier", Name: "b.json", Body: []byte("2")},
	}
	y := []store.Pack{x[1], x[0]}
	if store.PackID(x) != store.PackID(y) {
		t.Error("pack fingerprint depends on order")
	}
}

func TestRunsListing(t *testing.T) {
	h := setup(t)
	db := open(t)
	save(t, db, h, "T-1", store.SaveOptions{})
	save(t, db, h, "T-2", store.SaveOptions{})

	all, err := db.Runs("")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("got %d runs, want 2", len(all))
	}
	if all[0].ID < all[1].ID {
		t.Error("runs should come back newest first")
	}
	one, err := db.Runs("T-2")
	if err != nil {
		t.Fatal(err)
	}
	if len(one) != 1 || one[0].Ticket != "T-2" {
		t.Errorf("ticket filter returned %v", one)
	}
	if one[0].Features == 0 || one[0].Classifiers == 0 || one[0].Hostname != "notek" {
		t.Errorf("run metadata not stored: %+v", one[0])
	}
}

func TestViews(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	h := setup(t)
	db := open(t)
	save(t, db, h, "T-1", store.SaveOptions{})
	for _, v := range []string{"vector", "latest_run", "verdict", "run_pack"} {
		if _, _, err := db.Query(`SELECT * FROM ` + v + ` LIMIT 1`); err != nil {
			t.Errorf("view %s: %v", v, err)
		}
	}
	// The headline verdict is the one a reader wants first.
	_, rows, err := db.Query(`SELECT label FROM verdict WHERE name='saturation.headline'`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0][0] != "insufficient_evidence" {
		t.Errorf("headline verdict = %v", rows)
	}
}

// Reading a run back has to return every group's modifiers, not just the last
// one's. This failed once because the reader held pointers into a slice it was
// still appending to, so every group but the final one silently lost its
// modifiers -- a classifier with a level and a dynamics group came back with
// only the dynamics degrees.
func TestClassifiersReadBackAllGroups(t *testing.T) {
	h := setup(t)
	db := open(t)
	save(t, db, h, "T-1", store.SaveOptions{})
	run, err := db.FindRun("T-1", 0)
	if err != nil {
		t.Fatal(err)
	}

	got, err := db.Classifiers(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(h.results) {
		t.Fatalf("read back %d classifiers, stored %d", len(got), len(h.results))
	}

	// Compare against what was written, classifier by classifier.
	want := map[string]*classify.Result{}
	for _, r := range h.results {
		want[r.Name] = r
	}
	multiGroup := 0
	for _, c := range got {
		w, ok := want[c.Name]
		if !ok {
			t.Errorf("unexpected classifier %q", c.Name)
			continue
		}
		if c.Applicable != w.Applicable || c.Unknown != w.Unknown {
			t.Errorf("%s: applicable/unknown = %v/%v, want %v/%v",
				c.Name, c.Applicable, c.Unknown, w.Applicable, w.Unknown)
		}
		if len(c.Groups) != len(w.Groups) {
			t.Errorf("%s: %d groups read back, %d stored", c.Name, len(c.Groups), len(w.Groups))
			continue
		}
		if len(c.Groups) > 1 {
			multiGroup++
		}
		if !c.Applicable || c.Unknown {
			continue // modifiers are deliberately not stored for these
		}
		for _, wg := range w.Groups {
			if wg.Unknown {
				continue
			}
			var rg *store.StoredGroup
			for i := range c.Groups {
				if c.Groups[i].Name == wg.Name {
					rg = &c.Groups[i]
				}
			}
			if rg == nil {
				t.Errorf("%s: group %q missing", c.Name, wg.Name)
				continue
			}
			if len(rg.Modifiers) != len(wg.Modifiers) {
				t.Errorf("%s group %q: %d modifiers read back, %d stored",
					c.Name, wg.Name, len(rg.Modifiers), len(wg.Modifiers))
				continue
			}
			byName := map[string]float64{}
			for _, m := range rg.Modifiers {
				byName[m.Name] = m.Degree
			}
			for _, wm := range wg.Modifiers {
				if d, ok := byName[wm.Name]; !ok {
					t.Errorf("%s group %q: modifier %q missing", c.Name, wg.Name, wm.Name)
				} else if math.Abs(d-wm.Degree) > 1e-9 {
					t.Errorf("%s.%s = %v read back, %v stored", c.Name, wm.Name, d, wm.Degree)
				}
			}
		}
	}
	if multiGroup < 10 {
		t.Errorf("only %d multi-group classifiers read back; the regression needs several to be meaningful",
			multiGroup)
	}
}

func TestClassifiersReadBackEvidence(t *testing.T) {
	h := setup(t)
	db := open(t)
	save(t, db, h, "T-1", store.SaveOptions{})
	run, _ := db.FindRun("T-1", 0)
	got, err := db.Classifiers(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var withEvidence, withStats int
	for _, c := range got {
		for _, g := range c.Groups {
			if len(g.Evidence) > 0 {
				withEvidence++
			}
			if len(g.Statistics) > 0 {
				withStats++
			}
		}
	}
	if withEvidence == 0 {
		t.Error("no group evidence read back; the algorithms' reasoning should survive storage")
	}
	if withStats == 0 {
		t.Error("no algorithm statistics read back")
	}
	// A classifier that did not apply keeps its reason, which is the whole
	// point of storing it at all.
	for _, c := range got {
		if !c.Applicable {
			if c.Reason == "" {
				t.Errorf("%s did not apply but came back without a reason", c.Name)
			}
			if len(c.Groups) > 0 {
				for _, g := range c.Groups {
					if len(g.Modifiers) > 0 {
						t.Errorf("%s does not apply but has stored modifiers in %q", c.Name, g.Name)
					}
				}
			}
			break
		}
	}
}

func TestFeaturesReadBack(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	h := setup(t)
	db := open(t)
	save(t, db, h, "T-1", store.SaveOptions{})
	run, _ := db.FindRun("T-1", 0)

	all, err := db.Features(run.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != run.Features {
		t.Errorf("read back %d features, run records %d", len(all), run.Features)
	}

	// The glob filters by name.
	cpu, err := db.Features(run.ID, "os.cpu.*")
	if err != nil {
		t.Fatal(err)
	}
	if len(cpu) == 0 || len(cpu) >= len(all) {
		t.Fatalf("glob returned %d of %d features", len(cpu), len(all))
	}
	for _, f := range cpu {
		if !strings.HasPrefix(f.Name, "os.cpu.") {
			t.Errorf("glob returned %q", f.Name)
		}
	}

	// A time-series comes back with its reducers, an enum set with members,
	// and a missing feature with its reason.
	one, err := db.Features(run.ID, "mysql.status.Threads_running")
	if err != nil {
		t.Fatal(err)
	}
	if len(one) != 1 {
		t.Fatalf("expected one feature, got %d", len(one))
	}
	if one[0].Samples != 60 {
		t.Errorf("samples = %d, want 60", one[0].Samples)
	}
	for _, stat := range []string{"avg", "min", "max", "slope"} {
		if _, ok := one[0].Stats[stat]; !ok {
			t.Errorf("reducer %q missing from the stored series", stat)
		}
	}
	states, err := db.Features(run.ID, "mysql.processlist.states")
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 || len(states[0].Members) == 0 {
		t.Errorf("enum set came back without members: %+v", states)
	}
	var missing int
	for _, f := range all {
		if f.Missing {
			missing++
			if f.Note == "" {
				t.Errorf("%s is missing but came back without a reason", f.Name)
			}
		}
	}
	if missing != run.Missing {
		t.Errorf("%d missing features read back, run records %d", missing, run.Missing)
	}
}

func TestFindRunAndTickets(t *testing.T) {
	h := setup(t)
	db := open(t)
	save(t, db, h, "T-1", store.SaveOptions{})
	save(t, db, h, "T-2", store.SaveOptions{})

	tickets, err := db.Tickets()
	if err != nil {
		t.Fatal(err)
	}
	if len(tickets) != 2 || tickets[0] != "T-1" {
		t.Errorf("tickets = %v", tickets)
	}
	r, err := db.FindRun("T-2", 0)
	if err != nil || r.Ticket != "T-2" {
		t.Errorf("FindRun by ticket = %+v, %v", r, err)
	}
	byID, err := db.FindRun("", r.ID)
	if err != nil || byID.ID != r.ID {
		t.Errorf("FindRun by id = %+v, %v", byID, err)
	}
	// An unknown ticket has to say what is available, not just fail.
	_, err = db.FindRun("nope", 0)
	if err == nil {
		t.Fatal("expected an error for an unknown ticket")
	}
	if !strings.Contains(err.Error(), "T-1") {
		t.Errorf("the error should list the stored tickets, got %q", err)
	}
	if _, err := db.FindRun("", 9999); err == nil {
		t.Error("expected an error for an unknown run id")
	}
}

func TestRunVectorForMatchesStoredModifiers(t *testing.T) {
	testfixture.RequireDefault(t, filepath.Join("..", ".."))
	h := setup(t)
	db := open(t)
	save(t, db, h, "T-1", store.SaveOptions{})
	run, _ := db.FindRun("T-1", 0)

	v, err := db.RunVectorFor(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if v.Ticket != "T-1" {
		t.Errorf("ticket = %q", v.Ticket)
	}
	// Zero degrees are included: a modifier that was evaluated and came out
	// zero is evidence, unlike one that is absent.
	var zeros int
	for _, d := range v.Degrees {
		if d == 0 {
			zeros++
		}
	}
	if zeros == 0 {
		t.Error("no zero degrees in the vector; evaluated-and-zero must be distinguishable from absent")
	}
	// The view-based Vector() drops those zeros, so it must be smaller.
	view, err := db.Vector(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(view) >= len(v.Degrees) {
		t.Errorf("the vector view (%d) should hold fewer entries than the full vector (%d)",
			len(view), len(v.Degrees))
	}
	for _, c := range h.results {
		if !c.Applicable || c.Unknown {
			if _, present := v.Confidence[c.Name]; present {
				t.Errorf("%s did not apply but appears in the confidence map", c.Name)
			}
			continue
		}
		if _, present := v.Confidence[c.Name]; !present {
			t.Errorf("%s was decided but has no confidence recorded", c.Name)
		}
	}
}
