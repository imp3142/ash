package expect_test

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"ash/internal/expect"
	"ash/internal/store"
)

// A history of 30 runs: storage saturation always comes with high iowait;
// lock waits and a long history list only together come with purge lag;
// THP is enabled everywhere.
func history() []*store.RunVector {
	var out []*store.RunVector
	for i := range 30 {
		d := map[string]float64{
			"saturation.storage.severe": 0, "cpu.iowait.high": 0, "cpu.iowait.low": 1,
			"locking.waits.many": 0, "innodb.history.long": 0, "innodb.purge.lagging": 0,
			"memory.thp.enabled": 1,
		}
		if i < 12 {
			d["saturation.storage.severe"], d["cpu.iowait.high"], d["cpu.iowait.low"] = 0.9, 0.8, 0
		}
		if i >= 12 && i < 24 {
			d["locking.waits.many"] = 0.9
		}
		if i >= 18 {
			d["innodb.history.long"] = 0.8
		}
		if i >= 18 && i < 24 {
			d["innodb.purge.lagging"] = 0.9
		}
		out = append(out, &store.RunVector{Ticket: fmt.Sprintf("T%02d", i), Degrees: d})
	}
	return out
}

func has(rules []expect.Rule, then string, ifs ...string) bool {
	for _, r := range rules {
		if r.Then == then && strings.Join(r.If, ",") == strings.Join(ifs, ",") {
			return true
		}
	}
	return false
}

func TestMine(t *testing.T) {
	rules, err := expect.Mine(history(), expect.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !has(rules, "cpu.iowait.high", "saturation.storage.severe") {
		t.Errorf("storage saturation => high iowait should be mined: %v", rules)
	}
	// Neither half predicts purge lag; the pair does.
	if !has(rules, "innodb.purge.lagging", "innodb.history.long", "locking.waits.many") {
		t.Errorf("the pair rule should be mined: %v", rules)
	}
	for _, r := range rules {
		if r.Then == "memory.thp.enabled" {
			t.Errorf("a consequent present everywhere cannot be broken and is no rule: %v", r)
		}
		if r.Then == "cpu.iowait.low" && len(r.If) == 1 && r.If[0] == "cpu.iowait.high" {
			t.Errorf("sibling bands of one classifier are not evidence of each other: %v", r)
		}
		if len(r.If) == 2 && (has(rules, r.Then, r.If[0]) || has(rules, r.Then, r.If[1])) {
			t.Errorf("pair rule %v adds nothing to a single-modifier rule", r)
		}
	}
}

func TestMineRefusesThinHistory(t *testing.T) {
	if _, err := expect.Mine(history()[:5], expect.Options{}); err == nil {
		t.Error("five runs are not a history to say \"usually\" from")
	}
}

func TestCheck(t *testing.T) {
	rules, err := expect.Mine(history(), expect.Options{})
	if err != nil {
		t.Fatal(err)
	}
	// Storage saturation without the iowait it always came with.
	vs := expect.Check(rules, map[string]float64{
		"saturation.storage.severe": 0.95, "cpu.iowait.high": 0.05, "cpu.iowait.low": 0.9,
	}, "", expect.Options{})
	if len(vs) != 1 || vs[0].Rule.Then != "cpu.iowait.high" {
		t.Fatalf("want the iowait rule broken, got %v", vs)
	}
	if !strings.Contains(vs[0].String(), "usually comes with cpu.iowait.high") {
		t.Errorf("violation should read as a sentence: %s", vs[0])
	}
	// Undecided is not missing.
	if vs := expect.Check(rules, map[string]float64{"saturation.storage.severe": 0.95}, "", expect.Options{}); len(vs) != 0 {
		t.Errorf("an undecided consequent was reported missing: %v", vs)
	}
	// Borderline is neither present nor missing.
	if vs := expect.Check(rules, map[string]float64{
		"saturation.storage.severe": 0.95, "cpu.iowait.high": 0.35,
	}, "", expect.Options{}); len(vs) != 0 {
		t.Errorf("a consequent at 0.35 is not clearly missing: %v", vs)
	}
}

// Noise must yield no rules. Over hundreds of modifiers a 90% confidence is
// reached by coincidence thousands of times; the significance test and the
// false discovery rate are what keep those out.
func TestMineFindsNothingInNoise(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	var corpus []*store.RunVector
	for i := range 60 {
		d := map[string]float64{}
		for c := range 80 {
			for m := range 3 {
				if r.Float64() < 0.3 {
					d[fmt.Sprintf("c%02d.m%d", c, m)] = 0.9
				} else {
					d[fmt.Sprintf("c%02d.m%d", c, m)] = 0
				}
			}
		}
		corpus = append(corpus, &store.RunVector{Ticket: fmt.Sprint(i), Degrees: d})
	}
	rules, err := expect.Mine(corpus, expect.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) > 0 {
		t.Errorf("%d rule(s) mined from noise, e.g. %v", len(rules), rules[0])
	}
}
