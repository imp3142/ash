package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"ash/internal/llm"
	"ash/internal/selection"
)

// The model may read the new ticket and the selected precedents, and nothing
// else: the restriction is enforced, not requested.
func TestTicketToolIsRestricted(t *testing.T) {
	var called []string
	tool := llm.Tool{Name: "tickets__get_ticket", Description: "Fetch a ticket.",
		Call: func(_ context.Context, in json.RawMessage) (string, error) {
			called = append(called, string(in))
			return "ticket body", nil
		}}
	sel := &selection.Selection{Selected: []selection.Candidate{{Ticket: "CS0036004"}}}
	g := guardTicketTool(tool, "ticket_id", allowedTickets("CS0099999", sel))

	for _, id := range []string{"CS0099999", "cs0036004", " CS0036004 "} {
		out, err := g.Call(context.Background(), json.RawMessage(`{"ticket_id":"`+id+`"}`))
		if err != nil || out != "ticket body" {
			t.Errorf("allowed ticket %q: %q, %v", id, out, err)
		}
	}
	for _, in := range []string{`{"ticket_id":"CS0011111"}`, `{"ticket":"CS0036004"}`, `{}`, `not json`} {
		if _, err := g.Call(context.Background(), json.RawMessage(in)); err == nil {
			t.Errorf("input %s was let through", in)
		}
	}
	if len(called) != 3 {
		t.Errorf("the underlying tool ran %d times, want 3", len(called))
	}
	if !strings.Contains(g.Description, "CS0099999, CS0036004") {
		t.Errorf("the description does not tell the model what it may read: %q", g.Description)
	}
}
