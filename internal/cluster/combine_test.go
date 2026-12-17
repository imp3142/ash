package cluster_test

import (
	"math"
	"testing"

	"ash/internal/cluster"
)

func combineRegistry(t *testing.T) *cluster.Registry {
	t.Helper()
	reg := cluster.NewRegistry()
	pack := `{"pack": "t", "clusters": [
		{"name": "cluster.cpu_and_io", "title": "both", "members": [
			{"classifier": "cpu", "modifier": "high", "required": true},
			{"classifier": "io", "modifier": "slow", "required": true}]},
		{"name": "cluster.stall_on_io", "title": "stall", "members": [
			{"classifier": "io", "modifier": "slow", "required": true},
			{"classifier": "log", "modifier": "semaphore", "required": true}]}]}`
	if err := reg.LoadPack("t.json", []byte(pack)); err != nil {
		t.Fatal(err)
	}
	return reg
}

func attVec(kv ...any) cluster.Vector {
	v := cluster.Vector{Degrees: map[string]float64{}, Confidence: map[string]float64{}}
	for i := 0; i < len(kv); i += 2 {
		k := kv[i].(string)
		v.Degrees[k] = kv[i+1].(float64)
		c := k[:len(k)-len(k[attLastDot(k):])]
		v.Confidence[c] = 1
	}
	return v
}

func attLastDot(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '.' {
			return i
		}
	}
	return len(s)
}

func combinedDegree(c *cluster.Combined, name string) float64 {
	for _, m := range c.Memberships {
		if m.Cluster == name {
			return m.Degree
		}
	}
	return math.NaN()
}

// Two captures of one kind are never stitched together: node 1's CPU and
// node 2's storage are not one problem.
func TestSameKindIsNotMixed(t *testing.T) {
	c := cluster.Combine(combineRegistry(t), []cluster.Attachment{
		{Name: "node1", Kind: "pt-stalk", Vector: attVec("cpu.high", 1.0, "io.slow", 0.0)},
		{Name: "node2", Kind: "pt-stalk", Vector: attVec("cpu.high", 0.0, "io.slow", 1.0)},
	})
	if d := combinedDegree(c, "cluster.cpu_and_io"); d != 0 {
		t.Errorf("cpu_and_io = %v, want 0: neither node showed both", d)
	}
}

// An error log completes a capture with what only it can see, and the
// explanation knows which attachment supplied what.
func TestOtherKindsComplete(t *testing.T) {
	c := cluster.Combine(combineRegistry(t), []cluster.Attachment{
		{Name: "node1", Kind: "pt-stalk", Vector: attVec("cpu.high", 0.0, "io.slow", 1.0)},
		{Name: "error.log", Kind: "error-log", Vector: attVec("log.semaphore", 1.0)},
	})
	if d := combinedDegree(c, "cluster.stall_on_io"); d != 1 {
		t.Fatalf("stall_on_io = %v, want 1", d)
	}
	if got := c.Supplier("cluster.stall_on_io", "log"); got != 1 {
		t.Errorf("log supplied by %d, want the error log (1)", got)
	}
	if got := c.Supplier("cluster.stall_on_io", "io"); got != 0 {
		t.Errorf("io supplied by %d, want node1 (0)", got)
	}
}

// With two nodes and one log, the log may complete either node, but the
// nodes still do not complete each other.
func TestOnePerKind(t *testing.T) {
	c := cluster.Combine(combineRegistry(t), []cluster.Attachment{
		{Name: "node1", Kind: "pt-stalk", Vector: attVec("cpu.high", 1.0, "io.slow", 0.0)},
		{Name: "node2", Kind: "pt-stalk", Vector: attVec("cpu.high", 0.0, "io.slow", 1.0)},
		{Name: "error.log", Kind: "error-log", Vector: attVec("log.semaphore", 1.0)},
	})
	if d := combinedDegree(c, "cluster.stall_on_io"); d != 1 {
		t.Errorf("stall_on_io = %v, want 1 (node2 + log)", d)
	}
	if got := c.Attachments[c.Best["cluster.stall_on_io"].Base].Name; got != "node2" && got != "error.log" {
		t.Errorf("stall_on_io based on %s", got)
	}
	if d := combinedDegree(c, "cluster.cpu_and_io"); d != 0 {
		t.Errorf("cpu_and_io = %v, want 0", d)
	}
}

// A dump of another node does not complete this node's capture: the hosts
// are named and differ. An attachment that names no host still may.
func TestOtherHostsDoNotComplete(t *testing.T) {
	atts := []cluster.Attachment{
		{Name: "node1", Kind: "pt-stalk", Host: "db1", Vector: attVec("cpu.high", 0.0, "io.slow", 1.0)},
		{Name: "dump/db4-mysql", Kind: "pmm-dump", Host: "db4-mysql", Vector: attVec("log.semaphore", 1.0)},
	}
	if d := combinedDegree(cluster.Combine(combineRegistry(t), atts), "cluster.stall_on_io"); d == 1 {
		t.Errorf("stall_on_io = %v: db1's storage was completed with db4's dump", d)
	}
	atts[1].Host = "db1-mysql"
	if d := combinedDegree(cluster.Combine(combineRegistry(t), atts), "cluster.stall_on_io"); d != 1 {
		t.Errorf("stall_on_io = %v, want 1: the dump is of the same host", d)
	}
	atts[1].Host = ""
	if d := combinedDegree(cluster.Combine(combineRegistry(t), atts), "cluster.stall_on_io"); d != 1 {
		t.Errorf("stall_on_io = %v, want 1: an attachment naming no host completes any", d)
	}
}

func TestSameHost(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"db1", "db1", true}, {"db1", "DB1.example.com", true}, {"db1", "db1-mysql", true},
		{"db1", "db10", false}, {"db1", "db2", false}, {"", "db2", true},
	} {
		if got := cluster.SameHost(c.a, c.b); got != c.want {
			t.Errorf("SameHost(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
