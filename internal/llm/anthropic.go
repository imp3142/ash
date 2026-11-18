package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

// anthropicClient talks to the Claude API through the official SDK.
//
// The tool loop below is written out rather than delegated to the SDK's
// BetaToolRunner. The runner is the recommended path and is less code, but it
// lives on the beta endpoint and returns the conversation rather than the
// per-call record ASH wants to print; running the loop here keeps the request
// on the stable Messages API and makes every tool call a Step the engineer
// can read afterwards.
type anthropicClient struct {
	name  string
	model string
	opts  Options
	api   anthropic.Client
}

func newAnthropic(name, model, baseURL, apiKey string, opts Options) (Client, error) {
	var ropts []option.RequestOption
	if apiKey != "" {
		ropts = append(ropts, option.WithAPIKey(apiKey))
	}
	if baseURL != "" {
		ropts = append(ropts, option.WithBaseURL(baseURL))
	}
	for k, v := range opts.Headers {
		ropts = append(ropts, option.WithHeader(k, v))
	}
	if opts.Timeout > 0 {
		ropts = append(ropts, option.WithRequestTimeout(opts.Timeout))
	}
	if opts.HTTPClient != nil {
		ropts = append(ropts, option.WithHTTPClient(opts.HTTPClient))
	}
	ropts = append(ropts, option.WithMaxRetries(opts.retries()))
	return &anthropicClient{name: name, model: model, opts: opts, api: anthropic.NewClient(ropts...)}, nil
}

func (c *anthropicClient) Name() string  { return c.name }
func (c *anthropicClient) Model() string { return c.model }

func (c *anthropicClient) Chat(ctx context.Context, req Request) (*Response, error) {
	params := anthropic.MessageNewParams{
		Model:     anthropic.Model(c.model),
		MaxTokens: maxTokens(req.MaxTokens, c.opts.MaxTokens),
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(req.Prompt)),
		},
	}
	if req.System != "" {
		// The instructions do not change between runs while the brief does,
		// so caching the system block is free and the whole of it is a cache
		// prefix the next question can reuse.
		params.System = []anthropic.TextBlockParam{{
			Text:         req.System,
			CacheControl: anthropic.NewCacheControlEphemeralParam(),
		}}
	}
	if c.opts.Effort != "" {
		params.OutputConfig = anthropic.OutputConfigParam{
			Effort: anthropic.OutputConfigEffort(c.opts.Effort),
		}
	}
	switch c.opts.Thinking {
	case "off":
		params.Thinking = anthropic.ThinkingConfigParamUnion{
			OfDisabled: &anthropic.ThinkingConfigDisabledParam{},
		}
	case "summarized":
		adaptive := anthropic.ThinkingConfigAdaptiveParam{
			Display: anthropic.ThinkingConfigAdaptiveDisplaySummarized,
		}
		params.Thinking = anthropic.ThinkingConfigParamUnion{OfAdaptive: &adaptive}
	default:
		adaptive := anthropic.ThinkingConfigAdaptiveParam{}
		params.Thinking = anthropic.ThinkingConfigParamUnion{OfAdaptive: &adaptive}
	}
	for _, t := range req.Tools {
		tool, err := anthropicTool(t)
		if err != nil {
			return nil, err
		}
		params.Tools = append(params.Tools, tool)
	}

	out := &Response{Provider: c.name, Model: c.model}
	limit := maxSteps(req.MaxSteps)
	var text, thinking strings.Builder
	final := false // the turn after the budget ran out, without tools

	for turn := 0; ; turn++ {
		emit(&req, Event{Kind: "turn", Turn: turn + 1, Calls: len(out.Steps), MaxSteps: limit})
		resp, err := c.api.Messages.New(ctx, params)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.name, err)
		}
		out.Usage.InputTokens += int(resp.Usage.InputTokens)
		out.Usage.OutputTokens += int(resp.Usage.OutputTokens)
		out.Usage.CacheReadTokens += int(resp.Usage.CacheReadInputTokens)
		out.Usage.CacheWriteTokens += int(resp.Usage.CacheCreationInputTokens)
		out.Stop = string(resp.StopReason)

		if resp.StopReason == anthropic.StopReasonRefusal {
			return nil, &RefusalError{
				Provider:    c.name,
				Category:    string(resp.StopDetails.Category),
				Explanation: resp.StopDetails.Explanation,
			}
		}

		params.Messages = append(params.Messages, resp.ToParam())

		var results []anthropic.ContentBlockParamUnion
		for _, block := range resp.Content {
			switch v := block.AsAny().(type) {
			case anthropic.TextBlock:
				text.WriteString(v.Text)
				if strings.TrimSpace(v.Text) != "" {
					emit(&req, Event{Kind: "text", Turn: turn + 1, Calls: len(out.Steps), MaxSteps: limit, Text: v.Text})
				}
			case anthropic.ThinkingBlock:
				thinking.WriteString(v.Thinking)
				if strings.TrimSpace(v.Thinking) != "" {
					emit(&req, Event{Kind: "thinking", Turn: turn + 1, Calls: len(out.Steps), MaxSteps: limit, Text: v.Thinking})
				}
			case anthropic.ToolUseBlock:
				if len(out.Steps) >= limit || final {
					results = append(results, anthropic.NewToolResultBlock(block.ID, budgetSkipped, true))
					continue
				}
				step := callTool(ctx, &req, turn+1, len(out.Steps)+1, limit, v.Name, v.JSON.Input.Raw())
				out.Steps = append(out.Steps, step)
				results = append(results, anthropic.NewToolResultBlock(
					block.ID, truncate(step.Output, ToolResultLimit), step.Error != ""))
			}
		}

		if resp.StopReason != anthropic.StopReasonToolUse {
			break
		}
		if final {
			// Asked to finish without tools, it still wanted one.
			out.Truncated = true
			break
		}
		// The budget is used up: answer every call, then give the model one
		// last turn, tools disabled, to write the reply from what it has
		// rather than stopping it mid-thought.
		if len(out.Steps) >= limit {
			results = append(results, anthropic.NewTextBlock(budgetNote))
			params.ToolChoice = anthropic.ToolChoiceUnionParam{OfNone: &anthropic.ToolChoiceNoneParam{}}
			final, out.BudgetUsed = true, true
		}
		// All results go back in one user turn: splitting them teaches the
		// model to stop making parallel calls.
		params.Messages = append(params.Messages, anthropic.NewUserMessage(results...))
	}

	out.Text = strings.TrimSpace(text.String())
	out.Thinking = strings.TrimSpace(thinking.String())
	return out, nil
}

// Usage is the token accounting, summed across every turn of the loop.
type Usage struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
}

func anthropicTool(t Tool) (anthropic.ToolUnionParam, error) {
	var schema struct {
		Properties map[string]any `json:"properties"`
		Required   []string       `json:"required"`
	}
	if len(t.Schema) > 0 {
		if err := json.Unmarshal(t.Schema, &schema); err != nil {
			return anthropic.ToolUnionParam{}, fmt.Errorf("tool %s: bad input schema: %w", t.Name, err)
		}
	}
	if schema.Properties == nil {
		schema.Properties = map[string]any{}
	}
	param := anthropic.ToolParam{
		Name:        t.Name,
		Description: anthropic.String(t.Description),
		InputSchema: anthropic.ToolInputSchemaParam{
			Properties: schema.Properties,
			Required:   schema.Required,
		},
	}
	return anthropic.ToolUnionParam{OfTool: &param}, nil
}
