package main

import (
	"context"
	"strings"
	"testing"

	"ash/internal/brief"
	"ash/internal/cluster"
	"ash/internal/llm"
)

// scripted answers each Chat with the next reply and records the prompts.
type scripted struct {
	replies []string
	prompts []string
}

func (s *scripted) Name() string  { return "fake" }
func (s *scripted) Model() string { return "fake-1" }
func (s *scripted) Chat(_ context.Context, req llm.Request) (*llm.Response, error) {
	s.prompts = append(s.prompts, req.Prompt)
	text := s.replies[0]
	if len(s.replies) > 1 {
		s.replies = s.replies[1:]
	}
	return &llm.Response{Text: text, Steps: []llm.Step{{N: 1, Tool: "ash__describe_rule", Output: "ok"}},
		Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}}, nil
}

func names(t *testing.T) brief.Names {
	t.Helper()
	reg := cluster.NewRegistry()
	if err := reg.Add(&cluster.Cluster{Name: "cluster.real", Title: "Real",
		Members: []cluster.Member{{Classifier: "a.b", Modifier: "c"}}}); err != nil {
		t.Fatal(err)
	}
	return brief.Names{Clusters: reg}
}

func TestCheckedChatSendsDraftBack(t *testing.T) {
	c := &scripted{replies: []string{"It is cluster.imaginary.", "It is cluster.real."}}
	req := llm.Request{Prompt: "# brief\ncluster.real -- Real"}
	out, err := checkedChat(context.Background(), c, req, names(t), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.Revisions != 1 || len(out.Unresolved) != 0 || out.Text != "It is cluster.real." {
		t.Fatalf("revisions %d, unresolved %v, text %q", out.Revisions, out.Unresolved, out.Text)
	}
	if len(c.prompts) != 2 || !strings.Contains(c.prompts[1], "cluster.imaginary") ||
		!strings.Contains(c.prompts[1], "It is cluster.imaginary.") {
		t.Fatalf("the revision must carry the draft and the problem:\n%s", c.prompts[len(c.prompts)-1])
	}
	if len(out.Steps) != 2 || out.Steps[1].N != 2 || out.Usage.InputTokens != 20 {
		t.Errorf("revision not merged: steps %+v usage %+v", out.Steps, out.Usage)
	}
}

func TestCheckedChatGivesUp(t *testing.T) {
	c := &scripted{replies: []string{"cluster.imaginary"}}
	out, err := checkedChat(context.Background(), c, llm.Request{Prompt: "brief"}, names(t), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.Revisions != maxRevisions || len(out.Unresolved) != 1 || len(c.prompts) != maxRevisions+1 {
		t.Errorf("revisions %d, unresolved %v, calls %d", out.Revisions, out.Unresolved, len(c.prompts))
	}
}

func TestCheckedChatDisabled(t *testing.T) {
	c := &scripted{replies: []string{"cluster.imaginary"}}
	out, _ := checkedChat(context.Background(), c, llm.Request{Prompt: "brief"}, names(t), false, nil)
	if len(c.prompts) != 1 || out.Revisions != 0 || out.Unresolved != nil {
		t.Errorf("-no-check still checked: %d call(s), %+v", len(c.prompts), out)
	}
}
