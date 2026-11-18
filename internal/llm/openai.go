package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// openAIClient speaks the Chat Completions API over plain HTTP.
//
// There is no Anthropic SDK involved here on purpose, and no OpenAI SDK
// either: the same request shape is served by OpenAI, Azure OpenAI,
// OpenRouter, Groq, Together, Fireworks, vLLM, llama.cpp and Ollama, so one
// implementation plus a base URL is what makes "and so on" true rather than a
// promise. The shape is small enough that a dependency would cost more than
// it saves.
type openAIClient struct {
	name    string
	model   string
	baseURL string
	apiKey  string
	opts    Options
	http    *http.Client
}

func newOpenAI(name, model, baseURL, apiKey string, opts Options) (Client, error) {
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	return &openAIClient{
		name:    name,
		model:   model,
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		opts:    opts,
		http:    httpClient(opts.HTTPClient, timeout),
	}, nil
}

func (c *openAIClient) Name() string  { return c.name }
func (c *openAIClient) Model() string { return c.model }

type oaiMessage struct {
	Role       string          `json:"role"`
	Content    any             `json:"content,omitempty"`
	ToolCalls  []oaiToolCall   `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Refusal    json.RawMessage `json:"refusal,omitempty"`
}

type oaiToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Index    int    `json:"index,omitempty"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type oaiRequest struct {
	Model       string       `json:"model"`
	Messages    []oaiMessage `json:"messages"`
	MaxTokens   int64        `json:"max_completion_tokens,omitempty"`
	Temperature *float64     `json:"temperature,omitempty"`
	Tools       []oaiTool    `json:"tools,omitempty"`
	ToolChoice  string       `json:"tool_choice,omitempty"`
}

type oaiTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters,omitempty"`
	} `json:"function"`
}

type oaiResponse struct {
	Choices []struct {
		FinishReason string     `json:"finish_reason"`
		Message      oaiMessage `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error"`
}

func (c *openAIClient) Chat(ctx context.Context, req Request) (*Response, error) {
	msgs := []oaiMessage{}
	if req.System != "" {
		// "developer" is the current name and "system" the old one; servers
		// that only know the old one are exactly the ones this client exists
		// to reach, so use the name every implementation still accepts.
		msgs = append(msgs, oaiMessage{Role: "system", Content: req.System})
	}
	msgs = append(msgs, oaiMessage{Role: "user", Content: req.Prompt})

	var tools []oaiTool
	for _, t := range req.Tools {
		var ot oaiTool
		ot.Type = "function"
		ot.Function.Name = t.Name
		ot.Function.Description = t.Description
		ot.Function.Parameters = t.Schema
		if len(ot.Function.Parameters) == 0 {
			ot.Function.Parameters = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		tools = append(tools, ot)
	}

	out := &Response{Provider: c.name, Model: c.model}
	limit := maxSteps(req.MaxSteps)
	var text strings.Builder
	final := false // the turn after the budget ran out, without tools

	for turn := 1; ; turn++ {
		emit(&req, Event{Kind: "turn", Turn: turn, Calls: len(out.Steps), MaxSteps: limit})
		body := oaiRequest{
			Model:       c.model,
			Messages:    msgs,
			MaxTokens:   maxTokens(req.MaxTokens, c.opts.MaxTokens),
			Temperature: c.opts.Temperature,
			Tools:       tools,
		}
		if final {
			body.ToolChoice = "none"
		}
		resp, err := c.post(ctx, body)
		if err != nil {
			return nil, err
		}
		out.Usage.InputTokens += resp.Usage.PromptTokens
		out.Usage.OutputTokens += resp.Usage.CompletionTokens
		out.Usage.CacheReadTokens += resp.Usage.PromptTokensDetails.CachedTokens
		if len(resp.Choices) == 0 {
			return nil, fmt.Errorf("%s: no choices in response", c.name)
		}
		choice := resp.Choices[0]
		out.Stop = choice.FinishReason

		if len(choice.Message.Refusal) > 0 && string(choice.Message.Refusal) != "null" {
			var why string
			_ = json.Unmarshal(choice.Message.Refusal, &why)
			return nil, &RefusalError{Provider: c.name, Explanation: why}
		}
		if s, ok := choice.Message.Content.(string); ok {
			text.WriteString(s)
			if strings.TrimSpace(s) != "" {
				emit(&req, Event{Kind: "text", Turn: turn, Calls: len(out.Steps), MaxSteps: limit, Text: s})
			}
		}
		msgs = append(msgs, choice.Message)

		if len(choice.Message.ToolCalls) == 0 {
			break
		}
		if final {
			// Asked to finish without tools, it still wanted one.
			out.Truncated = true
			break
		}
		for _, call := range choice.Message.ToolCalls {
			result := budgetSkipped
			if len(out.Steps) < limit {
				step := callTool(ctx, &req, turn, len(out.Steps)+1, limit,
					call.Function.Name, call.Function.Arguments)
				out.Steps = append(out.Steps, step)
				result = truncate(step.Output, ToolResultLimit)
			}
			// Every call is answered, run or not, or the next request is
			// invalid.
			msgs = append(msgs, oaiMessage{Role: "tool", ToolCallID: call.ID, Content: result})
		}
		// The budget is used up: one last turn, tools disabled, to write the
		// reply from what it has rather than stopping it mid-thought.
		if len(out.Steps) >= limit {
			msgs = append(msgs, oaiMessage{Role: "user", Content: budgetNote})
			final, out.BudgetUsed = true, true
		}
	}

	out.Text = strings.TrimSpace(text.String())
	return out, nil
}

func httpClient(base *http.Client, timeout time.Duration) *http.Client {
	if base == nil {
		return &http.Client{Timeout: timeout}
	}
	c := *base
	c.Timeout = timeout
	return &c
}

// retryable is a failure worth trying again: the connection, rate limiting
// or the server, not the request.
type retryable struct{ error }

func (r retryable) Unwrap() error { return r.error }

// post sends one turn, retrying a passing failure with backoff.
func (c *openAIClient) post(ctx context.Context, body oaiRequest) (*oaiResponse, error) {
	backoff := time.Second
	for attempt := 0; ; attempt++ {
		out, err := c.postOnce(ctx, body)
		var r retryable
		if err == nil || !errors.As(err, &r) || attempt >= c.opts.retries() || ctx.Err() != nil {
			if errors.As(err, &r) {
				err = r.error
			}
			return out, err
		}
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		backoff *= 2
	}
}

func (c *openAIClient) postOnce(ctx context.Context, body oaiRequest) (*oaiResponse, error) {
	buf, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	for k, v := range c.opts.Headers {
		httpReq.Header.Set(k, v)
	}

	httpResp, err := c.http.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%s: %w", c.name, err)
		}
		return nil, retryable{fmt.Errorf("%s: %w", c.name, err)}
	}
	if httpResp.StatusCode == http.StatusTooManyRequests || httpResp.StatusCode >= 500 {
		raw, _ := io.ReadAll(io.LimitReader(httpResp.Body, 4096))
		httpResp.Body.Close()
		return nil, retryable{fmt.Errorf("%s: HTTP %d: %s", c.name, httpResp.StatusCode, oneLine(string(raw), 300))}
	}
	defer httpResp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(httpResp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", c.name, err)
	}
	var out oaiResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		// A gateway that answers with HTML or a plain string is common
		// enough that the status line alone would not explain it.
		return nil, fmt.Errorf("%s: HTTP %d: %s", c.name, httpResp.StatusCode, oneLine(string(raw), 300))
	}
	if out.Error != nil {
		return nil, fmt.Errorf("%s: HTTP %d: %s", c.name, httpResp.StatusCode, out.Error.Message)
	}
	if httpResp.StatusCode >= 400 {
		return nil, fmt.Errorf("%s: HTTP %d: %s", c.name, httpResp.StatusCode, oneLine(string(raw), 300))
	}
	return &out, nil
}
