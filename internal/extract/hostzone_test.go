package extract

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// File-name prefixes are dated in the captured host's zone, read from a TS
// marker, not in the zone of the machine running ASH.
func TestHostZoneFromTSMarker(t *testing.T) {
	dir := t.TempDir()
	// 1686296794 is 07:46:34 UTC; the host's clock read 09:46:34 (UTC+2).
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("2023_06_09_09_46_32-meminfo", "TS 1686296794.805352622 2023-06-09 09:46:34\nMemTotal: 1 kB\n")
	write("2023_06_09_09_46_32-hostname", "db1\n")
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, off := time.Date(2023, 6, 9, 0, 0, 0, 0, c.Zone).Zone()
	if off != 2*3600 {
		t.Fatalf("host offset = %d s, want 7200", off)
	}
	want := time.Date(2023, 6, 9, 7, 46, 32, 0, time.UTC)
	for _, f := range c.Files {
		if !f.Time.Equal(want) {
			t.Errorf("%s dated %v, want %v", f.Rel, f.Time.UTC(), want)
		}
	}
	// A western zone, and one on a half hour.
	for _, tc := range []struct {
		wall string
		off  int
	}{{"2023-06-09 02:46:34", -5 * 3600}, {"2023-06-09 13:16:34", 5*3600 + 1800}} {
		write("x-meminfo", "TS 1686296794.8 "+tc.wall+"\n")
		if got, ok := tsOffset(filepath.Join(dir, "x-meminfo")); !ok || got != tc.off {
			t.Errorf("%s: offset %d (%v), want %d", tc.wall, got, ok, tc.off)
		}
	}
}
