package llm_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ash/internal/llm"
)

// A fake Chat Completions server is enough to exercise the whole loop: the
// tool round-trip, the step budget, refusals and error reporting all live in
// our code, not in the provider's.
type fake struct {
	t     *testing.T
	turns []string // canned response bodies, one per request
	seen  []map[string]any
}

func (f *fake) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Errorf("request is not JSON: %v", err)
		}
		f.seen = append(f.seen, body)
		n := len(f.seen) - 1
		if n >= len(f.turns) {
			f.t.Errorf("unexpected request %d", n+1)
			http.Error(w, "{}", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, f.turns[n])
	}
}

func newFake(t *testing.T, turns ...string) (llm.Client, *fake) {
	f := &fake{t: t, turns: turns}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	c, err := llm.New("openai", "test", "test-model", srv.URL, "key", llm.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return c, f
}

const plainReply = `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"the answer"}}],
	"usage":{"prompt_tokens":10,"completion_tokens":3}}`

func TestPlainAnswer(t *testing.T) {
	c, f := newFake(t, plainReply)
	resp, err := c.Chat(context.Background(), llm.Request{System: "be terse", Prompt: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != "the answer" {
		t.Errorf("text = %q", resp.Text)
	}
	if resp.Usage.InputTokens != 10 || resp.Usage.OutputTokens != 3 {
		t.Errorf("usage = %+v", resp.Usage)
	}
	msgs := f.seen[0]["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("want a system and a user message, got %d", len(msgs))
	}
	if got := msgs[0].(map[string]any)["content"]; got != "be terse" {
		t.Errorf("system = %v", got)
	}
}

func TestToolRoundTrip(t *testing.T) {
	const wantsTool = `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,
		"tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"id\":\"T-1\"}"}}]}}],
		"usage":{"prompt_tokens":5,"completion_tokens":5}}`
	c, f := newFake(t, wantsTool, plainReply)

	var gotInput string
	resp, err := c.Chat(context.Background(), llm.Request{
		Prompt: "look it up",
		Tools: []llm.Tool{{
			Name:        "lookup",
			Description: "look up a ticket",
			Schema:      json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`),
			Call: func(_ context.Context, in json.RawMessage) (string, error) {
				gotInput = string(in)
				return "ticket T-1: the disk is full", nil
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotInput != `{"id":"T-1"}` {
		t.Errorf("tool input = %q", gotInput)
	}
	if len(resp.Steps) != 1 || resp.Steps[0].Tool != "lookup" {
		t.Fatalf("steps = %+v", resp.Steps)
	}
	if !strings.Contains(resp.Steps[0].Output, "disk is full") {
		t.Errorf("output = %q", resp.Steps[0].Output)
	}
	// The second request must carry the assistant turn and the tool result,
	// or the model has no idea what came back.
	msgs := f.seen[1]["messages"].([]any)
	last := msgs[len(msgs)-1].(map[string]any)
	if last["role"] != "tool" || last["tool_call_id"] != "call_1" {
		t.Errorf("last message = %v", last)
	}
	if resp.Text != "the answer" {
		t.Errorf("text = %q", resp.Text)
	}
}

func TestToolFailureIsReportedToTheModelNotFatal(t *testing.T) {
	const wantsTool = `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,
		"tool_calls":[{"id":"c","type":"function","function":{"name":"broken","arguments":"{}"}}]}}]}`
	c, f := newFake(t, wantsTool, plainReply)
	resp, err := c.Chat(context.Background(), llm.Request{
		Prompt: "try it",
		Tools: []llm.Tool{{Name: "broken", Call: func(context.Context, json.RawMessage) (string, error) {
			return "", fmt.Errorf("server said no")
		}}},
	})
	if err != nil {
		t.Fatalf("a failing tool must not end the conversation: %v", err)
	}
	if resp.Steps[0].Error != "server said no" {
		t.Errorf("step error = %q", resp.Steps[0].Error)
	}
	msgs := f.seen[1]["messages"].([]any)
	last := msgs[len(msgs)-1].(map[string]any)["content"].(string)
	if !strings.Contains(last, "server said no") {
		t.Errorf("the model should be told why the tool failed, got %q", last)
	}
}

func TestUnknownToolDoesNotPanic(t *testing.T) {
	const wantsTool = `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,
		"tool_calls":[{"id":"c","type":"function","function":{"name":"ghost","arguments":"{}"}}]}}]}`
	c, _ := newFake(t, wantsTool, plainReply)
	resp, err := c.Chat(context.Background(), llm.Request{Prompt: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resp.Steps[0].Output, "no such tool") {
		t.Errorf("output = %q", resp.Steps[0].Output)
	}
}

func TestStepBudgetStopsTheLoop(t *testing.T) {
	// A model that only ever asks for tools would otherwise run forever.
	loop := `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,
		"tool_calls":[{"id":"c","type":"function","function":{"name":"spin","arguments":"{}"}}]}}]}`
	c, _ := newFake(t, loop, loop, loop, loop)
	resp, err := c.Chat(context.Background(), llm.Request{
		Prompt:   "spin",
		MaxSteps: 2,
		Tools: []llm.Tool{{Name: "spin", Call: func(context.Context, json.RawMessage) (string, error) {
			return "again", nil
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Steps) != 2 {
		t.Errorf("steps = %d, want the budget of 2", len(resp.Steps))
	}
	if !resp.Truncated {
		t.Error("running out of steps must be reported, not passed off as a finished answer")
	}
}

func TestRefusalIsNotAnAnswer(t *testing.T) {
	const refused = `{"choices":[{"finish_reason":"content_filter",
		"message":{"role":"assistant","content":null,"refusal":"I can't help with that"}}]}`
	c, _ := newFake(t, refused)
	_, err := c.Chat(context.Background(), llm.Request{Prompt: "x"})
	var r *llm.RefusalError
	if !errorsAs(err, &r) {
		t.Fatalf("want a RefusalError, got %v", err)
	}
	if !strings.Contains(r.Error(), "I can't help with that") {
		t.Errorf("error = %v", r)
	}
}

func TestHTTPErrorCarriesTheServersMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"rate limit reached","type":"rate_limit_error"}}`)
	}))
	defer srv.Close()
	c, _ := llm.New("openai", "p", "m", srv.URL, "k", llm.Options{})
	_, err := c.Chat(context.Background(), llm.Request{Prompt: "x"})
	if err == nil || !strings.Contains(err.Error(), "rate limit reached") {
		t.Errorf("err = %v; want the server's own message", err)
	}
}

func TestNonJSONGatewayReplyIsLegible(t *testing.T) {
	// A proxy in front of the model answering with HTML is common enough
	// that "invalid character '<'" would send someone down the wrong path.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprint(w, "<html><body>502 Bad Gateway</body></html>")
	}))
	defer srv.Close()
	c, _ := llm.New("openai", "p", "m", srv.URL, "k", llm.Options{})
	_, err := c.Chat(context.Background(), llm.Request{Prompt: "x"})
	if err == nil || !strings.Contains(err.Error(), "502") {
		t.Errorf("err = %v", err)
	}
}

func TestUnknownKind(t *testing.T) {
	if _, err := llm.New("telepathy", "p", "m", "", "", llm.Options{}); err == nil {
		t.Error("want an error for an unknown provider kind")
	}
}

// errorsAs keeps the test readable without importing errors for one call.
func errorsAs(err error, target **llm.RefusalError) bool {
	for err != nil {
		if r, ok := err.(*llm.RefusalError); ok {
			*target = r
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// Progress tells the story of a run as it happens: the turn, what the model
// says between calls, each call as it starts and ends, the final turn.
func TestProgressFollowsTheRun(t *testing.T) {
	const narrates = `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"Let me check the lag series.",
		"tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"id\":\"T-1\"}"}}]}}],
		"usage":{"prompt_tokens":5,"completion_tokens":5}}`
	c, _ := newFake(t, narrates, plainReply)
	var kinds []string
	var callInput string
	_, err := c.Chat(context.Background(), llm.Request{
		Prompt: "look it up", MaxSteps: 4,
		Tools: []llm.Tool{{Name: "lookup", Schema: json.RawMessage(`{"type":"object"}`),
			Call: func(context.Context, json.RawMessage) (string, error) { return "found", nil }}},
		Progress: func(e llm.Event) {
			kinds = append(kinds, e.Kind)
			if e.Kind == "call" {
				callInput = e.Step.Input
				if e.Calls != 0 || e.MaxSteps != 4 || e.Turn != 1 {
					t.Errorf("call event %+v", e)
				}
			}
			if e.Kind == "result" && (e.Step.Output != "found" || e.Calls != 1) {
				t.Errorf("result event %+v", e)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "turn text call result turn text"
	if got := strings.Join(kinds, " "); got != want {
		t.Errorf("events %q, want %q", got, want)
	}
	if callInput != `{"id":"T-1"}` {
		t.Errorf("call input %q", callInput)
	}
}

// When the budget runs out the model is not cut off: every pending call is
// answered, and it gets one more turn, tools disabled, to write the reply.
func TestBudgetEndsWithAFinalAnswer(t *testing.T) {
	const twoCalls = `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,
		"tool_calls":[{"id":"a","type":"function","function":{"name":"look","arguments":"{}"}},
		              {"id":"b","type":"function","function":{"name":"look","arguments":"{}"}}]}}]}`
	c, f := newFake(t, twoCalls, plainReply)
	resp, err := c.Chat(context.Background(), llm.Request{
		Prompt: "look", MaxSteps: 1,
		Tools: []llm.Tool{{Name: "look", Call: func(context.Context, json.RawMessage) (string, error) { return "seen", nil }}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Truncated || !resp.BudgetUsed || resp.Text != "the answer" || len(resp.Steps) != 1 {
		t.Fatalf("truncated %v, budget used %v, text %q, steps %d", resp.Truncated, resp.BudgetUsed, resp.Text, len(resp.Steps))
	}
	final := f.seen[1]
	if final["tool_choice"] != "none" {
		t.Errorf("the last turn must disable tools: tool_choice = %v", final["tool_choice"])
	}
	msgs := final["messages"].([]any)
	var answered int
	for _, m := range msgs {
		mm := m.(map[string]any)
		if mm["role"] == "tool" {
			answered++
		}
	}
	last := msgs[len(msgs)-1].(map[string]any)
	if answered != 2 || last["role"] != "user" || !strings.Contains(fmt.Sprint(last["content"]), "budget") {
		t.Errorf("%d tool results, last message %v", answered, last)
	}
}
