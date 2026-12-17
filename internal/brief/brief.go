// Package brief turns everything ASH worked out about a new problem into the
// document a model is asked to answer from.
//
// The shape matters more than it looks. A model given raw numbers invents
// explanations for them; a model given conclusions with no numbers repeats
// them without judgement. So every cluster arrives with the classifier
// evidence that produced it and the doc text that says what it means, every
// precedent arrives with what it actually shared, and the parts ASH could not
// establish are listed as explicitly as the parts it could. What the analysis
// does not support has to be visible, or the model will fill it in.
package brief

import (
	"fmt"
	"sort"
	"strings"

	"ash/internal/action"
	"ash/internal/classify"
	"ash/internal/cluster"
	"ash/internal/derive"
	"ash/internal/expect"
	"ash/internal/explain"
	"ash/internal/feature"
	"ash/internal/selection"
)

// Brief is the assembled context for one question.
type Brief struct {
	Ticket     string   `json:"ticket,omitempty"`
	Dir        string   `json:"dir"`
	Question   string   `json:"question,omitempty"`
	TicketText string   `json:"ticket_text,omitempty"`
	Facts      []Fact   `json:"facts,omitempty"`
	Caveats    []string `json:"caveats,omitempty"`
	// Unexpected are association rules from the history that this problem
	// breaks: what usually accompanies what it shows, and is missing.
	Unexpected []expect.Violation `json:"unexpected,omitempty"`
	Symptoms   []Finding          `json:"symptoms,omitempty"`
	Standing   []Finding          `json:"standing_facts,omitempty"`
	NearMiss   []Finding          `json:"near_misses,omitempty"`
	// Actions are the obvious actions that fired. They do not depend on the
	// precedents, so they are in the brief whatever stage #4 decided.
	Actions    []*action.Result   `json:"obvious_actions,omitempty"`
	Decision   selection.Decision `json:"decision"`
	Reasons    []string           `json:"reasons,omitempty"`
	Precedents []Precedent        `json:"precedents,omitempty"`
	Uncovered  []UncoveredCluster `json:"uncovered,omitempty"`
	Corpus     selection.Corpus   `json:"corpus"`
	// Glossary defines every rule name the brief uses without explaining it.
	Glossary []Term  `json:"glossary,omitempty"`
	Cutoff   float64 `json:"cutoff"`
	// Captures names the new problem's captures when there are several.
	Captures []string `json:"captures,omitempty"`
	// Asked is what ASH has on the customer's own subject: the shapes and
	// readings whose descriptions share the customer's words.
	Asked *Asked `json:"asked,omitempty"`
	// TicketTool is the tool the model reads tickets with, as it is named to
	// the model, and AllowedTickets are the only tickets it may read: this
	// one and the selected precedents.
	TicketTool     string   `json:"ticket_tool,omitempty"`
	AllowedTickets []string `json:"allowed_tickets,omitempty"`
}

// Asked puts the question before the ranking. The shapes ASH matched are
// ordered by how strongly they hold, which is not the order of what the
// customer wants to know; these are the ones about the customer's subject,
// matched or not -- "evaluated, and it does not hold" answers a question as
// much as a match does.
type Asked struct {
	Shapes   []AskedShape   `json:"shapes,omitempty"`
	Readings []AskedReading `json:"readings,omitempty"`
}

// AskedShape is a cluster about the customer's subject.
type AskedShape struct {
	Cluster   string  `json:"cluster"`
	Title     string  `json:"title"`
	Degree    float64 `json:"degree"`
	Evaluated bool    `json:"evaluated"`
	// Terms are the customer's words the cluster's description shares.
	Terms []string `json:"terms,omitempty"`
}

// AskedReading is a classifier about the customer's subject, with what each
// attachment says on it.
type AskedReading struct {
	Classifier string    `json:"classifier"`
	Title      string    `json:"title"`
	Unit       string    `json:"unit,omitempty"`
	Terms      []string  `json:"terms,omitempty"`
	Readings   []Reading `json:"readings"`
}

// Reading is one attachment's verdict.
type Reading struct {
	Attachment string `json:"attachment,omitempty"`
	Verdict    string `json:"verdict"`
}

// Presence is how strongly one attachment, read on its own, shows a cluster.
type Presence struct {
	Attachment string  `json:"attachment"`
	Degree     float64 `json:"degree"`
	// Evaluated is false when the attachment holds none of the cluster's
	// members: silence, not absence.
	Evaluated bool `json:"evaluated"`
}

// Fact is one plain statement about the instance.
type Fact struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Finding is a cluster that matched, with the evidence behind it.
type Finding struct {
	Cluster    string     `json:"cluster"`
	Title      string     `json:"title"`
	Degree     float64    `json:"degree"`
	Confidence float64    `json:"confidence"`
	Doc        string     `json:"doc,omitempty"`
	Evidence   []Evidence `json:"evidence,omitempty"`
	// Missing names the members that could not be evaluated, so the model can
	// see which part of the picture is guesswork rather than measurement.
	Missing []string `json:"missing,omitempty"`
	// From is the capture this membership came from, when there are several.
	From string `json:"from,omitempty"`
	// Seen is each attachment's own reading of the cluster, when there are
	// several: on a ticket about several hosts, which have it and which do
	// not is often the finding.
	Seen []Presence `json:"seen,omitempty"`
	// Why is the data behind the membership, member by member: the value
	// each classifier judged and when its condition held.
	Why []string `json:"why,omitempty"`
}

// Evidence is one classifier modifier that fired.
type Evidence struct {
	Key      string  `json:"key"`
	Degree   float64 `json:"degree"`
	Required bool    `json:"required,omitempty"`
}

// Precedent is a stored ticket offered as a comparison.
type Precedent struct {
	Ticket      string   `json:"ticket"`
	Hostname    string   `json:"hostname,omitempty"`
	Relevance   float64  `json:"relevance"`
	Inclusion   float64  `json:"inclusion"`
	Reverse     float64  `json:"reverse_inclusion"`
	Shared      []string `json:"shared_clusters,omitempty"`
	Agreements  []string `json:"agreements,omitempty"`
	Differences []string `json:"differences,omitempty"`
	Captures    int      `json:"captures,omitempty"`
	Summary     string   `json:"summary,omitempty"`
	Resolution  string   `json:"resolution,omitempty"`
}

// UncoveredCluster is part of the new problem that no precedent explains.
type UncoveredCluster struct {
	Cluster string  `json:"cluster"`
	Title   string  `json:"title"`
	Degree  float64 `json:"degree"`
}

// Input is what Build needs.
type Input struct {
	Ticket      string
	Dir         string
	Question    string
	TicketText  string
	Memberships []cluster.Membership
	Clusters    *cluster.Registry
	// Classifiers supply the glossary's classifier entries; nil leaves them
	// out.
	Classifiers *classify.Registry
	Caveats     []string
	Selection   *selection.Selection
	Resolver    *derive.Resolver
	// Actions is every evaluated obvious action; only the fired ones are
	// kept.
	Actions []*action.Result
	// Captures and ClusterFrom describe a problem made of several captures:
	// their names, and which one each cluster membership came from.
	Captures    []string
	ClusterFrom map[string]string
	// Seen is each attachment's own degree per cluster, and Asked what bears
	// on the customer's subject; both optional.
	Seen  map[string][]Presence
	Asked *Asked
	// TicketTool is the ticket-reading tool as the model will see it; empty
	// when the model has none.
	TicketTool string
	// Explain returns the explanation of a matched cluster, for the "why"
	// lines of each finding; nil leaves them out.
	Explain func(cluster string) *explain.Explanation
}

// Build assembles the brief.
func Build(in Input) *Brief {
	b := &Brief{
		Ticket:     in.Ticket,
		Dir:        in.Dir,
		Question:   in.Question,
		TicketText: strings.TrimSpace(in.TicketText),
		Caveats:    in.Caveats,
		Actions:    action.Fired(in.Actions),
		Captures:   in.Captures,
		TicketTool: in.TicketTool,
		Asked:      in.Asked,
	}
	if in.Selection != nil {
		b.Decision = in.Selection.Decision
		b.Reasons = in.Selection.Reasons
		b.Corpus = in.Selection.Corpus
		b.Cutoff = in.Selection.Options.ClusterCutoff
		// Stage #4 carries the collection-quality caveats forward, so both
		// sources say the same things and the brief would repeat each one.
		b.Caveats = dedupe(append(b.Caveats, in.Selection.Caveats...))
		b.Unexpected = in.Selection.Unexpected
	}
	if b.Cutoff == 0 {
		b.Cutoff = 0.4
	}
	b.Facts = facts(in.Resolver)

	for _, m := range in.Memberships {
		f := finding(m, in.Clusters)
		f.From = in.ClusterFrom[m.Cluster]
		f.Seen = in.Seen[m.Cluster]
		if in.Explain != nil && m.Degree >= b.Cutoff {
			if x := in.Explain(m.Cluster); x != nil {
				f.Why = whyLines(x)
			}
		}
		switch {
		case m.Degree >= b.Cutoff && m.Context:
			b.Standing = append(b.Standing, f)
		case m.Degree >= b.Cutoff:
			b.Symptoms = append(b.Symptoms, f)
		case m.Degree >= b.Cutoff*0.6 && !m.Context && len(b.NearMiss) < 6:
			// A cluster just under the line is worth showing: the engineer
			// reading the reply can judge the cut-off, and the model is less
			// likely to assert that something was ruled out when it was only
			// not quite established.
			b.NearMiss = append(b.NearMiss, f)
		}
	}

	if in.Selection != nil {
		for _, c := range in.Selection.Selected {
			p := Precedent{
				Ticket:      c.Ticket,
				Hostname:    c.Hostname,
				Relevance:   c.Relevance,
				Inclusion:   c.Inclusion,
				Reverse:     c.Reverse,
				Agreements:  c.Agreements,
				Differences: c.Differences,
				Captures:    c.Captures,
				Summary:     c.Summary,
				Resolution:  c.Resolution,
			}
			for _, s := range c.Shared {
				line := fmt.Sprintf("%s (new %.0f%%", s.Cluster, s.New*100)
				if s.NewFrom != "" {
					line += " in " + s.NewFrom
				}
				line += fmt.Sprintf(", stored %.0f%%", s.Stored*100)
				if s.StoredFrom != "" {
					line += " in " + s.StoredFrom
				}
				p.Shared = append(p.Shared, line+")")
			}
			b.Precedents = append(b.Precedents, p)
		}
		if b.Ticket != "" {
			b.AllowedTickets = append(b.AllowedTickets, b.Ticket)
		}
		for _, c := range in.Selection.Selected {
			b.AllowedTickets = append(b.AllowedTickets, c.Ticket)
		}
		for _, cc := range in.Selection.Coverage.ByCluster {
			if cc.Covered >= 0.5 {
				continue
			}
			title := cc.Cluster
			if c, ok := in.Clusters.Get(cc.Cluster); ok {
				title = c.Title
			}
			b.Uncovered = append(b.Uncovered, UncoveredCluster{
				Cluster: cc.Cluster, Title: title, Degree: cc.New,
			})
		}
	}
	b.Glossary = glossary(b, in.Clusters, in.Classifiers)
	return b
}

// shortKey collapses the alternatives in a member key. A member written as
// "this modifier or these others" scores as the best of them, and the key
// records every one, which reads as
// "innodb.deadlock_recency.during_collection|innodb.deadlock_recency.recent".
// Saying the classifier once is the same statement and half the noise.
func shortKey(key string) string {
	parts := strings.Split(key, "|")
	if len(parts) < 2 {
		return key
	}
	prefix := parts[0][:strings.LastIndex(parts[0], ".")+1]
	out := []string{parts[0]}
	for _, p := range parts[1:] {
		out = append(out, strings.TrimPrefix(p, prefix))
	}
	return strings.Join(out, "|")
}

// dedupe keeps the first of each repeated string, order preserved.
func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := in[:0]
	for _, s := range in {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func finding(m cluster.Membership, reg *cluster.Registry) Finding {
	f := Finding{
		Cluster:    m.Cluster,
		Title:      m.Title,
		Degree:     m.Degree,
		Confidence: m.Confidence,
	}
	if c, ok := reg.Get(m.Cluster); ok {
		f.Doc = c.Doc
	}
	for _, ms := range m.Members {
		switch {
		case !ms.Supported:
			f.Missing = append(f.Missing, shortKey(ms.Key))
		case ms.Degree > 0:
			f.Evidence = append(f.Evidence, Evidence{
				Key: shortKey(ms.Key), Degree: ms.Degree, Required: ms.Required,
			})
		}
	}
	sort.SliceStable(f.Evidence, func(i, j int) bool {
		return f.Evidence[i].Degree > f.Evidence[j].Degree
	})
	return f
}

// inventory is the handful of features that say what machine this is. Each
// entry lists fallbacks because pt-stalk collections vary in what they
// managed to capture, and a missing one is simply left out.
var inventory = []struct {
	label string
	from  []string
}{
	{"host", []string{"collection.hostname", "mysql.summary.hostname", "mysql.var.hostname"}},
	{"mysql version", []string{"mysql.var.version", "mysql.summary.version"}},
	{"mysql build", []string{"mysql.var.version_comment"}},
	{"mysql uptime", []string{"mysql.summary.uptime_days"}},
	{"os uptime", []string{"os.uptime_human"}},
	{"kernel", []string{"os.kernel"}},
	{"cpu cores", []string{"os.cpu.count"}},
	{"ram", []string{"os.mem.total_bytes.last"}},
	{"innodb buffer pool", []string{"mysql.var.innodb_buffer_pool_size", "mysql.summary.innodb_buffer_pool_size"}},
	{"datadir", []string{"mysql.var.datadir", "mysql.summary.datadir"}},
	{"samples", []string{"collection.iterations"}},
}

func facts(res *derive.Resolver) []Fact {
	if res == nil {
		return nil
	}
	var out []Fact
	for _, item := range inventory {
		for _, sel := range item.from {
			vals, err := res.Resolve(sel)
			if err != nil || len(vals) == 0 || vals[0].Missing {
				continue
			}
			if s := render(vals[0]); s != "" {
				out = append(out, Fact{Name: item.label, Value: s})
				break
			}
		}
	}
	return out
}

func render(v *feature.Value) string {
	switch v.Type {
	case feature.TypeString, feature.TypeEnum:
		return v.Str
	case feature.TypeBool:
		if v.Bool {
			return "yes"
		}
		return "no"
	case feature.TypeNumeric, feature.TypeSeries:
		s := trim(v.Num)
		if v.Unit == "B" || strings.HasSuffix(v.Name, "_bytes") || strings.HasSuffix(v.Name, "_size") {
			return bytesHuman(v.Num)
		}
		if v.Unit != "" {
			return s + " " + v.Unit
		}
		return s
	}
	return ""
}

func trim(f float64) string {
	s := fmt.Sprintf("%.2f", f)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	if s == "" || s == "-" {
		return "0"
	}
	return s
}

func bytesHuman(f float64) string {
	const unit = 1024.0
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	i := 0
	for f >= unit && i < len(units)-1 {
		f /= unit
		i++
	}
	return trim(f) + " " + units[i]
}

// whyLines condenses an explanation for the brief: each member that carried
// weight, with the value its classifier judged and when its condition held.
// Members that were not decided, or that argue against and did not hold,
// change nothing and are left out.
func whyLines(x *explain.Explanation) []string {
	var out []string
	for _, m := range x.Members {
		if m.Degree == nil || (m.Role == "against" && *m.Degree == 0) {
			continue
		}
		out = append(out, m.Line())
		var ev []string
		for _, l := range m.EvidenceLines() {
			// A verdict that scored zero next to one that held, and a
			// composite's formula (its parts are named on their own line),
			// cost the model tokens and add nothing.
			if strings.Contains(l, ": μ 0.00") || strings.Contains(l, "({@") {
				continue
			}
			ev = append(ev, l)
		}
		if len(ev) > 4 {
			ev = ev[:4]
		}
		for _, l := range ev {
			out = append(out, "  "+l)
		}
	}
	return out
}
