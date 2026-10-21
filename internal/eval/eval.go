// Package eval scores clustering and precedent selection against tickets a
// human has labelled.
//
// Every knob in stages #3 and #4 -- the gate, the cut-off, a member's weight,
// a cluster's aggregate -- is empirical, and without a labelled set it is
// tuned by opinion. A label says, for a stored ticket, which clusters it
// should match, which it clearly should not, which stored tickets are its
// real precedents, and whether the right answer was to decline. Eval replays
// each labelled ticket as if it were new, leaving the ticket itself out of
// the corpus, and reports how far the machinery agrees.
//
// Labels are deliberately partial. A cluster a ticket matched that the label
// neither expects nor rejects is not a false positive -- nobody judged it --
// so it is listed as unjudged, which is what to label next.
package eval

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"

	"ash/internal/cluster"
	"ash/internal/selection"
	"ash/internal/store"
)

// Label is what a human says about one stored ticket.
type Label struct {
	Ticket string `json:"ticket"`
	// Cause is the root cause in a line or two, for the reader of the labels.
	Cause string `json:"cause,omitempty"`
	// Expect lists clusters the ticket should match; Reject clusters it
	// clearly should not.
	Expect []string `json:"expect,omitempty"`
	Reject []string `json:"reject,omitempty"`
	// Precedents are stored tickets that really were the same problem.
	Precedents []string `json:"precedents,omitempty"`
	// Decline says the right answer was no precedents: a healthy capture, or
	// one too poor to tell.
	Decline bool `json:"decline,omitempty"`
}

// Labels is a labels.json file.
type Labels struct {
	Tickets []Label `json:"tickets"`
}

// Load reads a labels file, refusing unknown fields: a misspelt "expect"
// would silently label nothing.
func Load(path string) (*Labels, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var l Labels
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &l, nil
}

// Check lists label problems: clusters that do not exist, a cluster both
// expected and rejected, and duplicate tickets.
func (l *Labels) Check(reg *cluster.Registry) []string {
	var out []string
	seen := map[string]bool{}
	for _, t := range l.Tickets {
		if t.Ticket == "" {
			out = append(out, "a label with no ticket")
			continue
		}
		if seen[t.Ticket] {
			out = append(out, t.Ticket+": labelled twice")
		}
		seen[t.Ticket] = true
		exp := map[string]bool{}
		for _, c := range t.Expect {
			exp[c] = true
		}
		for _, list := range [][]string{t.Expect, t.Reject} {
			for _, c := range list {
				if _, ok := reg.Get(c); !ok {
					out = append(out, fmt.Sprintf("%s: unknown cluster %q", t.Ticket, c))
				}
			}
		}
		for _, c := range t.Reject {
			if exp[c] {
				out = append(out, fmt.Sprintf("%s: %s is both expected and rejected", t.Ticket, c))
			}
		}
		if t.Decline && len(t.Precedents) > 0 {
			out = append(out, t.Ticket+": decline with precedents named")
		}
	}
	return out
}

// TicketResult is one labelled ticket replayed.
type TicketResult struct {
	Ticket string `json:"ticket"`
	Cause  string `json:"cause,omitempty"`
	// Missing is set when the ticket has no stored run to replay.
	Missing bool `json:"missing,omitempty"`

	Hit      []string `json:"hit,omitempty"`    // expected and matched
	Missed   []string `json:"missed,omitempty"` // expected, not matched
	Wrong    []string `json:"wrong,omitempty"`  // rejected, yet matched
	Unjudged []string `json:"unjudged,omitempty"`
	// Degrees are the memberships of every cluster the label names, matched
	// or not, so a miss can be told from a near miss.
	Degrees map[string]float64 `json:"degrees,omitempty"`

	Decision   selection.Decision `json:"decision"`
	Selected   []string           `json:"selected,omitempty"`
	Precedents []string           `json:"precedents,omitempty"` // as labelled
	// Rank is the 1-based position of the first labelled precedent among the
	// selected tickets, 0 when none was selected.
	Rank int `json:"precedent_rank,omitempty"`
	// DeclineOK reports, for a ticket labelled decline, whether it was.
	DeclineOK *bool `json:"decline_ok,omitempty"`
}

// ClusterResult is one cluster across every label that names it.
type ClusterResult struct {
	Cluster string `json:"cluster"`
	TP      int    `json:"tp"`
	FN      int    `json:"fn"`
	FP      int    `json:"fp"`
	TN      int    `json:"tn"`
	// MinPositive is the lowest degree among tickets that should match;
	// MaxNegative the highest among tickets that should not. A cut-off
	// between them separates the two, when MaxNegative < MinPositive.
	MinPositive float64 `json:"min_positive"`
	MaxNegative float64 `json:"max_negative"`
	Positives   int     `json:"positives"`
	Negatives   int     `json:"negatives"`
}

// Precision is TP/(TP+FP), or NaN when the cluster never matched a label.
func (c ClusterResult) Precision() float64 { return ratio(c.TP, c.TP+c.FP) }

// Recall is TP/(TP+FN), or NaN when no label expects it.
func (c ClusterResult) Recall() float64 { return ratio(c.TP, c.TP+c.FN) }

// Separable reports whether some cut-off splits positives from negatives.
func (c ClusterResult) Separable() bool {
	return c.Positives > 0 && c.Negatives > 0 && c.MaxNegative < c.MinPositive
}

func ratio(a, b int) float64 {
	if b == 0 {
		return math.NaN()
	}
	return float64(a) / float64(b)
}

// Report is the whole evaluation.
type Report struct {
	Gate    cluster.Gate      `json:"gate"`
	Options selection.Options `json:"options"`

	Tickets  []TicketResult  `json:"tickets"`
	Clusters []ClusterResult `json:"clusters"`

	// Cluster totals over every judged (ticket, cluster) pair.
	TP, FN, FP, TN int `json:"-"`
	// Precedent figures over tickets that name precedents.
	WithPrecedents int     `json:"with_precedents"`
	HitAt1         int     `json:"hit_at_1"`
	HitAtK         int     `json:"hit_at_k"`
	MRR            float64 `json:"mrr"`
	// Decline figures over tickets labelled decline.
	ShouldDecline int `json:"should_decline"`
	Declined      int `json:"declined"`
	// Precedents named but never selected is a separate failure from wrong
	// clusters: the cluster profile can be right and the ranking still miss.
	Unstored []string `json:"unstored,omitempty"`
}

// Run replays every labelled ticket against the corpus with that ticket left
// out, as stage #4 would see it if it arrived new.
func Run(reg *cluster.Registry, labels *Labels, corpus []*store.RunVector, opts selection.Options) *Report {
	rep := &Report{Gate: reg.Gate()}
	byTicket := map[string][]*store.RunVector{}
	for _, r := range corpus {
		byTicket[r.Ticket] = append(byTicket[r.Ticket], r)
	}
	cutoff := opts.ClusterCutoff
	if cutoff <= 0 {
		cutoff = selection.Defaults().ClusterCutoff
	}
	perCluster := map[string]*ClusterResult{}
	clusterOf := func(name string) *ClusterResult {
		c := perCluster[name]
		if c == nil {
			c = &ClusterResult{Cluster: name, MinPositive: math.Inf(1), MaxNegative: math.Inf(-1)}
			perCluster[name] = c
		}
		return c
	}

	for _, l := range labels.Tickets {
		tr := TicketResult{Ticket: l.Ticket, Cause: l.Cause, Precedents: l.Precedents}
		runs := byTicket[l.Ticket]
		if len(runs) == 0 {
			tr.Missing = true
			rep.Tickets = append(rep.Tickets, tr)
			continue
		}
		in := inputFor(reg, runs)
		sel := selection.Select(reg, in, corpus, opts)
		rep.Options = sel.Options

		degrees := map[string]float64{}
		for _, m := range in.Memberships {
			degrees[m.Cluster] = m.Degree
		}
		judged := map[string]bool{}
		tr.Degrees = map[string]float64{}
		for _, c := range l.Expect {
			judged[c] = true
			d := degrees[c]
			tr.Degrees[c] = d
			cr := clusterOf(c)
			cr.Positives++
			cr.MinPositive = math.Min(cr.MinPositive, d)
			if d >= cutoff {
				tr.Hit = append(tr.Hit, c)
				cr.TP++
				rep.TP++
			} else {
				tr.Missed = append(tr.Missed, c)
				cr.FN++
				rep.FN++
			}
		}
		for _, c := range l.Reject {
			judged[c] = true
			d := degrees[c]
			tr.Degrees[c] = d
			cr := clusterOf(c)
			cr.Negatives++
			cr.MaxNegative = math.Max(cr.MaxNegative, d)
			if d >= cutoff {
				tr.Wrong = append(tr.Wrong, c)
				cr.FP++
				rep.FP++
			} else {
				cr.TN++
				rep.TN++
			}
		}
		for _, m := range in.Memberships {
			if m.Degree >= cutoff && !judged[m.Cluster] {
				tr.Unjudged = append(tr.Unjudged, m.Cluster)
			}
		}

		tr.Decision = sel.Decision
		for _, c := range sel.Selected {
			tr.Selected = append(tr.Selected, c.Ticket)
		}
		if len(l.Precedents) > 0 {
			rep.WithPrecedents++
			want := map[string]bool{}
			for _, p := range l.Precedents {
				want[p] = true
				if len(byTicket[p]) == 0 {
					rep.Unstored = append(rep.Unstored, p)
				}
			}
			for i, t := range tr.Selected {
				if want[t] {
					tr.Rank = i + 1
					break
				}
			}
			if tr.Rank == 1 {
				rep.HitAt1++
			}
			if tr.Rank > 0 {
				rep.HitAtK++
				rep.MRR += 1 / float64(tr.Rank)
			}
		}
		if l.Decline {
			rep.ShouldDecline++
			ok := sel.Decision == selection.Declined
			tr.DeclineOK = &ok
			if ok {
				rep.Declined++
			}
		}
		rep.Tickets = append(rep.Tickets, tr)
	}
	if rep.WithPrecedents > 0 {
		rep.MRR /= float64(rep.WithPrecedents)
	}
	for _, c := range perCluster {
		if c.Positives == 0 {
			c.MinPositive = 0
		}
		if c.Negatives == 0 {
			c.MaxNegative = 0
		}
		rep.Clusters = append(rep.Clusters, *c)
	}
	// Worst first: the clusters that are wrong most often are the ones to
	// look at.
	sort.Slice(rep.Clusters, func(i, j int) bool {
		a, b := rep.Clusters[i], rep.Clusters[j]
		if ea, eb := a.FN+a.FP, b.FN+b.FP; ea != eb {
			return ea > eb
		}
		return a.Cluster < b.Cluster
	})
	sort.Strings(rep.Unstored)
	return rep
}

// inputFor builds the stage #4 input for a stored ticket the way match builds
// it for a new one: its attachments read together, and each capture kept for
// the similarity tie-break when there are several.
func inputFor(reg *cluster.Registry, runs []*store.RunVector) selection.Input {
	combined := selection.CombineRuns(reg, runs)
	in := selection.Input{
		Memberships: combined.Memberships,
		Degrees:     runs[0].Degrees,
		Exclude:     runs[0].Ticket,
	}
	if len(runs) > 1 {
		for _, r := range runs {
			in.Captures = append(in.Captures, selection.CaptureInput{
				Name:        selection.CaptureLabel(r),
				Degrees:     r.Degrees,
				Memberships: reg.EvaluateAll(cluster.Vector{Degrees: r.Degrees, Confidence: r.Confidence}),
			})
		}
	}
	return in
}
