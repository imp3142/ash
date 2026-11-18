package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// Fallback is a client that, when its first model fails, asks the next.
//
// It moves on only while nothing has happened yet: once the model has
// called a tool, a tool may have changed something (recorded a fact, waited
// for an approval), and asking another model from the start would do it
// twice. A refusal is the model's answer and is never retried elsewhere,
// and neither is a cancelled run.
type Fallback struct {
	Clients []Client
	// Note, when set, is told each time a model is given up on.
	Note func(string)
}

// WithFallback returns c alone, or a Fallback over c and the others.
func WithFallback(c Client, others ...Client) Client {
	if len(others) == 0 {
		return c
	}
	return &Fallback{Clients: append([]Client{c}, others...)}
}

func (f *Fallback) Name() string  { return f.Clients[0].Name() }
func (f *Fallback) Model() string { return f.Clients[0].Model() }

func (f *Fallback) Chat(ctx context.Context, req Request) (*Response, error) {
	var called atomic.Bool
	tools := make([]Tool, len(req.Tools))
	for i, t := range req.Tools {
		inner := t.Call
		t.Call = func(ctx context.Context, in json.RawMessage) (string, error) {
			called.Store(true)
			return inner(ctx, in)
		}
		tools[i] = t
	}
	req.Tools = tools
	var errs []string
	for i, c := range f.Clients {
		resp, err := c.Chat(ctx, req)
		if err == nil {
			return resp, nil
		}
		var refusal *RefusalError
		last := i == len(f.Clients)-1
		if last || ctx.Err() != nil || errors.As(err, &refusal) || called.Load() {
			if len(errs) > 0 {
				return nil, fmt.Errorf("%w (after %s)", err, strings.Join(errs, "; "))
			}
			return nil, err
		}
		errs = append(errs, err.Error())
		if f.Note != nil {
			f.Note(fmt.Sprintf("%s failed (%v); trying %s", c.Name(), err, f.Clients[i+1].Name()))
		}
	}
	return nil, errors.New("no model to ask")
}

// Ping asks a model for a one-word answer, to show that its endpoint, key
// and model name work.
func Ping(ctx context.Context, c Client) (string, time.Duration, error) {
	start := time.Now()
	resp, err := c.Chat(ctx, Request{Prompt: "Reply with the single word OK.", MaxTokens: 2048, MaxSteps: 1})
	if err != nil {
		return "", time.Since(start), err
	}
	return strings.TrimSpace(resp.Text), time.Since(start), nil
}
