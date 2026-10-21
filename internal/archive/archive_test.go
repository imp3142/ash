package archive_test

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ash/internal/archive"
	"ash/internal/testfixture"
)

type member struct {
	name, body string
	link       string
	typ        byte
}

func writeTarGz(t *testing.T, path string, members []member) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, m := range members {
		typ := m.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		h := &tar.Header{Name: m.name, Mode: 0o644, Size: int64(len(m.body)), Typeflag: typ, Linkname: m.link}
		if typ != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			tw.Write([]byte(m.body))
		}
	}
	tw.Close()
	gz.Close()
	f.Close()
}

func TestTicketFromName(t *testing.T) {
	for name, want := range map[string]string{
		"CS0036004_for-percona-collection-1.tar.gz": "CS0036004",
		"/x/y/cs0048820_sl73ddpmydbp002.tgz":        "CS0048820",
		"PS-1234-node2":                             "PS-1234",
		"for-percona-collection-1":                  "",
		"am-icnlnkt-d002":                           "",
		"2026_09_21_13_23_14":                       "",
		"db01.tar.gz":                               "",
	} {
		if got := archive.TicketFromName(name); got != want {
			t.Errorf("TicketFromName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestResolveArchiveWithTwoCaptures(t *testing.T) {
	dir := t.TempDir()
	arc := filepath.Join(dir, "CS0000042_two-nodes.tar.gz")
	writeTarGz(t, arc, []member{
		{name: "node1/2026_01_01_00_00_00-vmstat", body: "x"},
		{name: "node2/2026_01_01_00_00_00-vmstat", body: "y"},
		{name: "README", body: "not a capture"},
	})
	cache := filepath.Join(dir, "cache")
	caps, err := archive.Resolve([]string{arc}, cache, archive.DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if len(caps) != 2 {
		t.Fatalf("%d captures, want 2: %+v", len(caps), caps)
	}
	if caps[0].Ticket != "CS0000042" || caps[0].Name != "CS0000042_two-nodes/node1" || caps[1].Name != "CS0000042_two-nodes/node2" {
		t.Errorf("captures = %+v", caps)
	}
	// A second resolve reuses the unpacked tree rather than unpacking again.
	marker := filepath.Join(caps[0].Dir, "2026_01_01_00_00_00-vmstat")
	os.WriteFile(marker, []byte("changed"), 0o644)
	again, err := archive.Resolve([]string{arc}, cache, archive.DefaultLimits)
	if err != nil || again[0].Dir != caps[0].Dir {
		t.Fatalf("second resolve: %v %+v", err, again)
	}
	if b, _ := os.ReadFile(marker); string(b) != "changed" {
		t.Error("the archive was unpacked a second time")
	}
}

func TestHostileArchives(t *testing.T) {
	dir := t.TempDir()
	cases := map[string][]member{
		"climb":    {{name: "../escaped", body: "x"}},
		"absolute": {{name: "/tmp/ash-absolute-escape", body: "x"}},
	}
	for name, members := range cases {
		arc := filepath.Join(dir, name+".tar.gz")
		writeTarGz(t, arc, members)
		_, err := archive.Unpack(arc, filepath.Join(dir, "cache"), archive.DefaultLimits)
		if !errors.Is(err, archive.ErrUnsafe) {
			t.Errorf("%s: err = %v, want ErrUnsafe", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "escaped")); err == nil {
		t.Error("a member escaped the destination")
	}

	// Links are skipped, not created: a symlink is how an archive writes
	// through to somewhere else on a later member.
	arc := filepath.Join(dir, "link.tar.gz")
	writeTarGz(t, arc, []member{
		{name: "c/2026_01_01_00_00_00-df", body: "x"},
		{name: "c/evil", link: "/etc", typ: tar.TypeSymlink},
	})
	out, err := archive.Unpack(arc, filepath.Join(dir, "cache"), archive.DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(out, "c", "evil")); err == nil {
		t.Error("a symlink was created")
	}

	// Size limits are enforced on what is read, not on what the header says.
	arc = filepath.Join(dir, "bomb.tar.gz")
	writeTarGz(t, arc, []member{{name: "c/big", body: strings.Repeat("0", 4096)}})
	_, err = archive.Unpack(arc, filepath.Join(dir, "cache2"), archive.Limits{MaxBytes: 1024, MaxFile: 1024, MaxEntries: 10})
	if err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Errorf("oversized member: err = %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "cache2")); len(entries) != 0 {
		t.Error("a failed unpack left a partial tree behind")
	}
}

// The archives that came with the repository, when present.
func TestRealArchive(t *testing.T) {
	arc := filepath.Join("..", "..", "CS0036004_for-percona-collection-1.tar.gz")
	if _, err := os.Stat(arc); err != nil {
		t.Skip("sample archive not present")
	}
	caps, err := archive.Resolve([]string{arc}, t.TempDir(), archive.DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if len(caps) != 1 || caps[0].Ticket != "CS0036004" || !archive.LooksLikeCollection(caps[0].Dir) {
		t.Errorf("captures = %+v", caps)
	}
}

// A pmm-dump is one capture per MySQL service it holds, and a dump holding
// none says why rather than failing deep inside extraction.
func TestResolvePMMDump(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "CS0000077_pmm")
	if err := testfixture.WritePMMDump(dir); err != nil {
		t.Fatal(err)
	}
	caps, err := archive.Resolve([]string{dir}, t.TempDir(), archive.DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if len(caps) != 2 || caps[0].Service != "db1" || caps[1].Service != "db2" ||
		caps[0].Ticket != "CS0000077" || caps[0].Name != "CS0000077_pmm/db1" {
		t.Fatalf("captures = %+v", caps)
	}

	empty := filepath.Join(t.TempDir(), "empty")
	os.MkdirAll(filepath.Join(empty, "vm"), 0o755)
	os.WriteFile(filepath.Join(empty, "meta.json"), []byte("{}"), 0o644)
	os.WriteFile(filepath.Join(empty, "vm", "1-2.bin"), nil, 0o644)
	if _, err := archive.Resolve([]string{empty}, t.TempDir(), archive.DefaultLimits); err == nil ||
		!strings.Contains(err.Error(), "empty") {
		t.Errorf("empty dump: %v", err)
	}
}
