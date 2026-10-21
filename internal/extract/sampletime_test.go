package extract

import (
	"testing"
	"time"

	"ash/internal/parse"
)

// A struggling server answers `mysqladmin ext -i1` late: the samples are
// dated by its own Uptime, not by the nominal one-second step.
func TestSamplesAreDatedByUptime(t *testing.T) {
	start := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	f := &File{Time: start}
	blocks := [][]parse.KV{
		{{Key: "Uptime", Value: "1000"}, {Key: "Questions", Value: "10"}},
		{{Key: "Uptime", Value: "1001"}, {Key: "Questions", Value: "20"}},
		{{Key: "Uptime", Value: "1005"}, {Key: "Questions", Value: "30"}}, // four seconds late
	}
	got := sampleTimes(f, blocks)
	if !got[2].Equal(start.Add(5 * time.Second)) {
		t.Errorf("third sample at %v, want 5 s after the start", got[2].Sub(start))
	}
	// A restart inside the file leaves the samples undated rather than wrong.
	blocks[2][0].Value = "3"
	for _, ts := range sampleTimes(f, blocks) {
		if !ts.IsZero() {
			t.Fatalf("dated across a restart: %v", ts)
		}
	}
}
