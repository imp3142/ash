package archive_test

import (
	"archive/zip"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ash/internal/archive"
)

func writeZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	zw.Close()
	f.Close()
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	b, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A zip written on Windows may separate directories with backslashes; it
// must unpack into the directories, so the capture inside is found.
func TestZipWithBackslashPaths(t *testing.T) {
	dir := t.TempDir()
	arc := filepath.Join(dir, "CS0000001_pt.zip")
	writeZip(t, arc, map[string]string{`pt\collected\db1\2026_01_01_00_00_00-vmstat`: "x"})
	caps, err := archive.Resolve([]string{arc}, filepath.Join(dir, "cache"), archive.DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if len(caps) != 1 || caps[0].Kind != "pt-stalk" || filepath.Base(caps[0].Dir) != "db1" {
		t.Errorf("captures %+v", caps)
	}
}

// Archives whose names say nothing -- an extension stripped or mangled --
// are recognised by their content; a gzipped log is not an archive.
func TestArchivesRecognisedByContent(t *testing.T) {
	dir := t.TempDir()
	z := filepath.Join(dir, "attachment-1")
	writeZip(t, z, map[string]string{"x/2026_01_01_00_00_00-vmstat": "x"})
	tg := filepath.Join(dir, "attachment-2.bin")
	writeTarGz(t, tg, []member{{name: "y/2026_01_01_00_00_00-vmstat", body: "y"}})
	logGz := filepath.Join(dir, "mysqld.log.gz")
	f, _ := os.Create(logGz)
	gw := gzip.NewWriter(f)
	gw.Write([]byte("2026-01-01T00:00:00.000000Z 0 [Note] [MY-010931] [Server] ready for connections\n" +
		"2026-01-01T00:00:05.000000Z 0 [Warning] [MY-010068] [Server] CA certificate is self signed\n"))
	gw.Close()
	f.Close()

	for path, want := range map[string]string{z: ".zip", tg: ".tar.gz", logGz: ""} {
		got, _ := archive.ArchiveKind(path)
		if got != want {
			t.Errorf("%s: kind %q, want %q", filepath.Base(path), got, want)
		}
	}
	caps, err := archive.Resolve([]string{dir}, filepath.Join(dir, "cache"), archive.DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, c := range caps {
		kinds[c.Kind]++
	}
	if kinds["pt-stalk"] != 2 || kinds["error-log"] != 1 {
		t.Errorf("captures %+v", caps)
	}
}

// A ticket system's "all attachments" zip holds copies of the attachments
// given beside it: each is read once, under the name it was given, and one
// note says so. An archive that cannot be read is reported, once.
func TestAttachmentBundleIsReadOnce(t *testing.T) {
	dir := t.TempDir()
	ticket := filepath.Join(dir, "ticket")
	os.Mkdir(ticket, 0o755)
	pt := filepath.Join(ticket, "CS0000002_pt_db1.zip")
	writeZip(t, pt, map[string]string{"pt/db1/2026_01_01_00_00_00-vmstat": "x"})
	logf := filepath.Join(ticket, "CS0000002_mysqld.log")
	os.WriteFile(logf, []byte("2026-01-01T00:00:00.000000Z 0 [Note] [MY-010931] [Server] ready\n2026-01-01T00:00:01.000000Z 0 [Warning] [MY-010068] [Server] w\n"), 0o644)
	bad := filepath.Join(ticket, "CS0000002_broken.zip")
	os.WriteFile(bad, []byte("PK\x03\x04 not really a zip"), 0o644)

	ptBody, _ := os.ReadFile(pt)
	logBody, _ := os.ReadFile(logf)
	writeZip(t, filepath.Join(ticket, "sn_case_attachments.zip"), map[string]string{
		"CS0000002_pt_db1.zip":  string(ptBody),
		"CS0000002_mysqld.log":  string(logBody),
		"CS0000002_broken.zip":  "PK\x03\x04 not really a zip",
		"CS0000002_picture.png": "\x89PNG",
	})

	caps, notes, err := archive.ResolveWithNotes([]string{ticket}, filepath.Join(dir, "cache"), archive.DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if len(caps) != 2 {
		t.Fatalf("%d captures, want the pt-stalk capture and the log once each: %+v", len(caps), caps)
	}
	for _, c := range caps {
		if strings.Contains(c.Name, "sn_case_attachments") {
			t.Errorf("kept the copy inside the bundle: %s", c.Name)
		}
	}
	all := strings.Join(notes, "\n")
	if !strings.Contains(all, "2 attachments in ticket/sn_case_attachments are copies") {
		t.Errorf("notes lack the bundle:\n%s", all)
	}
	if strings.Count(all, "skipped CS0000002_broken.zip") != 1 {
		t.Errorf("the broken archive should be reported once:\n%s", all)
	}
}
