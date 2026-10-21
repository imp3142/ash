package cluster

import (
	"math"
	"sort"
)

// Similarity is the cosine of two classifier profiles over the modifiers both
// collections actually decided, together with the coverage that comparison
// rests on.
//
// Restricting to the intersection matters. A modifier missing from one side
// was never established there, and scoring it as a zero would manufacture a
// disagreement -- so it is left out of the cosine and counted against the
// coverage instead.
func Similarity(a, b map[string]float64) (cosine, coverage float64) {
	var dot, na, nb float64
	shared := 0
	for k, av := range a {
		bv, ok := b[k]
		if !ok {
			continue
		}
		shared++
		dot += av * bv
		na += av * av
		nb += bv * bv
	}
	union := len(a) + len(b) - shared
	if union > 0 {
		coverage = float64(shared) / float64(union)
	}
	// Two all-zero profiles have the same shape but carry no information;
	// calling that a perfect match would be misleading.
	if na == 0 || nb == 0 {
		return 0, coverage
	}
	return clamp01(dot / (math.Sqrt(na) * math.Sqrt(nb))), coverage
}

// Explain picks the modifiers that most support and most undermine a
// comparison, so a proposed precedent can be checked by eye.
func Explain(a, b map[string]float64, n int) (agree, differ []string) {
	type kv struct {
		k string
		v float64
	}
	var same, diff []kv
	for k, av := range a {
		bv, ok := b[k]
		if !ok {
			continue
		}
		d := math.Abs(av - bv)
		switch {
		case av > 0.5 && bv > 0.5:
			same = append(same, kv{k, math.Min(av, bv)})
		case d > 0.5:
			diff = append(diff, kv{k, d})
		}
	}
	sort.SliceStable(same, func(i, j int) bool { return same[i].v > same[j].v })
	sort.SliceStable(diff, func(i, j int) bool { return diff[i].v > diff[j].v })
	for i := 0; i < len(same) && i < n; i++ {
		agree = append(agree, same[i].k)
	}
	for i := 0; i < len(diff) && i < n; i++ {
		differ = append(differ, diff[i].k)
	}
	return agree, differ
}
