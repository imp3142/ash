package guard

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ash/internal/llm"
)

func TestDecide(t *testing.T) {
	r := Rules{
		Config:  map[string]string{"tickets__*": "allow", "tickets__add_work_note": "deny", "kb__*": "ask"},
		Trusted: map[string]bool{"sn__get_ticket": true},
	}
	for tool, want := range map[string]Policy{
		"sn__get_ticket":         Allow,
		"sn__addComment":         Deny,
		"sn__update_incident":    Deny,
		"sn__close_case":         Deny,
		"sn__search_kb":          Ask,
		"sn__get_attachment":     Ask,
		"tickets__list":          Allow,
		"tickets__add_work_note": Deny,
		"kb__create_article":     Ask,
	} {
		if got, why := r.Decide(tool); got != want {
			t.Errorf("%s: %s (%s), want %s", tool, got, why, want)
		}
	}
}

func TestGateAsk(t *testing.T) {
	g := NewGate(time.Second)
	ran := 0
	tool := llm.Tool{Name: "sn__search_kb", Call: func(context.Context, json.RawMessage) (string, error) { ran++; return "ok", nil }}
	w := g.Wrap(tool, Rules{}, 7, "worker")

	done := make(chan error, 1)
	go func() { _, err := w.Call(context.Background(), json.RawMessage(`{}`)); done <- err }()
	waitPending(t, g, 1)
	p := g.Pending(7)[0]
	if err := g.Decide(p.ID, true, true, ""); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || ran != 1 {
		t.Fatalf("approved call: %v ran=%d", err, ran)
	}
	// Remembered for this case: no second question.
	if _, err := w.Call(context.Background(), nil); err != nil || ran != 2 {
		t.Fatalf("remembered call: %v ran=%d", err, ran)
	}
	// Another case asks again; deny it.
	w2 := g.Wrap(tool, Rules{}, 8, "worker")
	go func() { _, err := w2.Call(context.Background(), nil); done <- err }()
	waitPending(t, g, 1)
	g.Decide(g.Pending(8)[0].ID, false, false, "not now")
	if err := <-done; err == nil || !strings.Contains(err.Error(), "not now") || ran != 2 {
		t.Fatalf("denied call: %v ran=%d", err, ran)
	}
	// Timeout.
	g.timeout = 20 * time.Millisecond
	if _, err := w2.Call(context.Background(), nil); err == nil || len(g.Pending(0)) != 0 {
		t.Fatalf("timed-out call: %v", err)
	}
}

func TestGateDeny(t *testing.T) {
	g := NewGate(time.Second)
	w := g.Wrap(llm.Tool{Name: "sn__post_reply", Call: func(context.Context, json.RawMessage) (string, error) {
		t.Fatal("a denied tool ran")
		return "", nil
	}}, Rules{}, 1, "worker")
	if _, err := w.Call(context.Background(), nil); err == nil {
		t.Fatal("no error from a denied tool")
	}
}

func waitPending(t *testing.T, g *Gate, n int) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if len(g.Pending(0)) == n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("pending = %d, want %d", len(g.Pending(0)), n)
}
