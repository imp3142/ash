package classify_test

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ash/internal/classify"
	"ash/internal/derive"
	"ash/internal/extract"
	"ash/internal/feature"
)

// residualCapture writes a pt-stalk mysqladmin file in which Threads_running
// follows query throughput -- 2 + 0.05 per query/s -- apart from whatever
// extra the caller adds, and classifies it with the shipped packs.
func residualCapture(t *testing.T, extra func(i int) float64) *classify.Result {
	t.Helper()
	dir := t.TempDir()
	var b strings.Builder
	q := 1000000
	for i := range 80 {
		qps := 200 + 150*math.Sin(float64(i)/5) + 50*math.Cos(float64(i)/2.3)
		q += int(qps)
		running := 2 + 0.05*qps + math.Sin(float64(i)*1.7) + extra(i)
		b.WriteString("+---------------+-------+\n| Variable_name | Value |\n+---------------+-------+\n")
		fmt.Fprintf(&b, "| Questions | %d |\n| Threads_running | %d |\n| Uptime | %d |\n", q, int(math.Round(running)), 10000+i)
		b.WriteString("+---------------+-------+\n")
	}
	if err := os.WriteFile(filepath.Join(dir, "2026_01_01_00_00_00-mysqladmin"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join("..", "..")
	feats := feature.NewRegistry()
	loadPacks(t, filepath.Join(root, "features"), func(name string, data []byte) error {
		return feats.LoadPack(name, data)
	})
	cls := classify.NewRegistry()
	loadPacks(t, filepath.Join(root, "classifiers"), func(name string, data []byte) error {
		return cls.LoadPack(name, data)
	})
	c, err := extract.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	e := classify.NewEngine(derive.Install(extract.NewEngine(c, feats)), cls)
	r := result(t, e, cls, "residual.concurrency")
	if r.Unknown {
		t.Fatalf("residual.concurrency: %s", r.Reason)
	}
	return r
}

func TestResidualFindsUnexplainedPileUp(t *testing.T) {
	// Eight samples where threads pile up with no more throughput: queries
	// got slower, not more numerous.
	r := residualCapture(t, func(i int) float64 {
		if i >= 50 && i < 58 {
			return 40
		}
		return 0
	})
	if d := degree(t, r, "excess"); d < 0.9 {
		t.Errorf("excess = %.2f; eight samples 40 threads above the line should be excess", d)
	}
	if d := degree(t, r, "explained"); d < 0.6 {
		t.Errorf("explained = %.2f; outside the pile-up throughput explains concurrency", d)
	}
	g := r.Groups[0]
	if coef := g.Statistics["coef_queries"]; math.Abs(coef-0.05) > 0.01 {
		t.Errorf("slope %.4f threads per query/s; the robust fit should recover 0.05 despite the pile-up", coef)
	}
	if !strings.Contains(strings.Join(g.Evidence, "\n"), "8 of") {
		t.Errorf("evidence should count the eight samples: %v", g.Evidence)
	}
}

func TestResidualQuietWhenWorkloadExplainsIt(t *testing.T) {
	r := residualCapture(t, func(int) float64 { return 0 })
	for _, m := range []string{"excess", "deficit", "drift_up", "drift_down", "unexplained"} {
		if d := degree(t, r, m); d > 0.1 {
			t.Errorf("%s = %.2f on a capture the workload explains", m, d)
		}
	}
}

func TestResidualDrift(t *testing.T) {
	// The same workload holding more threads as the capture goes on.
	r := residualCapture(t, func(i int) float64 { return 0.15 * float64(i) })
	if d := degree(t, r, "drift_up"); d < 0.8 {
		t.Errorf("drift_up = %.2f; twelve extra threads over the capture at constant cost per query", d)
	}
	if d := degree(t, r, "drift_down"); d > 0 {
		t.Errorf("drift_down = %.2f on a rising residual", d)
	}
}
