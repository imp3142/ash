package relevance_test

import (
	"testing"

	"ash/internal/relevance"
)

func index() *relevance.Index {
	docs := []relevance.Doc{
		{Name: "cluster.database_swapping", Head: "Database is swapping memory", Body: "Swap is occupied and still filling."},
		{Name: "cluster.numa_imbalance", Head: "NUMA imbalance memory", Body: "The shape behind the old swap insanity behaviour."},
		{Name: "cluster.slow_device", Head: "Slow storage device io", Body: "The device answers slowly whatever the load."},
		{Name: "cluster.row_lock_contention", Head: "Row lock contention locking", Body: "Threads are queued behind each other."},
	}
	// Enough unrelated rules that a word's rarity means something.
	for _, n := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		docs = append(docs, relevance.Doc{Name: "cluster.filler_" + n, Head: "Filler " + n, Body: "Nothing the customer wrote."})
	}
	return relevance.NewIndex(docs)
}

// The customer's subject comes out on top, in whatever form the word took,
// and a rule that names it outranks one that only mentions it.
func TestRankFollowsTheCustomersWords(t *testing.T) {
	hits := index().Rank("Two of our nodes are swapping a bit. Swappiness is set to 1. Is this normal?")
	if len(hits) < 2 {
		t.Fatalf("hits = %v, want the two rules about swap", hits)
	}
	if hits[0].Name != "cluster.database_swapping" || hits[1].Name != "cluster.numa_imbalance" {
		t.Errorf("order = %s, %s", hits[0].Name, hits[1].Name)
	}
	if hits[0].Score != 1 || len(hits[0].Terms) == 0 {
		t.Errorf("best hit = %+v, want score 1 and the matched words", hits[0])
	}
	for _, h := range hits {
		if h.Name == "cluster.slow_device" || h.Name == "cluster.row_lock_contention" {
			t.Errorf("%s matched text that is not about it (%v)", h.Name, h.Terms)
		}
	}
}

// Text that shares nothing telling with any rule matches none of them: what
// a ticket system writes around the customer's words is not a subject.
func TestRankIgnoresBoilerplate(t *testing.T) {
	if hits := index().Rank("Additional comments, about an hour ago. Attachment uploaded. Thanks!"); len(hits) != 0 {
		t.Errorf("hits = %v, want none", hits)
	}
	if hits := index().Rank(""); len(hits) != 0 {
		t.Errorf("hits = %v for no text", hits)
	}
}

// A long text that touches many rules a little is about none of them.
func TestRankGivesUpOnDiffuseText(t *testing.T) {
	var docs []relevance.Doc
	text := ""
	for _, w := range []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf", "hotel",
		"india", "juliet", "kilo", "lima", "mike", "november", "oscar", "papa"} {
		docs = append(docs, relevance.Doc{Name: "cluster." + w, Head: w})
		text += w + " "
	}
	if hits := relevance.NewIndex(docs).Rank(text); len(hits) != 0 {
		t.Errorf("%d hits for a text with no subject", len(hits))
	}
}
