package archive_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ash/internal/archive"
)

const log57 = `2019-01-01T12:00:00.000000Z 0 [Note] InnoDB: Buffer pool(s) load completed
2019-01-01T12:00:01.000000Z 0 [Note] /usr/sbin/mysqld: ready for connections.
2019-01-01T12:05:00.000000Z 0 [Warning] InnoDB: A long semaphore wait:
`

// A ticket's archive holds a pt-stalk capture and the server's error log
// side by side; both are attachments. The log pt-stalk tailed into its own
// collection is part of that collection, not another attachment, and a
// file that merely ends in .log is not an error log.
func TestErrorLogsAreAttachments(t *testing.T) {
	dir := t.TempDir()
	arc := filepath.Join(dir, "CS0000099_incident.tar.gz")
	writeTarGz(t, arc, []member{
		{name: "node1/2026_01_01_00_00_00-vmstat", body: "x"},
		{name: "node1/2026_01_01_00_00_00-log_error", body: log57},
		{name: "logs/mysqld.log", body: log57},
		{name: "logs/install.log", body: "copying files...\ndone\n"},
	})
	caps, err := archive.Resolve([]string{arc}, filepath.Join(dir, "cache"), archive.DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if len(caps) != 2 || caps[0].Kind != "pt-stalk" || caps[1].Kind != "error-log" ||
		caps[1].Name != "CS0000099_incident/logs/mysqld.log" || caps[1].Ticket != "CS0000099" {
		t.Fatalf("captures = %+v", caps)
	}

	// A log given on its own is an attachment too, whatever it is called.
	solo := filepath.Join(dir, "CS0000099_server.txt")
	os.WriteFile(solo, []byte(log57), 0o644)
	caps, err = archive.Resolve([]string{solo}, filepath.Join(dir, "cache"), archive.DefaultLimits)
	if err != nil || len(caps) != 1 || caps[0].Kind != "error-log" || caps[0].Dir != solo {
		t.Fatalf("a lone log: %v %+v", err, caps)
	}
	other := filepath.Join(dir, "notes.txt")
	os.WriteFile(other, []byte("nothing here\n"), 0o644)
	if _, err := archive.Resolve([]string{other}, filepath.Join(dir, "cache"), archive.DefaultLimits); err == nil {
		t.Error("a text file was taken for an attachment")
	}
}

// A ticket folder is usually the pile of archives the customer uploaded --
// sometimes an archive of archives -- and selecting the folder finds what is
// inside them. A broken archive in the pile does not hide the good ones.
func TestFolderOfArchives(t *testing.T) {
	dir := t.TempDir()
	folder := filepath.Join(dir, "CS0000123")
	os.MkdirAll(folder, 0o755)
	writeTarGz(t, filepath.Join(folder, "node1_pt-stalk.tar.gz"), []member{
		{name: "pt/2026_01_01_00_00_00-vmstat", body: "x"},
	})
	inner := filepath.Join(dir, "logs.tar.gz")
	writeTarGz(t, inner, []member{{name: "var/log/mysqld.log", body: log57}})
	innerBody, _ := os.ReadFile(inner)
	writeTarGz(t, filepath.Join(folder, "everything.tar.gz"), []member{
		{name: "upload/logs.tar.gz", body: string(innerBody)},
	})
	os.WriteFile(filepath.Join(folder, "truncated.tar.gz"), []byte{0x1f, 0x8b, 0x08}, 0o644)

	caps, err := archive.Resolve([]string{folder}, filepath.Join(dir, "cache"), archive.DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]string{}
	for _, c := range caps {
		kinds[c.Name] = c.Kind
		if c.Ticket != "CS0000123" || c.Source != folder {
			t.Errorf("%s: ticket %q, source %q", c.Name, c.Ticket, c.Source)
		}
	}
	if len(caps) != 2 || kinds["CS0000123/node1_pt-stalk"] != "pt-stalk" ||
		kinds["CS0000123/everything"] != "error-log" {
		t.Fatalf("captures = %+v", kinds)
	}

	// Nothing usable anywhere: the error says what was tried.
	empty := filepath.Join(dir, "empty")
	os.MkdirAll(empty, 0o755)
	os.WriteFile(filepath.Join(empty, "broken.zip"), []byte("PK"), 0o644)
	_, err = archive.Resolve([]string{empty}, filepath.Join(dir, "cache"), archive.DefaultLimits)
	if err == nil || !strings.Contains(err.Error(), "1 archive(s)") || !strings.Contains(err.Error(), "broken.zip") {
		t.Errorf("empty folder: %v", err)
	}
}
