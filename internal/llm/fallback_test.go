package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

type stub struct {
	name  string
	err   error
	tool  bool
	calls int
}

func (s *stub) Name() string  { return s.name }
func (s *stub) Model() string { return s.name }
func (s *stub) Chat(ctx context.Context, req Request) (*Response, error) {
	s.calls++
	if s.tool {
		req.Tools[0].Call(ctx, nil)
	}
	if s.err != nil {
		return nil, s.err
	}
	return &Response{Text: s.name}, nil
}

func TestFallback(t *testing.T) {
	a, b := &stub{name: "a", err: errors.New("down")}, &stub{name: "b"}
	resp, err := WithFallback(a, b).Chat(context.Background(), Request{})
	if err != nil || resp.Text != "b" {
		t.Fatalf("%v %v", resp, err)
	}
	// Once a tool ran, no second model is asked.
	a, b = &stub{name: "a", err: errors.New("down"), tool: true}, &stub{name: "b"}
	tool := Tool{Name: "x", Call: func(context.Context, json.RawMessage) (string, error) { return "", nil }}
	if _, err := WithFallback(a, b).Chat(context.Background(), Request{Tools: []Tool{tool}}); err == nil || b.calls != 0 {
		t.Fatalf("fell back after a tool call: %v, b asked %d times", err, b.calls)
	}
	// A refusal is final.
	a, b = &stub{name: "a", err: &RefusalError{Provider: "a"}}, &stub{name: "b"}
	if _, err := WithFallback(a, b).Chat(context.Background(), Request{}); err == nil || b.calls != 0 {
		t.Fatal("a refusal was retried elsewhere")
	}
}

func TestOpenAIRetries(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"OK"}}]}`))
	}))
	defer srv.Close()
	c, _ := New("openai", "t", "m", srv.URL, "", Options{})
	text, _, err := Ping(context.Background(), c)
	if err != nil || text != "OK" || hits.Load() != 2 {
		t.Fatalf("%q %v hits=%d", text, err, hits.Load())
	}
	c, _ = New("openai", "t", "m", srv.URL, "", Options{Retries: -1})
	hits.Store(0)
	if _, _, err := Ping(context.Background(), c); err == nil {
		t.Fatal("retried with retries off")
	}
}
