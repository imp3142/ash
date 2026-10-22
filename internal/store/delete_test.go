package store_test

import (
	"strings"
	"testing"

	"ash/internal/store"
)

// Deleting a ticket removes its runs with everything that hangs off them,
// its replies and its note, and nothing of any other ticket.
func TestDeleteTicket(t *testing.T) {
	db := open(t)
	sql := db.DB()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := sql.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	for i, tk := range []string{"CS1", "CS1", "CS2"} {
		exec(`INSERT INTO run(id, ticket, dir, collection_id, pack_id, imported_at) VALUES (?, ?, 'd', ?, 'p', 'now')`, i+1, tk, i)
		exec(`INSERT INTO feature(run_id, name, type) VALUES (?, 'f', 'numeric')`, i+1)
	}
	if err := db.Annotate(store.TicketNote{Ticket: "CS1", Resolution: "fixed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveReply(store.Reply{Ticket: "CS1", Decision: "answerable", Brief: "b"}); err != nil {
		t.Fatal(err)
	}

	f, err := db.DeleteTicket("CS1")
	if err != nil {
		t.Fatal(err)
	}
	if f.Runs != 2 || f.Replies != 1 || !f.Note {
		t.Errorf("forgotten %+v", f)
	}
	count := func(q string, args ...any) (n int) {
		t.Helper()
		if err := sql.QueryRow(q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(`SELECT count(*) FROM feature`); n != 1 {
		t.Errorf("%d feature rows left, want CS2's one: the cascade did not run", n)
	}
	if n := count(`SELECT count(*) FROM run WHERE ticket='CS2'`); n != 1 {
		t.Error("another ticket's run went too")
	}
	if _, err := db.DeleteTicket("CS1"); err == nil || !strings.Contains(err.Error(), "no ticket") {
		t.Errorf("deleting it again: %v", err)
	}
}

// A history written before replies were saved has no reply table, and a
// ticket in it must still be removable.
func TestDeleteTicketWithoutReplyTable(t *testing.T) {
	db := open(t)
	sql := db.DB()
	for _, q := range []string{
		`DROP TABLE IF EXISTS reply`,
		`INSERT INTO run(id, ticket, dir, collection_id, pack_id, imported_at) VALUES (1, 'OLD1', 'd', 'c', 'p', 'now')`,
	} {
		if _, err := sql.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	f, err := db.DeleteTicket("OLD1")
	if err != nil {
		t.Fatalf("an old history: %v", err)
	}
	if f.Runs != 1 || f.Replies != 0 {
		t.Errorf("forgotten %+v", f)
	}
}
