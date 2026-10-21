package store_test

import (
	"path/filepath"
	"testing"

	"ash/internal/action"
	"ash/internal/store"
)

func saveWithActions(t *testing.T, db *store.Store, ticket string, actions []*action.Result) int64 {
	t.Helper()
	res, err := db.SaveRun(store.RunInfo{Ticket: ticket, Dir: ticket, CollectionID: "c-" + ticket, PackID: "p"},
		nil, nil, nil, actions, nil, store.SaveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return res.RunID
}

// A stored run keeps what ASH told the engineer: the verdict, the text and
// the evidence, in reporting order.
func TestActionsRoundTrip(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "ash.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id := saveWithActions(t, db, "CS-1", []*action.Result{
		{Name: "action.slow_log_off", Title: "slow log off", Kind: "violation", Severity: "low",
			Degree: 1, Fired: true, Do: "turn it on", Why: "it is cheap"},
		{Name: "action.thp_enabled", Kind: "violation", Severity: "medium", Degree: 1,
			SupersededBy: "action.thp_stalling"},
		{Name: "action.general_log_on", Title: "general log on", Kind: "violation", Severity: "medium",
			Degree: 0.9, Fired: true, Cost: "online", Labels: []string{"observability", "performance"},
			Source:   "https://example.com/post",
			Evidence: []action.Shown{{Ref: "mysql.var.general_log", Value: "true"}}},
	})
	got, recorded, err := db.Actions(id)
	if err != nil {
		t.Fatal(err)
	}
	if !recorded || len(got) != 3 {
		t.Fatalf("recorded=%v, %d actions; want 3 recorded", recorded, len(got))
	}
	if got[0].Name != "action.general_log_on" || got[1].Name != "action.slow_log_off" || got[2].Fired {
		t.Errorf("order = %s, %s, %s; want fired by severity, then the rest", got[0].Name, got[1].Name, got[2].Name)
	}
	if len(got[0].Labels) != 2 || got[0].Labels[1] != "performance" || got[0].Source != "https://example.com/post" {
		t.Errorf("labels or source lost: %+v", got[0])
	}
	if e := got[0].Evidence; len(e) != 1 || e[0].Value != "true" || got[0].Cost != "online" {
		t.Errorf("evidence or cost lost: %+v", got[0])
	}
	if got[2].SupersededBy != "action.thp_stalling" {
		t.Errorf("superseded_by = %q", got[2].SupersededBy)
	}
}

// A database written before the action table existed must keep opening, must
// not be changed by reading it, and must say its runs have nothing recorded
// rather than that nothing fired.
func TestActionsOnAnOlderDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ash.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	old := saveWithActions(t, db, "CS-old", nil)
	if _, err := db.Exec(`DROP TABLE action`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	db, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, recorded, err := db.Actions(old); err != nil || recorded {
		t.Fatalf("older run: recorded=%v err=%v, want not recorded", recorded, err)
	}
	_, rows, err := db.Query(`SELECT name FROM sqlite_master WHERE name='action'`)
	if err != nil || len(rows) != 0 {
		t.Fatalf("reading an older database created the action table: %v %v", rows, err)
	}

	id := saveWithActions(t, db, "CS-new", []*action.Result{{Name: "action.x", Fired: true, Severity: "low"}})
	if got, recorded, _ := db.Actions(id); !recorded || len(got) != 1 {
		t.Errorf("new run on an older database: recorded=%v, %d actions", recorded, len(got))
	}
	if _, recorded, _ := db.Actions(old); recorded {
		t.Error("the older run gained actions it was never evaluated with")
	}
}

// An action table created before labels and sources existed is read as it is,
// and gains the columns on the next write.
func TestActionTableFromBeforeLabels(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "ash.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	old := saveWithActions(t, db, "CS-old", []*action.Result{{Name: "action.x", Fired: true, Severity: "low"}})
	for _, c := range []string{"labels", "source"} {
		if _, err := db.Exec(`ALTER TABLE action DROP COLUMN ` + c); err != nil {
			t.Fatal(err)
		}
	}
	if got, recorded, err := db.Actions(old); err != nil || !recorded || len(got) != 1 {
		t.Fatalf("reading the older table: %v %v %v", got, recorded, err)
	}
	id := saveWithActions(t, db, "CS-new", []*action.Result{{Name: "action.y", Fired: true, Severity: "low",
		Labels: []string{"storage"}, Source: "https://example.com"}})
	got, _, err := db.Actions(id)
	if err != nil || len(got) != 1 || len(got[0].Labels) != 1 || got[0].Source != "https://example.com" {
		t.Fatalf("after the upgrade: %+v %v", got, err)
	}
}
