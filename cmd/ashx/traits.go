package main

import "strings"

// A ticket's traits are the few plain facts an engineer scans a list of
// tickets by: what it runs (PXC, Percona Server), what kind of node it is
// (a replica), what held it back (IO-bound, CPU-bound), whether its storage
// was fast or slow, whether its queries were. They are read off the
// classifier verdicts the ticket stored -- a degree of 0.5 or more -- so
// they need no extra data and mean the same on every ticket. The clusters
// say what went wrong; the traits say what kind of ticket it is.

// trait is one plain fact about a ticket.
type trait struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	// Group puts related traits together on the page: product, topology,
	// bottleneck, storage, queries, state.
	Group string `json:"group"`
	Doc   string `json:"doc"`
	// any holds when one of these "classifier.modifier" degrees reaches
	// the threshold; prefix holds when any verdict of that classifier was
	// stored (the classifier only applies to such servers).
	any    []string
	prefix []string
}

// traitThreshold is the degree a verdict needs for its trait.
const traitThreshold = 0.5

// traits are listed in the order the page shows them.
var traits = []trait{
	{Key: "pxc", Label: "PXC", Group: "product", Doc: "Percona XtraDB Cluster: Galera replication",
		any: []string{"mysql.version_family.percona_xtradb_cluster"}, prefix: []string{"galera.", "wsrep."}},
	{Key: "percona_server", Label: "Percona Server", Group: "product", Doc: "Percona Server for MySQL",
		any: []string{"mysql.version_family.percona_server"}},
	{Key: "mysql", Label: "MySQL", Group: "product", Doc: "MySQL Community or Enterprise",
		any: []string{"mysql.version_family.mysql_community", "mysql.version_family.mysql_enterprise"}},
	{Key: "mariadb", Label: "MariaDB", Group: "product", Doc: "MariaDB",
		any: []string{"mysql.version_family.mariadb"}},

	{Key: "replica", Label: "Replica", Group: "topology", Doc: "the server is an asynchronous replica",
		// Gated on is_replica; replication.* as a whole is not (binlog and
		// GTID verdicts apply to any server).
		prefix: []string{"replication.thread_health.", "replication.lag."}},
	{Key: "replica_behind", Label: "Replica behind", Group: "topology", Doc: "the replica was behind its source",
		any: []string{"replication.behind.behind"}},
	{Key: "large_instance", Label: "Large instance", Group: "topology", Doc: "a large or very large host",
		any: []string{"config.instance_size.large", "config.instance_size.very_large"}},
	{Key: "small_instance", Label: "Small instance", Group: "topology", Doc: "a micro or small host",
		any: []string{"config.instance_size.micro", "config.instance_size.small"}},

	{Key: "cpu_bound", Label: "CPU-bound", Group: "bottleneck", Doc: "CPU was the dominant saturated resource",
		any: []string{"saturation.dominant.cpu"}},
	{Key: "io_bound", Label: "IO-bound", Group: "bottleneck", Doc: "storage was the dominant saturated resource",
		any: []string{"saturation.dominant.storage"}},
	{Key: "memory_bound", Label: "Memory-bound", Group: "bottleneck", Doc: "memory was the dominant saturated resource",
		any: []string{"saturation.dominant.memory"}},
	{Key: "lock_bound", Label: "Lock-bound", Group: "bottleneck", Doc: "lock contention dominated",
		any: []string{"saturation.dominant.locking"}},
	{Key: "connection_bound", Label: "Connection-bound", Group: "bottleneck", Doc: "connections were the limit",
		any: []string{"saturation.dominant.connections"}},
	{Key: "not_saturated", Label: "Not saturated", Group: "bottleneck", Doc: "no resource was saturated",
		any: []string{"saturation.dominant.none_saturated"}},

	{Key: "slow_storage", Label: "Slow storage", Group: "storage", Doc: "slow device service time, poor read or write latency, or slow fsyncs",
		any: []string{"io.service_vs_queueing.slow", "io.read_latency.poor", "io.read_latency.severe",
			"io.write_latency.poor", "io.write_latency.severe", "innodb.observed_fsync_latency.slow",
			"innodb.observed_fsync_latency.very_slow", "innodb.observed_io_latency.poor", "innodb.observed_io_latency.severe"}},
	{Key: "fast_storage", Label: "Fast storage", Group: "storage", Doc: "excellent or good latency as InnoDB or the device saw it",
		any: []string{"innodb.observed_io_latency.excellent", "innodb.observed_io_latency.good",
			"io.read_latency.excellent", "io.write_latency.excellent"}},
	{Key: "network_storage", Label: "Network storage", Group: "storage", Doc: "the data directory is on NFS or other network storage",
		any: []string{"io.datadir_location.network_storage", "io.nfs_storage.present"}},

	{Key: "slow_queries", Label: "Slow queries", Group: "queries", Doc: "slow queries were prevalent, or queries did far more work than needed",
		any: []string{"mysql.slow_query_prevalence.high", "mysql.slow_query_prevalence.dominant",
			"mysql.query_efficiency.inefficient", "mysql.query_efficiency.pathological",
			"slowlog.window.standout", "slowlog.window.sustained"}},
	{Key: "query_pileup", Label: "Query pile-up", Group: "queries", Doc: "queries piled up at once",
		any: []string{"mysql.query_pileup.many", "mysql.query_pileup.severe"}},

	{Key: "healthy", Label: "Healthy", Group: "state", Doc: "nothing wrong found in the data",
		any: []string{"saturation.headline.healthy"}},
	{Key: "incident", Label: "Incident", Group: "state", Doc: "a crash, an OOM kill, I/O errors or a stall",
		any: []string{"saturation.headline.incident_evidence"}},
	{Key: "thin_data", Label: "Thin data", Group: "state", Doc: "the collection could not support a conclusion",
		any: []string{"saturation.headline.insufficient_evidence"}},
}

// traitsOf says which traits a ticket has, from the degrees of its
// captures: a trait any capture shows is the ticket's.
func traitsOf(degrees []map[string]float64) []string {
	var out []string
	for _, t := range traits {
		if t.holds(degrees) {
			out = append(out, t.Key)
		}
	}
	return resolve(out, degrees)
}

// bounds are the bottleneck traits that name a saturated resource.
var bounds = []string{"cpu_bound", "io_bound", "memory_bound", "lock_bound", "connection_bound"}

// resolve settles traits that contradict each other across a ticket's
// attachments. A trait any attachment shows is the ticket's, which is right
// for what a ticket is (PXC, a replica) and wrong for verdicts that exclude
// each other: one node can be IO-bound while an error log beside it is
// "not saturated" only because it measured nothing. What any attachment saw
// go wrong outweighs what another saw as fine.
func resolve(ts []string, degrees []map[string]float64) []string {
	bound := false
	for _, b := range bounds {
		bound = bound || contains(ts, b)
	}
	if bound {
		ts = remove(ts, "not_saturated")
	}
	if bound || contains(ts, "incident") {
		ts = remove(ts, "healthy")
	}
	// Slow storage seen anywhere is the storage verdict that matters.
	if contains(ts, "slow_storage") {
		ts = remove(ts, "fast_storage")
	}
	// PXC is Percona's: saying Percona Server as well adds nothing.
	if contains(ts, "pxc") {
		ts = remove(ts, "percona_server")
	}
	// Thin data is the ticket's only when no attachment had more.
	if contains(ts, "thin_data") {
		for _, d := range degrees {
			if v, ok := d["saturation.headline.insufficient_evidence"]; ok && v < traitThreshold {
				ts = remove(ts, "thin_data")
				break
			}
		}
	}
	return ts
}

func (t trait) holds(degrees []map[string]float64) bool {
	for _, d := range degrees {
		for _, k := range t.any {
			if d[k] >= traitThreshold {
				return true
			}
		}
		for _, p := range t.prefix {
			for k := range d {
				if strings.HasPrefix(k, p) {
					return true
				}
			}
		}
	}
	return false
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func remove(xs []string, x string) []string {
	var out []string
	for _, y := range xs {
		if y != x {
			out = append(out, y)
		}
	}
	return out
}
