package skills

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Installing from GitHub: a repository, or a folder in one, is fetched as a
// tarball over the GitHub API and every SKILL.md inside it becomes a skill.
// A private repository (an internal Percona one) needs GITHUB_TOKEN or
// GH_TOKEN in the environment.
//
// What is installed is text an agent will read as instructions. It cannot
// run anything -- ASH has no shell -- and the tools it may steer an agent
// towards are still behind the approval gate, but review a skill before
// enabling it as you would review a runbook.

// Limits on what an install may unpack.
const (
	maxArchive   = 64 << 20
	maxFile      = 8 << 20
	maxTotal     = 64 << 20
	maxFileCount = 4000
)

// GitHubSpec is a parsed install target.
type GitHubSpec struct {
	Owner, Repo string
	// Path is a folder inside the repository; empty is all of it.
	Path string
	// Ref is a branch, tag or commit; empty is the default branch.
	Ref string
}

func (g GitHubSpec) String() string {
	s := g.Owner + "/" + g.Repo
	if g.Path != "" {
		s += "/" + g.Path
	}
	if g.Ref != "" {
		s += "@" + g.Ref
	}
	return s
}

var ghPart = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// ParseGitHub reads an install target in any of the forms people paste:
//
//	owner/repo
//	owner/repo/path/to/skills
//	owner/repo/path@ref
//	https://github.com/owner/repo
//	https://github.com/owner/repo/tree/ref/path/to/skills
func ParseGitHub(s string) (GitHubSpec, error) {
	var g GitHubSpec
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		u, err := url.Parse(s)
		if err != nil || (u.Host != "github.com" && u.Host != "www.github.com") {
			return g, fmt.Errorf("%q is not a github.com address", s)
		}
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) < 2 {
			return g, fmt.Errorf("%q names no repository", s)
		}
		g.Owner, g.Repo = parts[0], strings.TrimSuffix(parts[1], ".git")
		if len(parts) >= 4 && (parts[2] == "tree" || parts[2] == "blob") {
			g.Ref = parts[3]
			g.Path = strings.Join(parts[4:], "/")
		}
	} else {
		s = strings.TrimPrefix(s, "github.com/")
		if at := strings.LastIndex(s, "@"); at >= 0 {
			s, g.Ref = s[:at], s[at+1:]
		}
		parts := strings.Split(strings.Trim(s, "/"), "/")
		if len(parts) < 2 {
			return g, fmt.Errorf("%q: want owner/repo[/path][@ref]", s)
		}
		g.Owner, g.Repo, g.Path = parts[0], parts[1], strings.Join(parts[2:], "/")
	}
	g.Path = strings.TrimSuffix(strings.Trim(g.Path, "/"), "/"+Filename)
	g.Path = strings.TrimSuffix(g.Path, Filename)
	if !ghPart.MatchString(g.Owner) || !ghPart.MatchString(g.Repo) {
		return g, fmt.Errorf("%q is not owner/repo", g.Owner+"/"+g.Repo)
	}
	if g.Ref != "" && strings.ContainsAny(g.Ref, " \t\n?#") {
		return g, fmt.Errorf("ref %q is not a git ref", g.Ref)
	}
	if strings.Contains("/"+g.Path+"/", "/../") {
		return g, fmt.Errorf("path %q leaves the repository", g.Path)
	}
	return g, nil
}

// InstallOptions tune an install.
type InstallOptions struct {
	// Replace overwrites skills of the same name already in the directory.
	Replace bool
	// Client is the HTTP client; nil uses one with a two-minute timeout.
	Client *http.Client
	// APIBase replaces https://api.github.com, for tests.
	APIBase string
	// Token authenticates to GitHub; empty reads GITHUB_TOKEN or GH_TOKEN.
	Token string
}

// Install fetches g and writes each skill it holds into root. It returns
// the skills installed. Nothing is written unless every skill in the
// archive unpacked cleanly.
func Install(ctx context.Context, root string, g GitHubSpec, opt InstallOptions) ([]*Skill, error) {
	client := opt.Client
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	base := opt.APIBase
	if base == "" {
		base = "https://api.github.com"
	}
	u := fmt.Sprintf("%s/repos/%s/%s/tarball", base, g.Owner, g.Repo)
	if g.Ref != "" {
		u += "/" + url.PathEscape(g.Ref)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "ash-skills")
	token := opt.Token
	if token == "" {
		token = os.Getenv("GITHUB_TOKEN")
	}
	if token == "" {
		token = os.Getenv("GH_TOKEN")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching %s: %w", g, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		hint := ""
		if token == "" {
			hint = " (a private repository needs GITHUB_TOKEN)"
		}
		return nil, fmt.Errorf("%s: repository or ref not found%s", g, hint)
	case resp.StatusCode != http.StatusOK:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("%s: GitHub answered %s: %s", g, resp.Status, strings.TrimSpace(string(b)))
	}

	stage, err := os.MkdirTemp(root, ".install-")
	if err != nil {
		if err := os.MkdirAll(root, 0o755); err != nil {
			return nil, err
		}
		if stage, err = os.MkdirTemp(root, ".install-"); err != nil {
			return nil, err
		}
	}
	defer os.RemoveAll(stage)

	dirs, err := unpack(io.LimitReader(resp.Body, maxArchive), stage, g.Path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", g, err)
	}
	if len(dirs) == 0 {
		where := "the repository"
		if g.Path != "" {
			where = g.Path
		}
		return nil, fmt.Errorf("%s: no %s found in %s", g, Filename, where)
	}

	// Read every skill before moving any, so a bad one stops the install.
	type pending struct {
		sk   *Skill
		from string
		rel  string
	}
	var todo []pending
	seen := map[string]bool{}
	for _, rel := range dirs {
		sk := read(filepath.Join(stage, filepath.FromSlash(rel)))
		if rel == "." && strings.HasPrefix(sk.Name, ".install-") {
			// A repository that is itself one skill, with no name in its
			// front matter, is named after the repository.
			sk.Name = strings.ToLower(g.Repo)
			if ValidName(sk.Name) && sk.Description != "" {
				sk.Error = ""
			}
		}
		if sk.Error != "" {
			return nil, fmt.Errorf("%s: skill in %s: %s", g, rel, sk.Error)
		}
		if seen[sk.Name] {
			return nil, fmt.Errorf("%s: two skills are named %s", g, sk.Name)
		}
		seen[sk.Name] = true
		dest := filepath.Join(root, sk.Name)
		if _, err := os.Stat(dest); err == nil && !opt.Replace {
			return nil, fmt.Errorf("skill %s is already installed in %s (replace it to update)", sk.Name, root)
		}
		todo = append(todo, pending{sk, sk.Dir, rel})
	}
	var out []*Skill
	for _, p := range todo {
		dest := filepath.Join(root, p.sk.Name)
		src := Source{Repo: g.Owner + "/" + g.Repo, Path: path.Join(g.Path, p.rel), Ref: g.Ref, InstalledAt: time.Now().UTC()}
		if src.Path == "." {
			src.Path = ""
		}
		b, _ := json.MarshalIndent(src, "", "  ")
		if err := os.WriteFile(filepath.Join(p.from, sourceFile), b, 0o644); err != nil {
			return out, err
		}
		if err := os.RemoveAll(dest); err != nil {
			return out, err
		}
		if err := os.Rename(p.from, dest); err != nil {
			return out, err
		}
		out = append(out, read(dest))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// unpack writes the part of a GitHub tarball under sub into stage, and
// returns the directories (relative to sub) that hold a SKILL.md. GitHub
// wraps everything in one "<owner>-<repo>-<sha>/" folder, which is dropped.
// Links, devices and anything that would land outside stage are skipped.
func unpack(r io.Reader, stage, sub string) ([]string, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("not a gzip tarball: %w", err)
	}
	tr := tar.NewReader(gz)
	prefix := ""
	if sub != "" {
		prefix = strings.Trim(sub, "/") + "/"
	}
	var total int64
	var count int
	var dirs []string
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		name := h.Name
		if i := strings.IndexByte(name, '/'); i >= 0 {
			name = name[i+1:]
		} else {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		if prefix != "" {
			if !strings.HasPrefix(name, prefix) {
				continue
			}
			name = name[len(prefix):]
		}
		clean := path.Clean(name)
		if clean == "." || strings.HasPrefix(clean, "../") || clean == ".." || path.IsAbs(clean) {
			continue
		}
		if h.Size > maxFile {
			continue
		}
		count++
		total += h.Size
		if count > maxFileCount || total > maxTotal {
			return nil, errors.New("the archive is larger than a skill set should be; install a narrower path")
		}
		dest := filepath.Join(stage, filepath.FromSlash(clean))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return nil, err
		}
		_, err = io.Copy(f, io.LimitReader(tr, maxFile))
		f.Close()
		if err != nil {
			return nil, err
		}
		if path.Base(clean) == Filename {
			dirs = append(dirs, path.Dir(clean))
		}
	}
	// A skill nested in another skill's folder belongs to the outer one.
	var top []string
	for _, d := range dirs {
		nested := false
		for _, o := range dirs {
			if o != d && (o == "." || strings.HasPrefix(d, o+"/")) {
				nested = true
				break
			}
		}
		if !nested {
			top = append(top, d)
		}
	}
	sort.Strings(top)
	return top, nil
}
