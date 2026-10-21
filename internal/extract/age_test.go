package extract

import (
	"testing"
	"time"

	"ash/internal/parse"
)

// A lock-wait age is the captured host's wall clock minus the DATETIME the
// server recorded, and the answer must not depend on the time zone of the
// machine running ASH. Before the fix, trx_wait_started was read in the
// analyst's zone and compared with the TS marker's epoch, so a 2-minute wait
// on a UTC server read as 2 h 2 min on a CEST laptop.
func TestLockWaitAgeIgnoresTheAnalystsZone(t *testing.T) {
	lines := []string{
		"TS 1686296794.805352622 2023-06-09 07:46:34",
		"*************************** 1. row ***************************",
		"                    trx_id: 4242",
		"               trx_started: 2023-06-09 07:44:33",
		"          trx_wait_started: 2023-06-09 07:44:33",
	}
	saved := time.Local
	defer func() { time.Local = saved }()
	for _, zone := range []*time.Location{time.UTC, time.FixedZone("CEST", 2*3600), time.FixedZone("EST", -5*3600)} {
		time.Local = zone
		recs := parse.Records(lines)
		if len(recs) != 1 {
			t.Fatalf("%d records", len(recs))
		}
		age, ok := recAge(recs[0], "trx_wait_started")
		if !ok || age != 121 {
			t.Errorf("with the analyst in %s: age = %v (ok=%v), want 121 s", zone, age, ok)
		}
	}
}
