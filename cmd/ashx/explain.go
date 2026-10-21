package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"

	"ash/internal/classify"
	"ash/internal/cluster"
	"ash/internal/explain"
)

// explainCluster explains one cluster of an analysed problem. With several
// captures it is explained from the capture where it was strongest, which is
// the one whose membership the problem reports.
func (p *problem) explainCluster(name string) (*explain.Explanation, error) {
	c, ok := p.clusters.Get(name)
	if !ok {
		return nil, fmt.Errorf("no cluster %q", name)
	}
	src, capture := p, ""
	if from := p.clusterFrom[name]; from != "" {
		for _, r := range p.captures {
			if r.Name == from {
				src, capture = r.p, r.Name
			}
		}
	}
	var m *cluster.Membership
	for i := range src.memberships {
		if src.memberships[i].Cluster == name {
			m = &src.memberships[i]
		}
	}
	if m == nil {
		return nil, fmt.Errorf("cluster %q was not evaluated", name)
	}
	x := explain.Explain(*m, c, func(cls string) *classify.Evidence {
		if src.ce == nil {
			return nil
		}
		def, ok := src.ce.Reg.Get(cls)
		if !ok {
			return nil
		}
		return src.ce.Explain(def)
	})
	x.Capture = capture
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
