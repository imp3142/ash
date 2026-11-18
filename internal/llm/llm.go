// Package llm talks to chat models behind one interface, so the rest of ASH
// does not care whether the answer came from Claude, from ChatGPT or from
// something running on the engineer's laptop.
//
// The interface is deliberately whole-conversation rather than
// message-by-message: a provider is handed a question, a set of tools and a
// step budget, and returns the final answer with a record of what it called
// along the way. Both wire protocols run their own loop internally, and
// neither loop leaks into the caller.
package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Tool is a function the model may call. Call is what actually runs; for ASH
// that is almost always an MCP tool on a configured server.
type Tool struct {
	Name        string
	Description string
	// Schema is the JSON Schema for the tool's input, as the provider wants
	// it: an object schema with properties and required.
	Schema json.RawMessage
	Call   func(ctx context.Context, input json.RawMessage) (string, error)
}

// Request is one question.
type Request struct {
	System string
	Prompt string
	Tools  []Tool
	// MaxSteps bounds the tool-calling loop. Zero means DefaultMaxSteps.
	MaxSteps int
	// MaxTokens caps the reply. Zero takes the provider's configured value.
	MaxTokens int
	// Trace receives a line per tool call as it happens, so a long run is not
	// a silent one. Nil discards them.
	Trace func(step Step)
	// Progress receives everything that happens while the model works, as
	// it happens: each turn it is asked, what it writes and summarises of
	// its reasoning between calls, and each tool call as it starts and as
	// it ends. Nil discards them.
	Progress func(Event)
}

// Event is one moment of a run, for showing its progress.
type Event struct {
	// Kind is "turn" (the model is being asked), "text" (what it wrote),
	// "thinking" (its reasoning summary), "call" (a tool call starting) or
	// "result" (a tool call done).
	Kind string `json:"kind"`
	// Turn counts the model's turns from 1.
	Turn int `json:"turn"`
	// Calls is how many tool calls have been made so far, and MaxSteps the
	// budget for them.
	Calls    int    `json:"calls"`
	MaxSteps int    `json:"max_steps"`
	Text     string `json:"text,omitempty"`
	Step     *Step  `json:"step,omitempty"`
}

func emit(req *Request, e Event) {
	if req.Progress != nil {
		req.Progress(e)
	}
}

// callTool runs one tool call, telling Progress when it starts and ends.
func callTool(ctx context.Context, req *Request, turn, n, limit int, name, input string) Step {
	emit(req, Event{Kind: "call", Turn: turn, Calls: n - 1, MaxSteps: limit, Step: &Step{N: n, Tool: name, Input: input}})
	step := runTool(ctx, req.Tools, n, name, input, req.Trace)
	emit(req, Event{Kind: "result", Turn: turn, Calls: n, MaxSteps: limit, Step: &step})
	return step
}

// Step is one tool call the model made.
type Step struct {
	N        int           `json:"n"`
	Tool     string        `json:"tool"`
	Input    string        `json:"input"`
	Output   string        `json:"output"`
	Error    string        `json:"error,omitempty"`
	Duration time.Duration `json:"duration"`
}

// Response is the final answer plus what it took to get there.
type Response struct {
	Text     string `json:"text"`
	Thinking string `json:"thinking,omitempty"`
	Steps    []Step `json:"steps,omitempty"`
	Usage    Usage  `json:"usage"`
	Model    string `json:"model"`
	Provider string `json:"provider"`
	// Stop is the provider's own stop reason, passed through unchanged. A
	// refusal is a real outcome and must not be presented as an answer.
	Stop string `json:"stop,omitempty"`
	// Truncated is set when the step budget ran out before the model was
	// finished, which means the text below is a partial thought.
	Truncated bool `json:"truncated,omitempty"`
	// BudgetUsed is set when the model used its whole tool budget and was
	// then asked to finish without tools: the reply is complete, but may say
	// that something was left unchecked.
	BudgetUsed bool `json:"budget_used,omitempty"`
}

// budgetSkipped answers a tool call that no longer fits the budget; every
// call must be answered before the model can be asked anything else.
const budgetSkipped = "Not run: the tool budget for this reply is used up."

// budgetNote asks the model to finish once the tool budget is used up.
const budgetNote = "The tool budget for this reply is used up, so no more tools can be called. " +
	"Write the final reply now from what you have. Where something could not be checked, say so " +
	"and say what the engineer should look at."

// Client is one configured model.
type Client interface {
	// Name is the config key: "claude", "chatgpt", ...
	Name() string
	// Model is the model identifier the request will carry.
	Model() string
	Chat(ctx context.Context, req Request) (*Response, error)
}

// DefaultMaxSteps bounds a tool loop that would otherwise not end.
const DefaultMaxSteps = 24

// DefaultMaxTokens is a reply ceiling large enough for a support answer and
// small enough to stay inside the SDKs' non-streaming HTTP timeouts.
const DefaultMaxTokens = 16000

// RefusalError reports that the model declined to answer. It is separated
// from a transport failure because the two need different handling: a refusal
// is the model's answer, not a fault to retry.
type RefusalError struct {
	Provider    string
	Category    string
	Explanation string
}

func (e *RefusalError) Error() string {
	s := e.Provider + " declined to answer"
	if e.Category != "" {
		s += " (" + e.Category + ")"
	}
	if e.Explanation != "" {
		s += ": " + e.Explanation
	}
	return s
}

// findTool looks a tool up by the name the model used.
func findTool(tools []Tool, name string) (*Tool, bool) {
	for i := range tools {
		if tools[i].Name == name {
			return &tools[i], true
		}
	}
	return nil, false
}

// runTool executes one call and turns any failure into text the model can
// read. A tool that errors should not end the conversation: the model can
// often recover by calling something else, and it cannot do that if the
// process exits instead.
func runTool(ctx context.Context, tools []Tool, n int, name, input string, trace func(Step)) Step {
	step := Step{N: n, Tool: name, Input: input}
	start := time.Now()
	t, ok := findTool(tools, name)
	switch {
	case !ok:
		step.Error = fmt.Sprintf("no such tool %q", name)
		step.Output = step.Error
	default:
		out, err := t.Call(ctx, json.RawMessage(input))
		if err != nil {
			step.Error = err.Error()
			step.Output = "tool failed: " + err.Error()
		} else {
			step.Output = out
		}
	}
	step.Duration = time.Since(start)
	if trace != nil {
		trace(step)
	}
	return step
}

// maxSteps and maxTokens apply the defaults in one place.
func maxSteps(n int) int {
	if n <= 0 {
		return DefaultMaxSteps
	}
	return n
}

func maxTokens(req, configured int) int64 {
	switch {
	case req > 0:
		return int64(req)
	case configured > 0:
		return int64(configured)
	default:
		return DefaultMaxTokens
	}
}

// truncate bounds a tool result. A tool that returns a megabyte of JSON
// would otherwise fill the context window on its first call, and the model
// cannot tell that it has been cut off unless it is told.
func truncate(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	return s[:limit] + fmt.Sprintf("\n\n[truncated: %d of %d bytes shown]", limit, len(s))
}

// ToolResultLimit bounds one tool result, in bytes.
const ToolResultLimit = 120 << 10

// New builds a client for a provider kind.
func New(kind, name, model, baseURL, apiKey string, opts Options) (Client, error) {
	switch kind {
	case "anthropic":
		return newAnthropic(name, model, baseURL, apiKey, opts)
	case "openai":
		return newOpenAI(name, model, baseURL, apiKey, opts)
	default:
		return nil, fmt.Errorf("unknown provider kind %q", kind)
	}
}

// Options carries the per-provider knobs that are not universal.
type Options struct {
	MaxTokens   int
	Effort      string
	Thinking    string
	Temperature *float64
	Headers     map[string]string
	Timeout     time.Duration
	// HTTPClient carries the proxy and TLS settings; nil uses the default.
	HTTPClient *http.Client
	// Retries is how often a failed request is retried: zero takes
	// DefaultRetries, negative none.
	Retries int
}

// DefaultRetries is how often a request that failed for a passing reason
// (network, 429, 5xx) is retried.
const DefaultRetries = 2

func (o Options) retries() int {
	switch {
	case o.Retries < 0:
		return 0
	case o.Retries == 0:
		return DefaultRetries
	}
	return o.Retries
}

// Transcript renders the tool calls for a log or a --verbose run.
func Transcript(steps []Step) string {
	var b strings.Builder
	for _, s := range steps {
		fmt.Fprintf(&b, "%2d. %s %s (%s)\n", s.N, s.Tool, oneLine(s.Input, 160), s.Duration.Round(time.Millisecond))
		if s.Error != "" {
			fmt.Fprintf(&b, "    error: %s\n", s.Error)
			continue
		}
		fmt.Fprintf(&b, "    -> %s\n", oneLine(s.Output, 200))
	}
	return b.String()
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = s[:n] + "..."
	}
	return s
}
