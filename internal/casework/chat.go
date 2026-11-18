package casework

import (
	"context"
	"fmt"
	"strings"

	"ash/internal/llm"
)

// chatHistory is how many earlier messages the assistant is shown.
const chatHistory = 24

// Chat answers the engineer. The message is stored at once and the answer
// arrives as a chat event; the call returns when the answer is stored.
func (e *Engine) Chat(ctx context.Context, id int64, text string) (*ChatMessage, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, fmt.Errorf("an empty message")
	}
	msg := &ChatMessage{Case: id, Who: "engineer", Text: text}
	if err := e.Store.AddChat(msg); err != nil {
		return nil, err
	}
	e.Bus.Publish(Event{Case: id, Type: "chat", Data: msg})

	r, err := e.ensure(id)
	if err != nil {
		return nil, err
	}
	if err := r.waitReady(); err != nil {
		return nil, fmt.Errorf("the case could not be analysed: %w", err)
	}
	// One conversation turn at a time per case: the assistant reads what it
	// said last.
	r.chatMu.Lock()
	defer r.chatMu.Unlock()

	client, err := r.client("chat")
	if err != nil {
		return nil, err
	}
	history, _ := e.Store.Chat(id)
	var b strings.Builder
	b.WriteString(r.prep.Brief)
	b.WriteString("\n\n---\n\n")
	b.WriteString(r.state())
	if c, err := e.Store.Case(id); err == nil {
		fmt.Fprintf(&b, "\nCase status: %s.\n", c.Status)
		if c.Draft != "" {
			b.WriteString("\n---\n\n# The current draft reply\n\n" + c.Draft + "\n")
		}
	}
	b.WriteString("\n---\n\n# Conversation with the engineer\n\n")
	start := 0
	if len(history) > chatHistory {
		start = len(history) - chatHistory
	}
	for _, m := range history[start:] {
		who := "Engineer"
		if m.Who != "engineer" {
			who = "ASH"
		}
		fmt.Fprintf(&b, "**%s:** %s\n\n", who, m.Text)
	}
	b.WriteString("Answer the engineer's last message.\n")

	// The answer outlives the request that asked for it: a page closed
	// mid-answer still finds it in the chat when it comes back.
	runCtx := r.ctx
	resp, err := client.Chat(runCtx, llm.Request{
		System:   r.system(chatPrompt),
		Prompt:   b.String(),
		Tools:    r.tools("assistant", 0, r.chatTools()),
		MaxSteps: 16,
		Progress: r.progress("assistant", 0),
	})
	if err != nil {
		return nil, err
	}
	answer := &ChatMessage{Case: id, Who: "ash", Text: strings.TrimSpace(resp.Text)}
	if answer.Text == "" {
		answer.Text = "(no answer)"
	}
	if err := e.Store.AddChat(answer); err != nil {
		return nil, err
	}
	e.Bus.Publish(Event{Case: id, Type: "chat", Data: answer})
	return answer, nil
}
