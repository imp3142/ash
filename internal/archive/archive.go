// Package archive turns what arrives with a ticket -- pt-stalk archives or
// directories -- into the collection directories the rest of ASH reads.
//
// An archive is untrusted input from a customer's machine, so unpacking is
// defensive: every member must land inside the destination, links and device
// files are skipped rather than created, and size limits stop a decompression
// bomb before it fills the disk. Archives are unpacked once into a cache keyed
// by their content, so analysing the same ticket twice does not unpack twice.
package archive

import (
	"archive/tar"
	"archive/zip"
	"compress/bzip2"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"ash/internal/extract"
)

// Limits bound what one archive may unpack to.
type Limits struct {
	MaxBytes   int64 // total uncompressed size
	MaxFile    int64 // any single member
	MaxEntries int
}

// DefaultLimits suit pt-stalk captures, which are tens to hundreds of megabytes
// uncompressed; a raw sample series is the largest member.
var DefaultLimits = Limits{MaxBytes: 20 << 30, MaxFile: 8 << 30, MaxEntries: 200000}

// Capture is one pt-stalk collection found in an input.
type Capture struct {
	// Dir is where the collection's files are.
	Dir string
	// Source is the input it came from: the archive, or the directory given.
	Source string
	// Name identifies the capture to a reader: the archive or directory name,
	// plus the path inside it when one input holds several captures.
	Name string
	// Ticket is the ticket identifier the input's name carries, if any.
	Ticket string
	// Service is the MySQL service a PMM capture is about; a pmm-dump yields
	// one capture per MySQL service it holds. Empty for pt-stalk.
	Service string
}

// IsArchive reports whether a path names a supported archive.
func IsArchive(p string) bool {
	_, ok := kindOf(p)
	return ok
}

func kindOf(p string) (string, bool) {
	l := strings.ToLower(p)
	for _, k := range []string{".tar.gz", ".tgz", ".tar.bz2", ".tbz2", ".tar", ".zip"} {
		if strings.HasSuffix(l, k) {
			return k, true
		}
	}
	return "", false
}

// stripArchiveSuffix removes the archive extension from a file name.
func stripArchiveSuffix(name string) string {
	if k, ok := kindOf(name); ok {
		return name[:len(name)-len(k)]
	}
	return name
}

// ticketRe matches a ticket identifier at the start of a name: CS0036004 in
// "CS0036004_for-percona-collection-1.tar.gz", or PS-1234 in "PS-1234-node2".
// Letters then at least four digits, so a hostname or a date is not mistaken
// for one.
var ticketRe = regexp.MustCompile(`^([A-Za-z]{2,10}-?[0-9]{4,})(?:[_\-. ]|$)`)

// TicketFromName extracts a ticket identifier from an archive or directory
// name, or returns "" when the name does not start with one.
func TicketFromName(name string) string {
	base := stripArchiveSuffix(filepath.Base(filepath.Clean(name)))
	if m := ticketRe.FindStringSubmatch(base); m != nil {
		return strings.ToUpper(m[1])
	}
	return ""
}

// Resolve turns inputs -- archives or directories -- into captures. Archives
// are unpacked under cache. A directory that is not itself a collection is
// searched a few levels down, because captures are often filed one level
// below a ticket folder.
func Resolve(inputs []string, cache string, lim Limits) ([]Capture, error) {
	var out []Capture
	for _, in := range inputs {
		st, err := os.Stat(in)
		if err != nil {
			return nil, err
		}
		root, label := in, filepath.Base(filepath.Clean(in))
		if !st.IsDir() {
			if !IsArchive(in) {
				return nil, fmt.Errorf("%s: not a directory or a supported archive (.tar.gz, .tgz, .tar.bz2, .tar, .zip)", in)
			}
			root, err = Unpack(in, cache, lim)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", in, err)
			}
			label = stripArchiveSuffix(label)
		}
		dirs, err := FindCollections(root, searchDepth)
		if err != nil {
			return nil, err
		}
		if len(dirs) == 0 {
			return nil, fmt.Errorf("%s: no capture inside (no pt-stalk YYYY_MM_DD_HH_MM_SS-* files, "+
				"no pt-summary.out or pt-mysql-summary.out, no pmm-dump within %d levels)", in, searchDepth)
		}
		ticket := TicketFromName(in)
		for _, d := range dirs {
			name := label
			if rel, err := filepath.Rel(root, d); err == nil && rel != "." && len(dirs) > 1 {
				name = label + "/" + filepath.ToSlash(rel)
			}
			if !extract.IsPMMDump(d) {
				out = append(out, Capture{Dir: d, Source: in, Name: name, Ticket: ticket})
				continue
			}
			services, err := extract.PMMServices(d)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", in, err)
			}
			if len(services) == 0 {
				return nil, fmt.Errorf("%s: %s", in, extract.PMMWhyNoMySQL(d))
			}
			for _, sv := range services {
				n := name
				if len(services) > 1 {
					n = name + "/" + sv.Name
				}
				out = append(out, Capture{Dir: d, Source: in, Name: n, Ticket: ticket, Service: sv.Name})
			}
		}
	}
	return out, nil
}

// searchDepth bounds how far below an input a capture is looked for. Archives
// made with tar from / carry the whole path, tmp/pt/collected/<host>/, so it
// is deeper than a person would file one.
const searchDepth = 6

// iterationFile matches the prefix pt-stalk puts on every per-iteration file.
var iterationFile = regexp.MustCompile(`^\d{4}_\d{2}_\d{2}_\d{2}_\d{2}_\d{2}-`)

// summaryFiles mark a pt-summary / pt-mysql-summary capture: no iterations,
// one snapshot, with pt-mysql-summary's raw samples in samples/.
var summaryFiles = map[string]bool{"pt-summary.out": true, "pt-mysql-summary.out": true}

// LooksLikeCollection reports whether dir directly holds a capture: pt-stalk
// iteration files, pt-summary / pt-mysql-summary output, or a pmm-dump.
func LooksLikeCollection(dir string) bool {
	if extract.IsPMMDump(dir) {
		return true
	}
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer f.Close()
	names, _ := f.Readdirnames(256)
	for _, n := range names {
		if iterationFile.MatchString(n) || summaryFiles[n] {
			return true
		}
	}
	return false
}

// FindCollections returns the collection directories at or below root, at
// most depth levels down. A collection's own subdirectories are not searched.
func FindCollections(root string, depth int) ([]string, error) {
	if LooksLikeCollection(root) {
		return []string{root}, nil
	}
	if depth == 0 {
		return nil, nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		sub, err := FindCollections(filepath.Join(root, e.Name()), depth-1)
		if err != nil {
			return nil, err
		}
		out = append(out, sub...)
	}
	sort.Strings(out)
	return out, nil
}

// Unpack extracts an archive into a directory under cache named after the
// archive's content hash, and returns that directory. An archive already
// unpacked there is not unpacked again.
func Unpack(file, cache string, lim Limits) (string, error) {
	sum, err := hashFile(file)
	if err != nil {
		return "", err
	}
	dest := filepath.Join(cache, sum[:16])
	done := filepath.Join(dest, ".ash-unpacked")
	if _, err := os.Stat(done); err == nil {
		return dest, nil
	}
	// A previous attempt that did not finish leaves a partial tree; start over.
	if err := os.RemoveAll(dest); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return "", err
	}
	kind, _ := kindOf(file)
	switch kind {
	case ".zip":
		err = unzip(file, dest, lim)
	default:
		err = untar(file, kind, dest, lim)
	}
	if err != nil {
		os.RemoveAll(dest)
		return "", err
	}
	return dest, os.WriteFile(done, []byte(file+"\n"), 0o644)
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ErrUnsafe reports a member that would land outside the destination.
var ErrUnsafe = errors.New("unsafe path in archive")

// target maps an archive member name to a path inside dest, refusing absolute
// paths and anything that climbs out with "..".
func target(dest, name string) (string, error) {
	clean := path.Clean(strings.ReplaceAll(name, "\\", "/"))
	if clean == "." {
		return "", nil
	}
	if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") || filepath.VolumeName(clean) != "" {
		return "", fmt.Errorf("%w: %q", ErrUnsafe, name)
	}
	p := filepath.Join(dest, filepath.FromSlash(clean))
	if !strings.HasPrefix(p, filepath.Clean(dest)+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q", ErrUnsafe, name)
	}
	return p, nil
}

type budget struct {
	lim     Limits
	total   int64
	entries int
}

func (b *budget) entry() error {
	b.entries++
	if b.entries > b.lim.MaxEntries {
		return fmt.Errorf("more than %d entries: refusing to unpack further", b.lim.MaxEntries)
	}
	return nil
}

// write copies one member, enforcing the size limits on what is actually
// read rather than on the header's claim.
func (b *budget) write(p string, r io.Reader, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode.Perm()&0o644|0o600)
	if err != nil {
		return err
	}
	limit := b.lim.MaxFile
	if left := b.lim.MaxBytes - b.total; left < limit {
		limit = left
	}
	n, err := io.Copy(f, io.LimitReader(r, limit+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	b.total += n
	if n > limit {
		return fmt.Errorf("%s: exceeds the size limit (%d bytes per file, %d in total)", filepath.Base(p), b.lim.MaxFile, b.lim.MaxBytes)
	}
	return nil
}

func untar(file, kind, dest string, lim Limits) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader = f
	switch kind {
	case ".tar.gz", ".tgz":
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer gz.Close()
		r = gz
	case ".tar.bz2", ".tbz2":
		r = bzip2.NewReader(f)
	}
	tr := tar.NewReader(r)
	b := &budget{lim: lim}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := b.entry(); err != nil {
			return err
		}
		p, err := target(dest, h.Name)
		if err != nil {
			return err
		}
		if p == "" {
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := b.write(p, tr, fs.FileMode(h.Mode)); err != nil {
				return err
			}
		default:
			// Links, devices and fifos are not needed to read a capture, and a
			// link is how an archive escapes its directory.
		}
	}
}

func unzip(file, dest string, lim Limits) error {
	zr, err := zip.OpenReader(file)
	if err != nil {
		return err
	}
	defer zr.Close()
	b := &budget{lim: lim}
	for _, zf := range zr.File {
		if err := b.entry(); err != nil {
			return err
		}
		p, err := target(dest, zf.Name)
		if err != nil {
			return err
		}
		if p == "" {
			continue
		}
		mode := zf.Mode()
		switch {
		case mode.IsDir():
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
		case mode.IsRegular():
			rc, err := zf.Open()
			if err != nil {
				return err
			}
			err = b.write(p, rc, mode)
			rc.Close()
			if err != nil {
				return err
			}
		}
	}
	return nil
}
