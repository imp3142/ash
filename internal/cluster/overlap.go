package cluster

import "fmt"

// Overlaps reports clusters that are probably not pulling their weight: one
// whose members another cluster repeats, two that share most of their
// classifiers, and a cluster that jumps from nothing to a match as one
// required member crosses its floor. None is an error -- a general shape and
// a specific one can both be worth naming -- so these are notes for a human
// curating the packs, not problems for Validate.
func Overlaps(reg *Registry) []string {
	var out []string
	note := func(f string, a ...any) { out = append(out, fmt.Sprintf(f, a...)) }

	all := reg.All()
	shapes := make([]map[string]map[string]bool, len(all))
	for i, c := range all {
		shapes[i] = shapeOfCluster(c)
	}
	for i, a := range all {
		for j := i + 1; j < len(all); j++ {
			b := all[j]
			if a.IsContext() != b.IsContext() {
				continue
			}
			ab, ba := narrows(shapes[j], shapes[i]), narrows(shapes[i], shapes[j])
			switch {
			case ab && ba:
				note("%s and %s have the same members: one of them is redundant", a.Name, b.Name)
			case ab:
				note("%s repeats every member of %s: whenever it matches, %s probably does too", b.Name, a.Name, a.Name)
			case ba:
				note("%s repeats every member of %s: whenever it matches, %s probably does too", a.Name, b.Name, b.Name)
			default:
				if jc := jaccard(shapes[i], shapes[j]); jc >= 0.75 {
					note("%s and %s share %.0f%% of their classifiers: say what tells them apart, or merge them",
						a.Name, b.Name, jc*100)
				}
			}
		}
	}
	for _, c := range all {
		if h, key := c.Cliff(); h >= 0.4 {
			note("%s steps from 0 to %.2f as %s crosses its required floor: one noisy classifier flips it (-gate soft ramps it in)",
				c.Name, h, key)
		}
	}
	return out
}

// shapeOfCluster maps each member classifier to the modifiers it accepts.
func shapeOfCluster(c *Cluster) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for i := range c.Members {
		m := &c.Members[i]
		set := out[m.Classifier]
		if set == nil {
			set = map[string]bool{}
			out[m.Classifier] = set
		}
		for _, k := range m.keys() {
			set[k] = true
		}
	}
	return out
}

// narrows reports whether specific constrains every classifier general does,
// at least as tightly: each of general's classifiers appears in specific,
// accepting no modifier general would not.
func narrows(specific, general map[string]map[string]bool) bool {
	for cl, gen := range general {
		spec, ok := specific[cl]
		if !ok {
			return false
		}
		for k := range spec {
			if !gen[k] {
				return false
			}
		}
	}
	return true
}

func jaccard(a, b map[string]map[string]bool) float64 {
	inter, union := 0, len(b)
	for k := range a {
		if _, ok := b[k]; ok {
			inter++
		} else {
			union++
		}
	}
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// Cliff is the largest degree the cluster reaches, under the hard gate, with a
// required member just above its floor and every other member fully present.
// It names that member. Under weighted_min with full weight it is about the
// floor itself; under weighted_mean it can be most of the scale, and that is
// the step the soft gate removes.
func (c *Cluster) Cliff() (float64, string) {
	saved := c.gate
	c.gate = GateHard
	defer func() { c.gate = saved }()

	best, key := 0.0, ""
	for r := range c.Members {
		req := &c.Members[r]
		if !req.Required {
			continue
		}
		floor := req.Min
		if floor <= 0 {
			floor = 0.05
		}
		v := Vector{Degrees: map[string]float64{}, Confidence: map[string]float64{}}
		for i := range c.Members {
			m := &c.Members[i]
			deg := 1.0
			if i == r {
				deg = floor + 0.001
			}
			for _, k := range m.keys() {
				// A classifier can appear twice with different modifiers; the
				// member under test must not be lifted by its sibling.
				if old, ok := v.Degrees[k]; !ok || i == r || old > deg {
					v.Degrees[k] = deg
				}
			}
			v.Confidence[m.Classifier] = 1
		}
		for i := range c.Excludes {
			for _, k := range c.Excludes[i].keys() {
				if _, ok := v.Degrees[k]; !ok {
					v.Degrees[k] = 0
				}
			}
		}
		if d := c.Evaluate(v).Degree; d > best {
			best, key = d, req.key()
		}
	}
	return best, key
}
