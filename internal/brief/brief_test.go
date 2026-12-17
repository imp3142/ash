package brief_test

import (
	"strings"
	"testing"

	"ash/internal/action"
	"ash/internal/brief"
	"ash/internal/cluster"
	"ash/internal/selection"
)

func registry(t *testing.T) *cluster.Registry {
	t.Helper()
	reg := cluster.NewRegistry()
	// The registry is here only so the brief can look a cluster's doc text
	// up; the memberships below are supplied ready-scored. A member is still
	// required because a cluster with none could never match anything.
	member := []cluster.Member{{Classifier: "saturation.storage", Modifier: "severe", Required: true}}
	for _, c := range []*cluster.Cluster{
		{Name: "cluster.io", Title: "IO bound", Doc: "Storage cannot keep up.", Members: member},
		{Name: "cluster.eol", Title: "Version past end of life", Kind: "context",
			Doc: "No longer receives fixes.", Members: member},
		{Name: "cluster.weak", Title: "Barely there", Members: member},
	} {
		if err := reg.Add(c); err != nil {
			t.Fatal(err)
		}
	}
	return reg
}

func memberships() []cluster.Membership {
	return []cluster.Membership{
		{Cluster: "cluster.io", Title: "IO bound", Degree: 0.8, Confidence: 0.9, Members: []cluster.MemberScore{
			{Key: "saturation.storage.severe|saturation.storage.moderate", Degree: 1, Weight: 1, Required: true, Supported: true},
			{Key: "cpu.iowait.high", Degree: 0.3, Weight: 0.5, Supported: true},
			{Key: "io.blocked_processes.many", Supported: false},
			{Key: "mysql.concurrency.high", Degree: 0, Weight: 0.5, Supported: true},
		}},
		{Cluster: "cluster.eol", Title: "Version past end of life", Degree: 1, Confidence: 1, Context: true},
		{Cluster: "cluster.weak", Title: "Barely there", Degree: 0.28},
	}
}

func build(t *testing.T, sel *selection.Selection) *brief.Brief {
	t.Helper()
	return brief.Build(brief.Input{
		Ticket:      "CS-1",
		Dir:         "coll",
		Memberships: memberships(),
		Clusters:    registry(t),
		Caveats:     []string{"the collection was forced"},
		Selection:   sel,
	})
}

func TestSymptomsAndStandingFactsAreSeparated(t *testing.T) {
	b := build(t, &selection.Selection{
		Decision: selection.Answerable,
		Options:  selection.Options{ClusterCutoff: 0.4},
	})
	if len(b.Symptoms) != 1 || b.Symptoms[0].Cluster != "cluster.io" {
		t.Errorf("symptoms = %+v", b.Symptoms)
	}
	if len(b.Standing) != 1 || b.Standing[0].Cluster != "cluster.eol" {
		t.Errorf("standing = %+v", b.Standing)
	}
	// A standing fact scores 100% whenever it holds; listing it beside the
	// symptoms is what makes a model call an unsupported version the cause.
	md := b.Markdown()
	if strings.Index(md, "cluster.io") > strings.Index(md, "cluster.eol") {
		t.Error("symptoms must come before standing facts")
	}
}

func TestNearMissesAreShownRatherThanRuledOut(t *testing.T) {
	b := build(t, &selection.Selection{Options: selection.Options{ClusterCutoff: 0.4}})
	if len(b.NearMiss) != 1 || b.NearMiss[0].Cluster != "cluster.weak" {
		t.Fatalf("near misses = %+v", b.NearMiss)
	}
	if !strings.Contains(b.Markdown(), "not established") {
		t.Error("the brief must say a near miss is unproven, not disproven")
	}
}

func TestEvidenceAndGapsBothTravel(t *testing.T) {
	b := build(t, &selection.Selection{Options: selection.Options{ClusterCutoff: 0.4}})
	f := b.Symptoms[0]
	// The or-alternatives are collapsed so the key stays readable.
	if f.Evidence[0].Key != "saturation.storage.severe|moderate" {
		t.Errorf("key = %q", f.Evidence[0].Key)
	}
	if !f.Evidence[0].Required {
		t.Error("the required member must be marked as such")
	}
	// A member that scored zero is not evidence and must not be listed as if
	// it were; one that could not be evaluated is a gap and must be.
	for _, e := range f.Evidence {
		if e.Key == "mysql.concurrency.high" {
			t.Error("a zero-degree member is not evidence")
		}
	}
	if len(f.Missing) != 1 || f.Missing[0] != "io.blocked_processes.many" {
		t.Errorf("missing = %v", f.Missing)
	}
	if !strings.Contains(b.Markdown(), "Could not be evaluated") {
		t.Error("the brief must name what it could not measure")
	}
}

func TestCaveatsAreNotRepeated(t *testing.T) {
	// Stage #4 carries the quality caveats forward, so both inputs hold them.
	b := build(t, &selection.Selection{
		Caveats: []string{"the collection was forced", "only one iteration"},
		Options: selection.Options{ClusterCutoff: 0.4},
	})
	if got := strings.Count(b.Markdown(), "the collection was forced"); got != 1 {
		t.Errorf("caveat appears %d times, want once", got)
	}
	if len(b.Caveats) != 2 {
		t.Errorf("caveats = %v", b.Caveats)
	}
}

func TestNoPrecedentsSaysSoInWords(t *testing.T) {
	b := build(t, &selection.Selection{
		Decision: selection.Declined,
		Reasons:  []string{"no tickets have been stored"},
		Options:  selection.Options{ClusterCutoff: 0.4},
	})
	md := b.Markdown()
	if !strings.Contains(md, "**None.**") {
		t.Error("an empty precedent list must be stated, not left blank")
	}
	if !strings.Contains(md, "declined") || !strings.Contains(md, "no tickets have been stored") {
		t.Error("the decision and its reason belong at the top of the brief")
	}
}

func TestPrecedentWithoutAResolutionSaysThat(t *testing.T) {
	b := build(t, &selection.Selection{
		Decision: selection.Answerable,
		Options:  selection.Options{ClusterCutoff: 0.4},
		Selected: []selection.Candidate{
			{Ticket: "OLD-1", Relevance: 0.9, Inclusion: 0.8, Reverse: 0.7,
				Resolution: "raised innodb_io_capacity"},
			{Ticket: "OLD-2", Relevance: 0.5},
		},
	})
	md := b.Markdown()
	if !strings.Contains(md, "raised innodb_io_capacity") {
		t.Error("a recorded resolution is the whole point of a precedent")
	}
	if !strings.Contains(md, "no resolution was recorded") {
		t.Error("a precedent with nothing recorded must say so, not be listed as if it helped")
	}
}

func TestSystemPromptKeepsTheRefusal(t *testing.T) {
	// The ability to decline is the design requirement, so it is worth a
	// test that nobody edits it away by accident.
	for _, want := range []string{"declined", "Do not produce a plausible-sounding answer"} {
		if !strings.Contains(brief.SystemPrompt, want) {
			t.Errorf("the system prompt no longer says %q", want)
		}
	}
}

// Obvious actions do not depend on precedents, so a declined brief still
// carries them -- and only the ones that fired.
func TestObviousActionsSurviveADecline(t *testing.T) {
	b := brief.Build(brief.Input{
		Dir:         "coll",
		Memberships: memberships(),
		Clusters:    registry(t),
		Selection:   &selection.Selection{Decision: selection.Declined, Options: selection.Options{ClusterCutoff: 0.4}},
		Actions: []*action.Result{
			{Name: "action.general_log_on", Title: "The general query log is on", Kind: "violation",
				Severity: "medium", Fired: true, Do: "SET GLOBAL general_log = OFF", Why: "it serialises writes",
				Cost: "online", Evidence: []action.Shown{{Ref: "mysql.var.general_log", Value: "true"}}},
			{Name: "action.thp_enabled", Title: "THP", Kind: "violation", Severity: "medium", Degree: 0.2},
		},
	})
	if len(b.Actions) != 1 {
		t.Fatalf("brief kept %d actions, want only the one that fired", len(b.Actions))
	}
	md := b.Markdown()
	for _, want := range []string{"## Obvious actions", "action.general_log_on", "SET GLOBAL general_log = OFF",
		"- cost: online", "- measured: mysql.var.general_log = true"} {
		if !strings.Contains(md, want) {
			t.Errorf("declined brief is missing %q", want)
		}
	}
	if strings.Contains(md, "action.thp_enabled") {
		t.Error("an action that did not fire reached the brief")
	}
	if !strings.Contains(brief.SystemPrompt, "Obvious actions") {
		t.Error("the stage #5 instructions do not tell the model to report obvious actions")
	}
}

func TestBrevityRules(t *testing.T) {
	for _, level := range []string{"", "normal"} {
		if r, err := brief.BrevityRule(level); err != nil || r != "" {
			t.Errorf("%q: %q %v, want no rule", level, r, err)
		}
	}
	for level, words := range map[string]string{"brief": "250 words", "terse": "120 words"} {
		r, err := brief.BrevityRule(level)
		if err != nil || !strings.Contains(r, words) || !strings.Contains(r, "Every rule above still applies") {
			t.Errorf("%s: %q %v", level, r, err)
		}
	}
	if _, err := brief.BrevityRule("short"); err == nil {
		t.Error("an unknown level must be an error")
	}
}

// What the customer asked about comes before the ranking, with the shapes
// that do not hold said to have been evaluated, and each attachment's own
// reading of a finding beside it.
func TestAskedComesFirst(t *testing.T) {
	ms := memberships()
	b := brief.Build(brief.Input{
		Dir:         "coll",
		TicketText:  "Two nodes are swapping. Is this normal?",
		Memberships: ms,
		Clusters:    registry(t),
		Seen: map[string][]brief.Presence{ms[0].Cluster: {
			{Attachment: "db1 (pt-stalk)", Degree: 0.2, Evaluated: true},
			{Attachment: "db9 (pt-stalk)", Degree: 0.6, Evaluated: true},
			{Attachment: "error.log", Evaluated: false},
		}},
		Asked: &brief.Asked{
			Shapes: []brief.AskedShape{
				{Cluster: "cluster.database_swapping", Title: "Database is swapping", Degree: 0.6, Evaluated: true, Terms: []string{"swapping"}},
				{Cluster: "cluster.oom", Title: "Out of memory", Evaluated: true},
				{Cluster: "cluster.numa", Title: "NUMA imbalance", Degree: 0.2, Evaluated: true},
				{Cluster: "cluster.hugepages", Title: "Huge pages"},
			},
			Readings: []brief.AskedReading{{Classifier: "memory.swap_activity", Title: "Swap Activity", Unit: "pages/s",
				Readings: []brief.Reading{{Attachment: "db9 (pt-stalk)", Verdict: "light (103)"}}}},
		},
	})
	md := b.Markdown()
	asked, found := strings.Index(md, "## On what the customer raised"), strings.Index(md, "## What ASH found")
	if asked < 0 || found < 0 || asked > found {
		t.Fatalf("the customer's subject must come before the findings:\n%s", md)
	}
	for _, want := range []string{
		"Database is swapping: holds at 60%",
		"Out of memory: evaluated, does not hold",
		"NUMA imbalance: 20%, below the 40% cut-off",
		"Huge pages: could not be evaluated",
		"db9 (pt-stalk): light (103)",
		"Each attachment on its own: db9 (pt-stalk) 60%; db1 (pt-stalk) 20%; error.log cannot say.",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("the brief does not say %q", want)
		}
	}
}
