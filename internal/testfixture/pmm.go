package testfixture

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// WritePMMDump writes a synthetic pmm-dump into dir, in the VictoriaMetrics
// JSON-lines format pmm-dump writes: two MySQL services on two nodes and a
// PostgreSQL service, with
// mysqld_exporter at 1 s, node_exporter at 5 s and variables at 60 s -- the
// mix of resolutions a real PMM export has -- and every series split across
// two chunks.

// PMMStart is the dump's first timestamp, in milliseconds.
const PMMStart = int64(1_784_000_000_000) // ms

type pmmSeries struct {
	labels map[string]string
	step   int64 // ms
	value  func(sec float64) float64
}

func mysqlLabels(name, service, node string, extra ...string) map[string]string {
	l := map[string]string{"__name__": name, "service_name": service, "service_type": "mysql",
		"node_name": node, "agent_type": "mysqld_exporter"}
	for i := 0; i+1 < len(extra); i += 2 {
		l[extra[i]] = extra[i+1]
	}
	return l
}

func nodeLabels(name, node string, extra ...string) map[string]string {
	l := map[string]string{"__name__": name, "node_name": node, "agent_type": "node_exporter"}
	for i := 0; i+1 < len(extra); i += 2 {
		l[extra[i]] = extra[i+1]
	}
	return l
}

func WritePMMDump(dir string) error {
	if err := os.MkdirAll(filepath.Join(dir, "vm"), 0o755); err != nil {
		return err
	}
	os.WriteFile(filepath.Join(dir, "meta.json"), []byte(`{"vm-data-format":"json"}`), 0o644)
	gauge := func(v float64) func(float64) float64 { return func(float64) float64 { return v } }
	counter := func(perSec float64) func(float64) float64 { return func(s float64) float64 { return 1e6 + perSec*s } }
	var all []pmmSeries
	add := func(l map[string]string, step int64, v func(float64) float64) {
		all = append(all, pmmSeries{l, step, v})
	}
	// db1 on n1: the capture under test.
	add(mysqlLabels("mysql_global_status_threads_running", "db1", "n1"), 1000, gauge(4))
	add(mysqlLabels("mysql_global_status_commands_total", "db1", "n1", "command", "select"), 1000, counter(100))
	add(mysqlLabels("mysql_global_variables_max_connections", "db1", "n1"), 60000, gauge(151))
	add(mysqlLabels("mysql_version_info", "db1", "n1", "version", "8.0.36-28", "version_comment", "Percona Server (GPL)"), 60000, gauge(1))
	for _, cpu := range []string{"0", "1"} {
		add(nodeLabels("node_cpu_seconds_total", "n1", "cpu", cpu, "mode", "idle"), 5000, counter(0.7))
		add(nodeLabels("node_cpu_seconds_total", "n1", "cpu", cpu, "mode", "user"), 5000, counter(0.2))
		add(nodeLabels("node_cpu_seconds_total", "n1", "cpu", cpu, "mode", "iowait"), 5000, counter(0.1))
	}
	add(nodeLabels("node_load1", "n1"), 5000, gauge(1.5))
	add(nodeLabels("node_disk_reads_completed_total", "n1", "device", "sda"), 5000, counter(50))
	add(nodeLabels("node_disk_read_time_seconds_total", "n1", "device", "sda"), 5000, counter(0.25))
	add(nodeLabels("node_disk_reads_completed_total", "n1", "device", "dm-0"), 5000, counter(50))
	add(nodeLabels("node_disk_read_time_seconds_total", "n1", "device", "dm-0"), 5000, counter(0.25))
	add(nodeLabels("node_filesystem_avail_bytes", "n1", "mountpoint", "/", "fstype", "xfs"), 5000, gauge(30))
	add(nodeLabels("node_filesystem_size_bytes", "n1", "mountpoint", "/", "fstype", "xfs"), 5000, gauge(100))
	add(nodeLabels("node_filesystem_avail_bytes", "n1", "mountpoint", "/data", "fstype", "xfs"), 5000, gauge(10))
	add(nodeLabels("node_filesystem_size_bytes", "n1", "mountpoint", "/data", "fstype", "xfs"), 5000, gauge(100))
	add(nodeLabels("node_filesystem_avail_bytes", "n1", "mountpoint", "/run", "fstype", "tmpfs"), 5000, gauge(0))
	add(nodeLabels("node_filesystem_size_bytes", "n1", "mountpoint", "/run", "fstype", "tmpfs"), 5000, gauge(100))
	// db2 on n2, and a PostgreSQL service: neither may leak into db1's capture.
	add(mysqlLabels("mysql_global_status_threads_running", "db2", "n2"), 1000, gauge(99))
	add(nodeLabels("node_load1", "n2"), 5000, gauge(50))
	add(map[string]string{"__name__": "pg_up", "service_name": "pg", "service_type": "postgresql", "node_name": "n1"}, 5000, gauge(1))

	for chunk := 0; chunk < 2; chunk++ {
		from, to := PMMStart+int64(chunk)*30000, PMMStart+int64(chunk+1)*30000
		f, err := os.Create(filepath.Join(dir, "vm", strings.Repeat("c", chunk+1)+".bin"))
		if err != nil {
			return err
		}
		gz := gzip.NewWriter(f)
		enc := json.NewEncoder(gz)
		for _, s := range all {
			rec := struct {
				Metric     map[string]string `json:"metric"`
				Values     []float64         `json:"values"`
				Timestamps []int64           `json:"timestamps"`
			}{Metric: s.labels}
			// node_exporter is scraped 400 ms after mysqld_exporter.
			offset := int64(0)
			if s.labels["agent_type"] == "node_exporter" {
				offset = 400
			}
			for ts := from + offset; ts < to; ts += s.step {
				rec.Timestamps = append(rec.Timestamps, ts)
				rec.Values = append(rec.Values, s.value(float64(ts-PMMStart)/1000))
			}
			if len(rec.Values) > 0 {
				enc.Encode(rec)
			}
		}
		if err := gz.Close(); err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	return nil
}
