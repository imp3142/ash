package store_test

import (
	"path/filepath"
	"testing"
	"time"

	"ash/internal/classify"
	"ash/internal/store"
)

// Evidence stored with a run comes back as it went in, and a run stored
// before evidence existed reads as having none, without touching the schema.
func TestEvidenceRoundTrip(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "ash.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	old := saveWithActions(t, db, "T-OLD", nil)
	if got, err := db.Evidence(old); err != nil || got != nil {
		t.Fatalf("evidence before any was stored = %v, %v; want none", got, err)
	}

	run := saveWithActions(t, db, "T-1", nil)
	v := 84.0
	in := []*classify.Evidence{{
		Classifier: "io.write_latency", Applicable: true, Samples: 3,
		Series: []classify.EvidencePoint{{T: 1000, I: 0, V: 1}, {T: 2000, I: 1, V: 84}, {T: 3000, I: 2, V: 2}},
		Groups: []classify.GroupEvidence{{Name: "level", Type: "bands", Of: "max", Value: &v,
			Modifiers: []classify.ModifierEvidence{{Name: "severe", Degree: 1, Held: 1.0 / 3,
				Windows: []classify.EvidenceWindow{{From: classify.EvidencePoint{T: 2000, I: 1, V: 84},
					To: classify.EvidencePoint{T: 2000, I: 1, V: 84}, Peak: classify.EvidencePoint{T: 2000, I: 1, V: 84}}}}}}},
	}}
	if err := db.SaveEvidence(run, in); err != nil {
		t.Fatal(err)
	}
	got, err := db.Evidence(run)
	if err != nil {
		t.Fatal(err)
	}
	ev := got["io.write_latency"]
	if ev == nil || len(ev.Series) != 3 || len(ev.Groups) != 1 || *ev.Groups[0].Value != 84 {
		t.Fatalf("round trip = %+v", ev)
	}
	if w := ev.Groups[0].Modifiers[0].Windows; len(w) != 1 || w[0].Peak.T != 2000 {
		t.Errorf("windows = %+v", w)
	}
	if got, _ := db.Evidence(old); got != nil {
		t.Errorf("the older run gained evidence: %v", got)
	}
}

// A run's attachment kind and span come back with its vector; a run stored
// before attachments were recorded reads as pt-stalk.
func TestAttachmentRoundTrip(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "ash.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	old := saveWithActions(t, db, "T-1", nil)
	vecs, err := db.TicketVectors("T-1")
	if err != nil || len(vecs) != 1 || vecs[0].Kind != "pt-stalk" {
		t.Fatalf("before any attachment: %+v %v", vecs, err)
	}
	from := time.Date(2019, 1, 1, 12, 0, 0, 0, time.UTC)
	if err := db.SaveAttachment(old, store.Attachment{Kind: "error-log", Name: "mysqld.err",
		From: from, To: from.Add(time.Hour), Zoned: true}); err != nil {
		t.Fatal(err)
	}
	vecs, _ = db.TicketVectors("T-1")
	if v := vecs[0]; v.Kind != "error-log" || !v.SpanFrom.Equal(from) || !v.SpanTo.Equal(from.Add(time.Hour)) || !v.SpanZoned {
		t.Errorf("attachment = %+v", v)
	}
}
