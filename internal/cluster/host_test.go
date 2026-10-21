package cluster_test

import (
	"os"
	"path/filepath"
	"testing"

	"ash/internal/classify"
	"ash/internal/cluster"
	"ash/internal/derive"
	"ash/internal/extract"
	"ash/internal/feature"
)

// The host pack, checked against two real collections that differ in exactly
// the ways it exists to tell apart: am-icnlnkt-d002 has its datadir on NFS,
// most of RAM in huge pages and no sysstat; abcd is a local NVMe sandbox with
// sysstat. Each skips when its collection is not in the checkout.

func evaluate(t *testing.T, name string) (map[string]float64, map[string]float64) {
	t.Helper()
	root := filepath.Join("..", "..")
	dir := filepath.Join(root, name)
	if _, err := os.Stat(dir); err != nil {
		t.Skipf("collection %s is not in this checkout", name)
	}
	feats := feature.NewRegistry()
	loadDir(t, filepath.Join(root, "features"), feats.LoadPack)
	cls := classify.NewRegistry()
	loadDir(t, filepath.Join(root, "classifiers"), cls.LoadPack)
	clusters := cluster.NewRegistry()
	loadDir(t, filepath.Join(root, "clusters"), clusters.LoadPack)

	c, err := extract.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	ce := classify.NewEngine(derive.Install(extract.NewEngine(c, feats)), cls)
	v := cluster.Vector{Degrees: map[string]float64{}, Confidence: map[string]float64{}}
	for _, r := range ce.EvaluateAll() {
		if !r.Applicable || r.Unknown {
			continue
		}
		v.Confidence[r.Name] = r.Confidence
		for _, g := range r.Groups {
			if g.Unknown {
				continue
			}
			for _, m := range g.Modifiers {
				v.Degrees[r.Name+"."+m.Name] = m.Degree
			}
		}
	}
	memberships := map[string]float64{}
	for _, m := range clusters.EvaluateAll(v) {
		memberships[m.Cluster] = m.Degree
	}
	return v.Degrees, memberships
}

type expect struct {
	key    string
	lo, hi float64
}

func check(t *testing.T, got map[string]float64, want []expect) {
	t.Helper()
	for _, w := range want {
		d, ok := got[w.key]
		switch {
		case !ok && w.lo > 0:
			t.Errorf("%s was not decided, want %.2f..%.2f", w.key, w.lo, w.hi)
		case ok && (d < w.lo || d > w.hi):
			t.Errorf("%s = %.2f, want %.2f..%.2f", w.key, d, w.lo, w.hi)
		}
	}
}

func TestHostPackOnNetworkStorage(t *testing.T) {
	degrees, clusters := evaluate(t, "am-icnlnkt-d002")
	check(t, degrees, []expect{
		// The block layer carries about 1% of what InnoDB moves, and network
		// receive matches InnoDB's reads: the datadir is on NFS.
		{"io.storage_visibility.invisible", 0.9, 1},
		{"io.storage_visibility.over_network", 0.9, 1},
		{"io.datadir_location.network_storage", 0.9, 1},
		// Rebuilt from /proc: no mpstat, and the host is idle.
		{"cpu.usage.low", 0.8, 1},
		{"cpu.iowait.none", 0.9, 1},
		// Two reads in flight at a thousand a second is throughput, not
		// saturation, and the idle local disks must not be read as the
		// database's storage either way.
		{"innodb.observed_io_latency.good", 0.9, 1},
		{"saturation.storage.none", 0.9, 1},
		{"innodb.storage_dependence.storage_bound", 0.9, 1},
		// 88% of RAM in huge pages holding the pool, and swap left from an
		// earlier episode rather than now.
		{"memory.huge_pages.dominant", 0.9, 1},
		{"memory.huge_page_fit.pool_in_huge_pages", 0.9, 1},
		{"memory.pressure_timeline.past_only", 0.7, 1},
		{"net.nic_queue_balance.concentrated", 0.9, 1},
		{"net.retransmission_kind.spurious", 0.9, 1},
		{"incident.host_coverage.sysstat_missing", 0.9, 1},
	})
	check(t, clusters, []expect{
		{"cluster.datadir_on_nfs", 0.9, 1},
		{"cluster.network_storage_read_bound", 0.5, 1},
		{"cluster.hugepage_memory_squeeze", 0.5, 1},
		{"cluster.swap_aftermath", 0.5, 1},
		{"cluster.single_flow_storage_network", 0.9, 1},
		{"cluster.host_blind_spots", 0.9, 1},
		// Shapes read from block devices that do not hold the database.
		{"cluster.slow_device", 0, 0.39},
		{"cluster.io_bound_pileup", 0, 0.39},
	})
}

func TestHostPackOnLocalStorage(t *testing.T) {
	degrees, clusters := evaluate(t, "abcd")
	check(t, degrees, []expect{
		{"io.storage_visibility.visible", 0.9, 1},
		{"io.datadir_location.local_block_device", 0.9, 1},
		{"memory.huge_pages.none", 0.9, 1},
		{"memory.pressure_timeline.never", 0.9, 1},
		{"incident.host_coverage.complete", 0.9, 1},
	})
	check(t, clusters, []expect{
		{"cluster.datadir_on_nfs", 0, 0.01},
		{"cluster.network_storage_read_bound", 0, 0.01},
		{"cluster.hugepage_memory_squeeze", 0, 0.01},
		{"cluster.host_blind_spots", 0, 0.01},
	})
}
