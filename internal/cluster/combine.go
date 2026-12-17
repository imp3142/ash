package cluster

import (
	"sort"
	"strings"
)

// A ticket arrives with several attachments -- pt-stalk captures, pmm-dumps,
// error logs -- often from different moments, and they are about the same
// problem. Each sees part of it: a pt-stalk capture measures the incident
// minutes, a dump the hours around it, an error log what the server said,
// sometimes months back. No one attachment may decide a cluster that needs
// two of those views, and yet two attachments must not be stitched into a
// problem neither showed.
//
// Combine resolves the two by kind. Each attachment is taken as a base, and
// the classifiers it could not decide are filled in from attachments of
// other kinds -- one attachment of each kind, each classifier whole from one
// supplier. Two attachments of the same kind (two nodes, before and
// during) measured the same things; they are never mixed, so node 1's CPU
// is not combined with node 2's storage. Nor are two attachments that name
// different hosts, whatever their kinds. An error log can complete a
// pt-stalk capture with the crash it logged, and a pmm-dump can complete an
// error log with the saturation it measured.
//
// A cluster's membership is its best over every such combination, and the
// combination that gave it is kept so that an explanation can say which
// attachment each member came from.

// Attachment is one analysed attachment of a ticket.
type Attachment struct {
	Name string
	Kind string // pt-stalk, pmm-dump, error-log
	// Host is the server the attachment is about, when it says so; empty
	// when it does not (an error log, a renamed file). Two attachments that
	// name different hosts are never read together: a ticket about a cluster
	// brings a capture from one node and a dump of all of them, and node 1's
	// swap must not be completed with node 4's disks.
	Host   string
	Vector Vector
}

// SameHost reports whether two host names may be the same server. Unknown
// names may: only two names that are both known and differ are told apart.
// A fully qualified name and its short form are one host, and so is a name
// carrying a suffix after a separator, as a PMM node or service name does
// ("db1" and "db1-mysql").
func SameHost(a, b string) bool {
	a, b = strings.ToLower(strings.TrimSpace(a)), strings.ToLower(strings.TrimSpace(b))
	if a == "" || b == "" || a == b {
		return true
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	return strings.HasPrefix(b, a) && strings.ContainsRune(".-_", rune(b[len(a)]))
}

// Combination is one way of reading a ticket: a base attachment, completed
// from attachments of other kinds.
type Combination struct {
	Base int `json:"base"`
	// From maps each classifier filled in to the attachment it came from;
	// classifiers the base decided itself are absent.
	From   map[string]int `json:"from,omitempty"`
	Vector Vector         `json:"-"`
}

// Combined is a ticket's position in cluster space.
type Combined struct {
	Attachments  []Attachment
	Memberships  []Membership
	Combinations []*Combination
	// Best maps each cluster to the combination that gave its membership.
	Best map[string]*Combination
}

// Supplier names the attachment a cluster's classifier was read from.
func (c *Combined) Supplier(cluster, classifier string) int {
	k := c.Best[cluster]
	if k == nil {
		return -1
	}
	if j, ok := k.From[classifier]; ok {
		return j
	}
	return k.Base
}

// classifierOf is the classifier part of a "classifier.modifier" key.
func classifierOf(key string) string {
	if i := strings.LastIndexByte(key, '.'); i > 0 {
		return key[:i]
	}
	return key
}

// Combine evaluates every cluster over the attachments' combinations.
func Combine(reg *Registry, atts []Attachment) *Combined {
	out := &Combined{Attachments: atts, Best: map[string]*Combination{}}
	if len(atts) == 0 {
		return out
	}
	for i := range atts {
		out.Combinations = append(out.Combinations, combinationsFrom(atts, i)...)
	}
	best := map[string]Membership{}
	for _, k := range out.Combinations {
		for _, m := range reg.EvaluateAll(k.Vector) {
			cur, seen := best[m.Cluster]
			// Ties go to the plainer combination: the base alone, then the
			// fewest classifiers borrowed.
			if !seen || m.Degree > cur.Degree ||
				m.Degree == cur.Degree && len(k.From) < len(out.Best[m.Cluster].From) {
				best[m.Cluster] = m
				out.Best[m.Cluster] = k
			}
		}
	}
	for _, m := range best {
		out.Memberships = append(out.Memberships, m)
	}
	sort.SliceStable(out.Memberships, func(i, j int) bool {
		a, b := out.Memberships[i], out.Memberships[j]
		if a.Degree != b.Degree {
			return a.Degree > b.Degree
		}
		return a.Cluster < b.Cluster
	})
	return out
}

// combinationsFrom lists the combinations with attachment i as the base:
// every choice of exactly one attachment from each other kind. Leaving a
// kind out is not offered: a member left undecided is skipped by the
// aggregate, so the emptier reading would always look better, and a ticket's
// error log would win a crash cluster by not hearing the capture that saw
// the server's real uptime.
func combinationsFrom(atts []Attachment, base int) []*Combination {
	byKind := map[string][]int{}
	var kinds []string
	for j, a := range atts {
		if a.Kind == atts[base].Kind || !SameHost(a.Host, atts[base].Host) {
			continue
		}
		if _, ok := byKind[a.Kind]; !ok {
			kinds = append(kinds, a.Kind)
		}
		byKind[a.Kind] = append(byKind[a.Kind], j)
	}
	sort.Strings(kinds)
	var out []*Combination
	var pick func(k int, chosen []int)
	pick = func(k int, chosen []int) {
		if k == len(kinds) {
			out = append(out, complete(atts, base, chosen))
			return
		}
		for _, j := range byKind[kinds[k]] {
			pick(k+1, append(append([]int(nil), chosen...), j))
		}
	}
	pick(0, nil)
	return out
}

// complete fills the base's undecided classifiers from the chosen
// attachments, in order, each classifier whole from the first that decided
// it.
func complete(atts []Attachment, base int, chosen []int) *Combination {
	k := &Combination{Base: base, From: map[string]int{}}
	v := Vector{Degrees: map[string]float64{}, Confidence: map[string]float64{}}
	decided := map[string]bool{}
	for key, d := range atts[base].Vector.Degrees {
		v.Degrees[key] = d
		decided[classifierOf(key)] = true
	}
	for c, f := range atts[base].Vector.Confidence {
		v.Confidence[c] = f
	}
	for _, j := range chosen {
		took := map[string]bool{}
		for key, d := range atts[j].Vector.Degrees {
			c := classifierOf(key)
			if decided[c] {
				continue
			}
			v.Degrees[key] = d
			took[c] = true
			k.From[c] = j
		}
		for c := range took {
			decided[c] = true
			if f, ok := atts[j].Vector.Confidence[c]; ok {
				v.Confidence[c] = f
			}
		}
	}
	k.Vector = v
	return k
}
