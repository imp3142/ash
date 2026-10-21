// Package summary says in a few lines what the data analysis points at, for
// the engineer who opens a ticket and wants the short version first.
//
// It is built from stages #1 to #3 alone -- the clusters that matched, the
// figures behind them, the obvious actions and the collection's limits -- so
// it needs no history and no model. A summary is a list of leads, not a
// diagnosis: every line names the measurement it rests on, so it can be
// checked in seconds and argued with.
package summary

import (
	"fmt"
	"sort"
	"strings"

	"ash/internal/action"
	"ash/internal/cluster"
	"ash/internal/explain"
)

// Problem is one area the data points at: the strongest cluster in it, the
// others that matched beside it, and the figures that carried the match.
type Problem struct {
	Area    string   `json:"area"`
	Cluster string   `json:"cluster"`
	Title   string   `json:"title"`
	Degree  float64  `json:"degree"`
	Figures []string `json:"figures,omitempty"`
	// Who are the sessions the match names -- thread, account, statement --
	// when the cluster rests on what individual sessions do.
	Who []string `json:"who,omitempty"`
	// Also are the other matched clusters of the same area, strongest first.
	Also []Related `json:"also,omitempty"`
	// From is the attachment the strongest cluster was read from, when a
	// ticket has several.
	From string `json:"from,omitempty"`
}

// Related is another cluster of the same area.
type Related struct {
	Cluster string  `json:"cluster"`
	Title   string  `json:"title"`
	Degree  float64 `json:"degree"`
}

// Summary is the short version of an analysis.
type Summary struct {
	Problems []Problem `json:"problems"`
	// More counts the areas left out after MaxProblems.
	More int `json:"more,omitempty"`
	// Risks are the standing facts that matched: configuration that is wrong
	// whatever today's symptoms are.
	Risks []Related `json:"risks,omitempty"`
	// Notes are the matched non-findings: the load is not MySQL's, the buffer
	// pool is cold. They redirect the search rather than end it.
	Notes []Related `json:"notes,omitempty"`
	// Urgent are the obvious actions of critical or high severity.
	Urgent []Urgent `json:"urgent,omitempty"`
	// Caveats are what the collection cannot support.
	Caveats []string `json:"caveats,omitempty"`
}

// Urgent is an obvious action worth doing first.
type Urgent struct {
	Name     string `json:"name"`
	Title    string `json:"title"`
	Severity string `json:"severity"`
}

// Input is what Build needs.
type Input struct {
	Memberships []cluster.Membership
	Cutoff      float64
	Actions     []*action.Result
	Caveats     []string
	// From names the attachment each cluster came from, when there are
	// several.
	From map[string]string
	// Explain returns a matched cluster's explanation, for its figures; nil
	// leaves the figures out.
	Explain func(cluster string) *explain.Explanation
}

// MaxProblems bounds the summary: past five areas it stops being short, and
// the clusters tab has the rest.
const MaxProblems = 5

// figuresPerProblem bounds the evidence of one line, and
// culpritsPerProblem the sessions it names.
const (
	figuresPerProblem  = 3
	culpritsPerProblem = 2
)

// areas maps a cluster's tags to the area it is reported under. A cluster's
// tags lead with what it is about, so its first tag naming an area wins --
// page-cache thrashing is tagged memory, then io, and is a memory problem.
// The weak areas are a layer rather than a resource, and stand only when no
// resource is named: InnoDB reads that drive a pile-up are a storage problem.
var areas = map[string]string{
	"incident":     "Incident",
	"crash":        "Incident",
	"replication":  "Replication",
	"transactions": "Transactions",
	"galera":       "Galera",
	"io":           "Storage",
	"memory":       "Memory",
	"cpu":          "CPU",
	"locking":      "Locking",
	"contention":   "Locking",
	"deadlock":     "Locking",
	"net":          "Network",
	"connections":  "Connections",
}

var weakAreas = map[string]string{
	"innodb":      "InnoDB",
	"query_plan":  "Queries",
	"workload":    "Workload",
	"application": "Workload",
	"config":      "Configuration",
}

// Area names the area a cluster with these tags belongs to.
func Area(tags []string) string {
	for _, m := range []map[string]string{areas, weakAreas} {
		for _, t := range tags {
			if a, ok := m[t]; ok {
				return a
			}
		}
	}
	return "Other"
}

func has(tags []string, tag string) bool {
	for _, t := range tags {
		if t == tag {
			return true
		}
	}
	return false
}

// Build makes the summary.
func Build(in Input) *Summary {
	cut := in.Cutoff
	if cut == 0 {
		cut = 0.4
	}
	ms := append([]cluster.Membership(nil), in.Memberships...)
	sort.SliceStable(ms, func(i, j int) bool { return ms[i].Degree > ms[j].Degree })

	s := &Summary{Problems: []Problem{}, Caveats: in.Caveats}
	byArea := map[string]int{}
	for _, m := range ms {
		if m.Degree < cut {
			continue
		}
		r := Related{Cluster: m.Cluster, Title: m.Title, Degree: m.Degree}
		switch {
		case m.Context:
			s.Risks = append(s.Risks, r)
			continue
		case has(m.Tags, "non_finding"):
			s.Notes = append(s.Notes, r)
			continue
		}
		area := Area(m.Tags)
		if i, ok := byArea[area]; ok {
			s.Problems[i].Also = append(s.Problems[i].Also, r)
			continue
		}
		p := Problem{Area: area, Cluster: m.Cluster, Title: m.Title, Degree: m.Degree, From: in.From[m.Cluster]}
		if in.Explain != nil {
			if x := in.Explain(m.Cluster); x != nil {
				p.Figures = x.KeyFigures(figuresPerProblem)
				for _, c := range x.KeyCulprits(culpritsPerProblem) {
					p.Who = append(p.Who, explain.CulpritLine(c))
				}
			}
		}
		byArea[area] = len(s.Problems)
		s.Problems = append(s.Problems, p)
	}
	if len(s.Problems) > MaxProblems {
		s.More = len(s.Problems) - MaxProblems
		s.Problems = s.Problems[:MaxProblems]
	}
	for _, a := range action.Fired(in.Actions) {
		if a.Severity == "critical" || a.Severity == "high" {
			s.Urgent = append(s.Urgent, Urgent{Name: a.Name, Title: a.Title, Severity: a.Severity})
		}
	}
	sort.SliceStable(s.Urgent, func(i, j int) bool {
		return s.Urgent[i].Severity == "critical" && s.Urgent[j].Severity != "critical"
	})
	return s
}

// Text renders the summary as a few lines of plain text.
func (s *Summary) Text() string {
	var b strings.Builder
	if len(s.Problems) == 0 {
		b.WriteString("No problem stands out: no symptom cluster reached the cut-off.\n")
	}
	for i, p := range s.Problems {
		fmt.Fprintf(&b, "%d. %s: %s (%.0f%%)", i+1, p.Area, p.Title, p.Degree*100)
		if len(p.Figures) > 0 {
			fmt.Fprintf(&b, " -- %s", strings.Join(p.Figures, "; "))
		}
		if p.From != "" {
			fmt.Fprintf(&b, " [in %s]", p.From)
		}
		b.WriteString("\n")
		for _, w := range p.Who {
			fmt.Fprintf(&b, "   who: %s\n", w)
		}
		if len(p.Also) > 0 {
			fmt.Fprintf(&b, "   with: %s\n", titles(p.Also))
		}
	}
	if s.More > 0 {
		fmt.Fprintf(&b, "   and %d more area(s) in the cluster list\n", s.More)
	}
	if len(s.Notes) > 0 {
		fmt.Fprintf(&b, "Note: %s\n", titles(s.Notes))
	}
	if len(s.Risks) > 0 {
		fmt.Fprintf(&b, "Risks: %s\n", titles(s.Risks))
	}
	if len(s.Urgent) > 0 {
		var parts []string
		for _, u := range s.Urgent {
			parts = append(parts, fmt.Sprintf("%s [%s]", u.Title, u.Severity))
		}
		fmt.Fprintf(&b, "Do first: %s\n", strings.Join(parts, "; "))
	}
	for _, c := range s.Caveats {
		fmt.Fprintf(&b, "Limit: %s\n", c)
	}
	return b.String()
}

func titles(rs []Related) string {
	var parts []string
	for _, r := range rs {
		parts = append(parts, fmt.Sprintf("%s (%.0f%%)", r.Title, r.Degree*100))
	}
	return strings.Join(parts, "; ")
}
