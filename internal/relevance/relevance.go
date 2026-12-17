// Package relevance says which of ASH's rules bear on what the customer
// wrote. A ticket asks about something -- swap, replication lag, one slow
// query -- and the shapes ASH matched are ranked by how strongly they hold,
// which is a different order: the strongest shape on a server is often not
// the one that was asked about. An answer starts from the question, so the
// rules whose own description shares the customer's vocabulary are put first.
//
// Nothing here is a hand-written list of topics. A rule is described by its
// name, title, documentation and tags; a word counts for as much as it is
// rare among those descriptions (inverse document frequency) and for more
// each time the customer repeats it. Ticket boilerplate matches nothing
// because no rule talks about it, and words every rule uses weigh nothing.
package relevance

import (
	"math"
	"sort"
	"strings"
	"unicode"
)

// Doc is one rule as text.
type Doc struct {
	Name string
	// Head is the name, title and tags: a word here says what the rule is
	// about, and counts double.
	Head string
	// Body is the documentation: a word here says what the rule mentions.
	Body string
}

// Hit is a rule the text bears on.
type Hit struct {
	Name string `json:"name"`
	// Score is relative to the best hit: 1 is the rule the text is most
	// about.
	Score float64 `json:"score"`
	// Terms are the customer's words that matched, most telling first.
	Terms []string `json:"terms,omitempty"`
}

// Index is a set of rules prepared for ranking.
type Index struct {
	docs []indexed
	idf  map[string]float64
}

type indexed struct {
	name       string
	head, body map[string]bool
}

const (
	// common is the share of rules a word may appear in before it says
	// nothing about any of them.
	common = 0.2
	// floor is how a hit must compare with the best one to be kept.
	floor = 0.45
	// maxRepeat is where repeating a word stops adding weight. Up to it a
	// word counts once per use: the subject of a ticket is the word the
	// customer keeps coming back to, and a long ticket that mentions fifty
	// things once each has no word that stands out.
	maxRepeat = 8
	// diffuse is how many rules may clear the floor before the text is
	// taken to be about none of them in particular.
	diffuse = 12
)

// NewIndex prepares rules for ranking.
func NewIndex(docs []Doc) *Index {
	ix := &Index{idf: map[string]float64{}}
	df := map[string]int{}
	for _, d := range docs {
		in := indexed{name: d.Name, head: set(d.Name + " " + d.Head), body: set(d.Body)}
		seen := map[string]bool{}
		for t := range in.head {
			seen[t] = true
		}
		for t := range in.body {
			seen[t] = true
		}
		for t := range seen {
			df[t]++
		}
		ix.docs = append(ix.docs, in)
	}
	n := float64(len(docs))
	for t, c := range df {
		if n >= 10 && float64(c)/n > common {
			continue
		}
		ix.idf[t] = math.Log(1 + n/float64(c))
	}
	return ix
}

// Rank returns the rules the text bears on, best first. No hit means the
// text shares no telling word with any rule, or shares a little with so many
// that none stands out: the question is then outside what the rules
// describe, which is worth knowing too.
func (ix *Index) Rank(text string) []Hit {
	tf := map[string]int{}
	shown := map[string]string{}
	for _, w := range words(text) {
		s := stem(w)
		if s == "" {
			continue
		}
		tf[s]++
		if cur, ok := shown[s]; !ok || len(w) < len(cur) {
			shown[s] = w
		}
	}
	type scored struct {
		Hit
		raw float64
	}
	var out []scored
	best := 0.0
	for _, d := range ix.docs {
		var raw float64
		type term struct {
			w string
			v float64
		}
		var terms []term
		for s, n := range tf {
			idf, ok := ix.idf[s]
			if !ok {
				continue
			}
			var v float64
			switch {
			case d.head[s]:
				v = 2 * idf
			case d.body[s]:
				v = idf
			default:
				continue
			}
			v *= math.Min(float64(n), maxRepeat)
			raw += v
			terms = append(terms, term{shown[s], v})
		}
		if raw == 0 {
			continue
		}
		sort.Slice(terms, func(i, j int) bool {
			if terms[i].v != terms[j].v {
				return terms[i].v > terms[j].v
			}
			return terms[i].w < terms[j].w
		})
		h := scored{raw: raw}
		h.Name = d.name
		for i, t := range terms {
			if i == 4 {
				break
			}
			h.Terms = append(h.Terms, t.w)
		}
		out = append(out, h)
		best = math.Max(best, raw)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].raw != out[j].raw {
			return out[i].raw > out[j].raw
		}
		return out[i].Name < out[j].Name
	})
	var hits []Hit
	for _, h := range out {
		h.Score = h.raw / best
		if h.Score < floor {
			break
		}
		hits = append(hits, h.Hit)
	}
	// When that many rules sit near the best one, none stands out: the text
	// is long and about something the rules do not describe, and a ranking
	// of it would be noise presented as the customer's subject.
	if len(hits) > diffuse {
		return nil
	}
	return hits
}

func set(text string) map[string]bool {
	out := map[string]bool{}
	for _, w := range words(text) {
		if s := stem(w); s != "" {
			out[s] = true
		}
	}
	return out
}

// words splits text into lower-case words; rule names split on their dots
// and underscores with everything else.
func words(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r)
	})
}

// stop are words that carry no topic. Short on purpose: the frequency cut in
// NewIndex removes the words rules share, and a word no rule uses matches
// nothing anyway.
var stop = map[string]bool{
	"about": true, "above": true, "after": true, "also": true, "been": true, "before": true,
	"being": true, "below": true, "between": true, "both": true, "does": true, "each": true,
	"from": true, "have": true, "here": true, "into": true, "just": true, "less": true,
	"more": true, "most": true, "much": true, "must": true, "only": true, "other": true,
	"over": true, "same": true, "some": true, "such": true, "than": true, "that": true,
	"their": true, "them": true, "then": true, "there": true, "these": true, "they": true,
	"this": true, "those": true, "under": true, "very": true, "what": true, "when": true,
	"where": true, "which": true, "while": true, "will": true, "with": true, "without": true,
	"would": true, "your": true, "were": true, "seem": true, "seems": true,
	"actually": true, "added": true, "already": true, "always": true, "because": true,
	"during": true, "earlier": true, "every": true, "last": true, "later": true, "none": true,
	"normal": true, "since": true, "still": true, "used": true, "uses": true, "using": true,
	"until": true, "work": true, "works": true,
	// What a ticket system writes around the customer's words.
	"hour": true, "hours": true, "minute": true, "minutes": true, "days": true, "comments": true,
	"additional": true, "attachment": true, "uploaded": true, "impact": true, "notes": true,
	"request": true, "user": true, "please": true, "thanks": true, "thank": true, "hello": true,
}

var suffixes = []string{"iness", "ness", "ingly", "ing", "edly", "ed", "es", "s", "ly"}

// stem reduces a word to a crude root, so "swapping", "swapped", "swaps" and
// "swappiness" meet at "swap". It only has to treat both sides alike.
func stem(w string) string {
	if len(w) < 4 || stop[w] {
		return ""
	}
	for _, suf := range suffixes {
		if strings.HasSuffix(w, suf) && len(w)-len(suf) >= 3 {
			w = w[:len(w)-len(suf)]
			break
		}
	}
	if n := len(w); n >= 4 && w[n-1] == w[n-2] && !strings.ContainsRune("aeiou", rune(w[n-1])) {
		w = w[:n-1]
	}
	if len(w) < 3 {
		return ""
	}
	return w
}
