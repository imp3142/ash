package store_test

import (
	"path/filepath"
	"testing"

	"ash/internal/store"
)

// Each capture of a ticket contributes its newest run: re-storing a capture
// with new packs replaces it, and a second capture is kept beside it.
func TestVectorsPerCapture(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "ash.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	save := func(ticket, coll, pack string) int64 {
		res, err := db.SaveRun(store.RunInfo{Ticket: ticket, Dir: "/d/" + coll, CollectionID: coll, PackID: pack},
			nil, nil, nil, nil, nil, store.SaveOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return res.RunID
	}
	save("CS1", "node1", "old")
	n1 := save("CS1", "node1", "new")
	n2 := save("CS1", "node2", "new")
	other := save("CS2", "x", "new")

	vecs, err := db.Vectors(true)
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64]string{}
	for _, v := range vecs {
		got[v.RunID] = v.Ticket + " " + v.CollectionID + " " + v.Dir
	}
	want := map[int64]string{n1: "CS1 node1 /d/node1", n2: "CS1 node2 /d/node2", other: "CS2 x /d/x"}
	if len(got) != len(want) {
		t.Fatalf("vectors = %v, want %v", got, want)
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("run %d = %q, want %q", id, got[id], w)
		}
	}
	tv, err := db.TicketVectors("CS1")
	if err != nil || len(tv) != 2 {
		t.Fatalf("TicketVectors(CS1) = %d, %v; want 2", len(tv), err)
	}
}

func TestRepliesRoundTrip(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "ash.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if rs, err := db.Replies("CS1"); err != nil || len(rs) != 0 {
		t.Fatalf("before any reply: %v, %v", rs, err)
	}
	if _, err := db.SaveReply(store.Reply{Ticket: "CS1", Decision: "declined", Brief: "b1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveReply(store.Reply{Ticket: "CS1", Decision: "answerable", Brief: "b2", Text: "do X",
		Provider: "claude", Model: "m", Precedents: []string{"CS7", "CS9"}, RunIDs: []int64{4, 5}}); err != nil {
		t.Fatal(err)
	}
	rs, err := db.Replies("CS1")
	if err != nil || len(rs) != 2 {
		t.Fatalf("replies = %v, %v", rs, err)
	}
	r := rs[0]
	if r.Decision != "answerable" || r.Text != "do X" || len(r.Precedents) != 2 || r.Precedents[1] != "CS9" ||
		len(r.RunIDs) != 2 || r.CreatedAt == "" {
		t.Errorf("newest reply = %+v", r)
	}
	if rs[1].Text != "" || rs[1].Decision != "declined" {
		t.Errorf("declined reply = %+v", rs[1])
	}
}
