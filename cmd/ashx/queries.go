package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"ash/internal/extract"
	"ash/internal/queries"
)

// cmdQueries lists the statements a capture shows, each distinct statement
// (literals removed) once, with where it was seen, how it ran and its flags.
// -all lists the unflagged ones too.
func cmdQueries(o *options) error {
	reg, err := loadRegistry(o)
	if err != nil {
		return err
	}
	c, err := openAttachment(o)
	if err != nil {
		return err
	}
	cat := extract.NewEngine(c, reg).Queries()
	type row struct {
		Fingerprint string   `json:"fingerprint"`
		Flags       []string `json:"flags"`
		Sources     []string `json:"sources"`
		Samples     int      `json:"samples"`
		Applier     int      `json:"applier_samples,omitempty"`
		Snapshots   int      `json:"snapshots"`
		Peak        int      `json:"peak"`
		MaxAgeS     float64  `json:"max_age_s"`
		Slow        int      `json:"slow,omitempty"`
		SlowTimeS   float64  `json:"slow_time_s,omitempty"`
		Summary     string   `json:"summary"`
		Text        string   `json:"text"`
		File        string   `json:"file,omitempty"`
		Line        int      `json:"line,omitempty"`
	}
	var rows []row
	for _, q := range cat.Queries {
		f := cat.Flags(q)
		if len(f) == 0 && !o.all {
			continue
		}
		at := q.Longest
		if at.File == "" {
			at = q.First
		}
		rows = append(rows, row{q.Fingerprint, f, q.Sources(), q.Samples, q.Applier, q.Snapshots, q.Peak,
			q.MaxAge, q.Slow, q.SlowTime, cat.Describe(q), q.Text, at.File, at.Line})
	}
	if o.format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rows)
	}
	fmt.Printf("%d distinct statements; %d of %d running application thread-samples identified, over %d snapshots\n",
		len(cat.Queries), cat.Identified, cat.Active, cat.Snapshots)
	if len(rows) == 0 {
		fmt.Println("no flagged statement (-all lists every one)")
		return nil
	}
	for i, r := range rows {
		fmt.Printf("\n%2d. [%s]\n    %s\n", i+1, strings.Join(r.Flags, " "), r.Summary)
		if r.File != "" {
			fmt.Printf("    %s:%d\n", r.File, r.Line)
		}
	}
	ms := cat.Measures()
	fmt.Println("\nmeasures:")
	for _, k := range sortedKeys(queries.Keys) {
		if m, ok := ms[k]; ok {
			fmt.Printf("  %-24s %g\n", k, m.Value)
		} else {
			fmt.Printf("  %-24s missing\n", k)
		}
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
