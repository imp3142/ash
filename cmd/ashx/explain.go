package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"

	"ash/internal/classify"
	"ash/internal/cluster"
	"ash/internal/explain"
	"ash/internal/summary"
)

// summary is the short version of the analysis: the areas the data points
// at, with the figures behind each, ahead of the full cluster list.
func (p *problem) summary(cutoff float64) *summary.Summary {
	return summary.Build(summary.Input{
		Memberships: p.memberships, Cutoff: cutoff, Actions: p.actions,
		Caveats: p.caveats, From: p.clusterFrom,
		Explain: func(name string) *explain.Explanation {
			x, err := p.explainCluster(name)
			if err != nil {
				return nil
			}
			return x
		},
	})
}

// explainCluster explains one cluster of an analysed problem. With several
// attachments, each member's evidence comes from the attachment that
// supplied it in the combination the cluster was read from (see
// cluster.Combine): the base for what it decided itself, another attachment
// for what it borrowed.
func (p *problem) explainCluster(name string) (*explain.Explanation, error) {
	c, ok := p.clusters.Get(name)
	if !ok {
		return nil, fmt.Errorf("no cluster %q", name)
	}
	var m *cluster.Membership
	for i := range p.memberships {
		if p.memberships[i].Cluster == name {
			m = &p.memberships[i]
		}
	}
	if m == nil {
		return nil, fmt.Errorf("cluster %q was not evaluated", name)
	}
	supplier := func(cls string) *problem {
		if p.combined == nil {
			return p
		}
		if j := p.combined.Supplier(name, cls); j >= 0 {
			return p.captures[j].p
		}
		return p
	}
	x := explain.Explain(*m, c, func(cls string) *classify.Evidence {
		src := supplier(cls)
		if src.ce == nil {
			return nil
		}
		def, ok := src.ce.Reg.Get(cls)
		if !ok {
			return nil
		}
		return src.ce.Explain(def)
	})
	if p.combined != nil {
		x.Capture = p.clusterFrom[name]
		for i := range x.Members {
			if j := p.combined.Supplier(name, x.Members[i].Classifier); j >= 0 {
				x.Members[i].From = p.captures[j].Name
				x.Members[i].FromKind = p.captures[j].Kind
			}
		}
	}
	return x, nil
}

// cmdExplain prints why each matched cluster was selected, or why one named
// with -select was not.
func cmdExplain(o *options, args []string) error {
	p, err := analyseInputs(o, args)
	if err != nil {
		return err
	}
	var names []string
	if o.sel != "" {
		names = splitList(o.sel)
	} else {
		for _, m := range p.memberships {
			if m.Degree >= o.cutoff {
				names = append(names, m.Cluster)
			}
		}
		sort.SliceStable(names, func(i, j int) bool { return degreeOf(p, names[i]) > degreeOf(p, names[j]) })
	}
	var out []*explain.Explanation
	for _, n := range names {
		x, err := p.explainCluster(n)
		if err != nil {
			return err
		}
		out = append(out, x)
	}
	if o.format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	if len(out) == 0 {
		fmt.Printf("No cluster reached the %.0f%% cut-off; name one with -select to see why it did not.\n", o.cutoff*100)
		return nil
	}
	for i, x := range out {
		if i > 0 {
			fmt.Println()
		}
		fmt.Print(x.Text())
	}
	return nil
}

func degreeOf(p *problem, name string) float64 {
	for _, m := range p.memberships {
		if m.Cluster == name {
			return m.Degree
		}
	}
	return 0
}
