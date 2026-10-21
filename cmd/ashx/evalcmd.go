package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"text/tabwriter"

	"ash/internal/cluster"
	"ash/internal/eval"
)

// cmdEval replays the hand-labelled tickets against the stored history and
// reports how far clustering and precedent selection agree with the labels.
// With -gate compare it runs once per gate and prints the totals side by
// side, which is how a change to the gate is meant to be judged.
func cmdEval(o *options) error {
	labels, err := eval.Load(o.labels)
	if err != nil {
		return fmt.Errorf("%w (write one with the tickets you have solved: see `ashx help`)", err)
	}
	corpus, err := corpusFor(o)
	if err != nil {
		return err
	}
	if len(corpus) == 0 {
		return fmt.Errorf("no stored runs in %s: store the labelled tickets' captures first", o.db)
	}

	gates := []string{o.gate}
	if strings.EqualFold(o.gate, "compare") {
		gates = []string{string(cluster.GateHard), string(cluster.GateSoft)}
	}
	var reports []*eval.Report
	for _, g := range gates {
		lo := *o
		lo.gate = g
		reg, err := loadClusters(&lo)
		if err != nil {
			return err
		}
		if problems := labels.Check(reg); len(problems) > 0 {
			return fmt.Errorf("%s:\n  %s", o.labels, strings.Join(problems, "\n  "))
		}
		reports = append(reports, eval.Run(reg, labels, corpus, o.selectionOptions()))
	}

	if o.format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if len(reports) == 1 {
			return enc.Encode(reports[0])
		}
		return enc.Encode(reports)
	}
	if len(reports) > 1 {
		return printEvalCompare(reports)
	}
	return printEval(reports[0])
}

func pct(f float64) string {
	if math.IsNaN(f) {
		return "-"
	}
	return fmt.Sprintf("%.0f%%", f*100)
}

func evalTotals(r *eval.Report) []string {
	p := float64(r.TP) / math.Max(1, float64(r.TP+r.FP))
	rc := float64(r.TP) / math.Max(1, float64(r.TP+r.FN))
	if r.TP+r.FP == 0 {
		p = math.NaN()
	}
	if r.TP+r.FN == 0 {
		rc = math.NaN()
	}
	out := []string{
		fmt.Sprintf("clusters:   %d hit, %d missed, %d wrongly matched, %d correctly absent (precision %s, recall %s)",
			r.TP, r.FN, r.FP, r.TN, pct(p), pct(rc)),
	}
	if r.WithPrecedents > 0 {
		out = append(out, fmt.Sprintf("precedents: %d ticket(s) name one; first proposal right %d, any proposal right %d, MRR %.2f",
			r.WithPrecedents, r.HitAt1, r.HitAtK, r.MRR))
	}
	if r.ShouldDecline > 0 {
		out = append(out, fmt.Sprintf("declines:   %d of %d ticket(s) that should decline did", r.Declined, r.ShouldDecline))
	}
	return out
}

func printEval(r *eval.Report) error {
	fmt.Printf("gate %s, cut-off %.0f%%, %d labelled ticket(s)\n\n", r.Gate, r.Options.ClusterCutoff*100, len(r.Tickets))
	for _, t := range r.Tickets {
		if t.Missing {
			fmt.Printf("%s: no stored run -- `ashx store` its captures\n\n", t.Ticket)
			continue
		}
		fmt.Printf("%s", t.Ticket)
		if t.Cause != "" {
			fmt.Printf("  (%s)", t.Cause)
		}
		fmt.Println()
		list := func(label string, names []string) {
			if len(names) == 0 {
				return
			}
			var parts []string
			for _, n := range names {
				if d, ok := t.Degrees[n]; ok {
					parts = append(parts, fmt.Sprintf("%s %.0f%%", n, d*100))
				} else {
					parts = append(parts, n)
				}
			}
			fmt.Printf("  %-9s %s\n", label+":", wrapIndent(strings.Join(parts, ", "), 66, "            "))
		}
		list("hit", t.Hit)
		list("missed", t.Missed)
		list("wrong", t.Wrong)
		list("unjudged", t.Unjudged)
		fmt.Printf("  decision: %s", t.Decision)
		if t.DeclineOK != nil && !*t.DeclineOK {
			fmt.Print("  (should have declined)")
		}
		fmt.Println()
		switch {
		case t.Rank > 0:
			fmt.Printf("  precedent proposed at #%d\n", t.Rank)
		case len(t.Precedents) > 0:
			fmt.Printf("  precedent not proposed (wanted %s; proposed %s)\n",
				strings.Join(t.Precedents, ", "), noneIfEmpty(t.Selected))
		case len(t.Selected) > 0:
			fmt.Printf("  proposed: %s\n", strings.Join(t.Selected, ", "))
		}
		fmt.Println()
	}

	if len(r.Clusters) > 0 {
		w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
		fmt.Fprintln(w, "CLUSTER\tTP\tFN\tFP\tTN\tPRECISION\tRECALL\tSEPARATES")
		for _, c := range r.Clusters {
			sep := "-"
			switch {
			case c.Separable():
				sep = fmt.Sprintf("between %.0f%% and %.0f%%", c.MaxNegative*100, c.MinPositive*100)
			case c.Positives > 0 && c.Negatives > 0:
				sep = "no"
			}
			fmt.Fprintf(w, "%s\t%d\t%d\t%d\t%d\t%s\t%s\t%s\n", c.Cluster, c.TP, c.FN, c.FP, c.TN,
				pct(c.Precision()), pct(c.Recall()), sep)
		}
		if err := w.Flush(); err != nil {
			return err
		}
		fmt.Println()
	}
	for _, l := range evalTotals(r) {
		fmt.Println(l)
	}
	if len(r.Unstored) > 0 {
		fmt.Printf("\nprecedents named but not stored, so they can never be proposed: %s\n", strings.Join(r.Unstored, ", "))
	}
	return nil
}

func printEvalCompare(rs []*eval.Report) error {
	for i, r := range rs {
		if i > 0 {
			fmt.Println()
		}
		fmt.Printf("gate %s, cut-off %.0f%%:\n", r.Gate, r.Options.ClusterCutoff*100)
		for _, l := range evalTotals(r) {
			fmt.Println("  " + l)
		}
	}
	// What changed, per ticket, is what makes the comparison actionable.
	fmt.Println()
	changed := 0
	for i := range rs[0].Tickets {
		a, b := rs[0].Tickets[i], rs[1].Tickets[i]
		if a.Missing {
			continue
		}
		diff := func(label string, x, y []string) {
			if strings.Join(x, ",") != strings.Join(y, ",") {
				fmt.Printf("%s %s: %s -> %s\n", a.Ticket, label, noneIfEmpty(x), noneIfEmpty(y))
				changed++
			}
		}
		diff("hit", a.Hit, b.Hit)
		diff("wrong", a.Wrong, b.Wrong)
		if a.Rank != b.Rank {
			fmt.Printf("%s precedent rank: %d -> %d\n", a.Ticket, a.Rank, b.Rank)
			changed++
		}
		if a.Decision != b.Decision {
			fmt.Printf("%s decision: %s -> %s\n", a.Ticket, a.Decision, b.Decision)
			changed++
		}
	}
	if changed == 0 {
		fmt.Println("no labelled ticket changed between the gates")
	}
	return nil
}

func noneIfEmpty(xs []string) string {
	if len(xs) == 0 {
		return "(none)"
	}
	return strings.Join(xs, ", ")
}
