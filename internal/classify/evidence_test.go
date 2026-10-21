package classify_test

import (
	"testing"

	"ash/internal/classify"
)

// Evidence must agree with the verdict it explains: a band that held
// somewhere has windows, the windows lie inside the series, a value read by
// max is marked where it was read, and the stored series stays bounded.
func TestEvidenceAgreesWithTheVerdict(t *testing.T) {
	e, reg, _ := load(t) // generic: any collection will do
	checked := 0
	for _, c := range reg.All() {
		ev := e.Explain(c)
		if len(ev.Series) > classify.MaxEvidencePoints {
			t.Errorf("%s: %d points kept, more than %d", c.Name, len(ev.Series), classify.MaxEvidencePoints)
		}
		if !ev.Applicable || ev.Unknown || len(ev.Series) < 2 {
			continue
		}
		last := ev.Series[len(ev.Series)-1].I
		for _, g := range ev.Groups {
			for _, m := range g.Modifiers {
				if (len(m.Windows) > 0) != (m.Held > 0) {
					t.Errorf("%s.%s: %d windows but held in %.2f of samples", c.Name, m.Name, len(m.Windows), m.Held)
				}
				for _, w := range m.Windows {
					if w.From.I > w.To.I || w.To.I > last || w.Peak.I < w.From.I || w.Peak.I > w.To.I {
						t.Errorf("%s.%s: window %d–%d (peak %d) outside 0–%d", c.Name, m.Name, w.From.I, w.To.I, w.Peak.I, last)
					}
				}
				checked++
			}
			if g.Type == "bands" && g.Of == "max" && g.Value != nil {
				found := false
				for _, mk := range g.Marks {
					found = found || (mk.Label == "max" && mk.At.V == *g.Value)
				}
				if !found {
					t.Errorf("%s.%s: max of %v is not marked", c.Name, g.Name, *g.Value)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no modifier evidence was checked")
	}
}
