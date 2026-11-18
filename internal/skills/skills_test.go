package skills

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFrontMatter(t *testing.T) {
	meta, body := frontMatter("---\nname: galera-sst\ndescription: >\n  Diagnose a node\n  that fails SST.\nlicense: \"MIT\"\n---\n# Body\ntext\n")
	if meta["name"] != "galera-sst" || meta["description"] != "Diagnose a node that fails SST." || meta["license"] != "MIT" {
		t.Fatalf("meta = %#v", meta)
	}
	if body != "# Body\ntext\n" {
		t.Fatalf("body = %q", body)
	}
}

func TestLoadAndTools(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "io", Filename), "---\nname: io-triage\ndescription: Read iostat.\n---\nLook at await.\n")
	write(t, filepath.Join(root, "io", "ref", "queries.sql"), "SELECT 1;")
	write(t, filepath.Join(root, "bad", Filename), "no front matter")
	write(t, filepath.Join(root, "off", Filename), "---\nname: off\ndescription: Disabled.\n---\n")

	set, err := Load([]string{root, filepath.Join(root, "missing")}, []string{"off"})
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Skills) != 3 {
		t.Fatalf("skills = %d", len(set.Skills))
	}
	en := set.Enabled()
	if len(en) != 1 || en[0].Name != "io-triage" {
		t.Fatalf("enabled = %+v", en)
	}
	if !strings.Contains(set.Catalogue(), "io-triage: Read iostat.") {
		t.Fatal(set.Catalogue())
	}
	tools := set.Tools(nil)
	out, err := tools[0].Call(context.Background(), json.RawMessage(`{"name":"io-triage"}`))
	if err != nil || !strings.Contains(out, "Look at await.") || !strings.Contains(out, "ref/queries.sql") {
		t.Fatalf("load: %q %v", out, err)
	}
	if _, err := tools[0].Call(context.Background(), json.RawMessage(`{"name":"off"}`)); err == nil {
		t.Fatal("a disabled skill loaded")
	}
	out, err = tools[1].Call(context.Background(), json.RawMessage(`{"name":"io-triage","path":"ref/queries.sql"}`))
	if err != nil || out != "SELECT 1;" {
		t.Fatalf("read: %q %v", out, err)
	}
	for _, p := range []string{"../off/SKILL.md", "/etc/passwd", ".."} {
		if _, err := tools[1].Call(context.Background(), json.RawMessage(`{"name":"io-triage","path":"`+p+`"}`)); err == nil {
			t.Fatalf("read %q escaped the skill", p)
		}
	}
}

func TestParseGitHub(t *testing.T) {
	for in, want := range map[string]string{
		"percona/support-skills":                                    "percona/support-skills",
		"percona/support-skills/mysql/galera@v2":                    "percona/support-skills/mysql/galera@v2",
		"https://github.com/anthropics/skills":                      "anthropics/skills",
		"https://github.com/anthropics/skills/tree/main/skills/pdf": "anthropics/skills/skills/pdf@main",
		"https://github.com/o/r/blob/dev/x/SKILL.md":                "o/r/x@dev",
	} {
		g, err := ParseGitHub(in)
		if err != nil || g.String() != want {
			t.Errorf("%s: got %s, %v; want %s", in, g, err, want)
		}
	}
	for _, bad := range []string{"justone", "https://gitlab.com/a/b", "a/b/../../etc"} {
		if _, err := ParseGitHub(bad); err == nil {
			t.Errorf("%s parsed", bad)
		}
	}
}

func tarball(t *testing.T, files map[string]string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		tw.WriteHeader(&tar.Header{Name: "o-r-abc123/" + name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.WriteHeader(&tar.Header{Name: "o-r-abc123/skills/a/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func TestInstall(t *testing.T) {
	archive := tarball(t, map[string]string{
		"README.md":               "x",
		"skills/a/SKILL.md":       "---\nname: alpha\ndescription: A.\n---\nbody",
		"skills/a/notes.md":       "n",
		"skills/a/inner/SKILL.md": "---\nname: inner\ndescription: I.\n---\n",
		"skills/b/SKILL.md":       "---\nname: beta\ndescription: B.\n---\n",
		"other/c/SKILL.md":        "---\nname: gamma\ndescription: C.\n---\n",
	})
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Write(archive)
	}))
	defer srv.Close()

	root := t.TempDir()
	g, _ := ParseGitHub("o/r/skills@main")
	got, err := Install(context.Background(), root, g, InstallOptions{APIBase: srv.URL, Token: "-"})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/repos/o/r/tarball/main" {
		t.Fatalf("path %s", gotPath)
	}
	if len(got) != 2 || got[0].Name != "alpha" || got[1].Name != "beta" {
		t.Fatalf("installed %+v", got)
	}
	if got[0].Source == nil || got[0].Source.Path != "skills/a" || got[0].Source.Ref != "main" {
		t.Fatalf("source %+v", got[0].Source)
	}
	if _, err := os.Lstat(filepath.Join(root, "alpha", "link")); err == nil {
		t.Fatal("a symlink was unpacked")
	}
	if _, err := os.Stat(filepath.Join(root, "alpha", "inner", Filename)); err != nil {
		t.Fatal("a nested skill's files were dropped")
	}
	if _, err := Install(context.Background(), root, g, InstallOptions{APIBase: srv.URL, Token: "-"}); err == nil {
		t.Fatal("reinstalled over an existing skill without Replace")
	}
	if _, err := Install(context.Background(), root, g, InstallOptions{APIBase: srv.URL, Token: "-", Replace: true}); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".install-") {
			t.Fatal("staging directory left behind")
		}
	}
}
