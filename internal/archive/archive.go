// Package archive turns what arrives with a ticket -- archives, directories
// and files -- into the captures the rest of ASH reads: pt-stalk collections,
// pmm-dumps (one capture per MySQL service) and MySQL error logs.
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
	"bytes"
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

// Capture is one attachment found in an input: a pt-stalk collection, one
// MySQL service of a pmm-dump, or an error log.
type Capture struct {
	// Kind is "pt-stalk", "pmm-dump", "error-log", "slow-log" or "dmesg".
	Kind string
	// Dir is where the collection's files are; for an error log, the file.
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

// ArchiveKind is a file's archive kind, by its name or, when the name says
// nothing, by its content: customers rename attachments, and ticket systems
// strip or mangle extensions ("capture.tar111.zip", "dump" with no
// extension). A gzipped file is an archive only when a tar is inside it --
// a gzipped log is a log.
func ArchiveKind(path string) (string, bool) {
	if k, ok := kindOf(path); ok {
		return k, true
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	switch {
	case bytes.HasPrefix(head, []byte("PK\x03\x04")):
		return ".zip", true
	case isTar(head):
		return ".tar", true
	case bytes.HasPrefix(head, []byte{0x1f, 0x8b}):
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return "", false
		}
		if gz, err := gzip.NewReader(f); err == nil {
			inner := make([]byte, 512)
			m, _ := io.ReadFull(gz, inner)
			if isTar(inner[:m]) {
				return ".tar.gz", true
			}
		}
	case bytes.HasPrefix(head, []byte("BZh")):
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return "", false
		}
		inner := make([]byte, 512)
		m, _ := io.ReadFull(bzip2.NewReader(f), inner)
		if isTar(inner[:m]) {
			return ".tar.bz2", true
		}
	}
	return "", false
}

// isTar reports whether a block is a tar header: "ustar" at offset 257.
func isTar(b []byte) bool {
	return len(b) >= 262 && string(b[257:262]) == "ustar"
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

// Resolve turns inputs -- directories, archives, error logs -- into
// captures. Archives are unpacked under cache. A directory that is not itself
// a collection is searched a few levels down, because captures are often
// filed one level below a ticket folder, and the archives found there are
// unpacked and searched in turn: a ticket folder is usually a pile of the
// archives the customer uploaded, sometimes an archive of archives.
func Resolve(inputs []string, cache string, lim Limits) ([]Capture, error) {
	caps, _, err := ResolveWithNotes(inputs, cache, lim)
	return caps, err
}

// ResolveWithNotes is Resolve, also saying what it set aside: archives in
// the pile that could not be read, and attachments that were there twice.
func ResolveWithNotes(inputs []string, cache string, lim Limits) ([]Capture, []string, error) {
	var out []Capture
	var notes []string
	for _, in := range inputs {
		caps, err := resolveOne(in, in, filepath.Base(filepath.Clean(in)), TicketFromName(in), cache, lim, maxNesting, &notes)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, caps...)
	}
	out, dup := dedupe(out)
	return out, append(dedupeNotes(notes), dup...), nil
}

// dedupeNotes keeps one note per skipped archive: a copy of an unreadable
// archive inside a bundle is skipped for the same reason as the original,
// and saying so twice says nothing.
func dedupeNotes(notes []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, n := range notes {
		if seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	return out
}

// dedupe drops attachments that are there twice. A ticket system's "all
// attachments" zip holds copies of the attachments beside it, and an archive
// unpacks to a directory named by its content, so two copies of one archive
// are one directory; a loose file is identified by its content. Analysing a
// copy would count its findings twice. The copy with the shorter name --
// the one not inside the bundle -- is kept, where the first one was.
func dedupe(caps []Capture) ([]Capture, []string) {
	key := func(c Capture) string {
		id := c.Dir
		if st, err := os.Stat(c.Dir); err == nil && st.Mode().IsRegular() {
			if sum, err := hashFile(c.Dir); err == nil {
				id = "file:" + sum
			}
		}
		return c.Kind + "\x00" + c.Service + "\x00" + id
	}
	first := map[string]int{}
	var out []Capture
	type pair struct{ drop, keep string }
	var drops []pair
	for _, c := range caps {
		k := key(c)
		i, seen := first[k]
		if !seen {
			first[k] = len(out)
			out = append(out, c)
			continue
		}
		keep, drop := out[i], c
		if len(c.Name) < len(keep.Name) {
			keep, drop = c, keep
			out[i] = c
		}
		drops = append(drops, pair{drop.Name, keep.Name})
	}
	// One note per bundle the copies came from, not one per copy.
	byBundle := map[string][]pair{}
	var order []string
	for _, d := range drops {
		b := bundleOf(d.drop, d.keep)
		if _, ok := byBundle[b]; !ok {
			order = append(order, b)
		}
		byBundle[b] = append(byBundle[b], d)
	}
	var notes []string
	for _, b := range order {
		ds := byBundle[b]
		if len(ds) == 1 {
			notes = append(notes, fmt.Sprintf("%s is the same attachment as %s; read once", ds[0].drop, ds[0].keep))
			continue
		}
		notes = append(notes, fmt.Sprintf("%d attachments in %s are copies of attachments given beside it; each read once", len(ds), b))
	}
	return out, notes
}

// bundleOf is the part of a duplicate's name that the original does not
// share: the bundle the copy came in.
func bundleOf(drop, keep string) string {
	d, k := strings.Split(drop, "/"), strings.Split(keep, "/")
	i := 0
	for i < len(d) && i < len(k) && d[i] == k[i] {
		i++
	}
	if i < len(d) {
		return strings.Join(d[:i+1], "/")
	}
	return drop
}

// maxNesting bounds how many archives deep a capture is looked for: a folder
// of archives is one level, an archive of archives two.
const maxNesting = 3

// resolveOne finds the captures in one input. source is the input the person
// gave, label names this part of it, and nest is how many more archive
// levels may be opened.
func resolveOne(path, source, label, ticket, cache string, lim Limits, nest int, notes *[]string) ([]Capture, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if ticket == "" {
		ticket = TicketFromName(path)
	}
	_, isArchive := ArchiveKind(path)
	if !st.IsDir() && !isArchive {
		kind := extract.LogKind(path)
		if kind == "" {
			return nil, fmt.Errorf("%s: not a directory, a supported archive (.tar.gz, .tgz, .tar.bz2, .tar, .zip), "+
				"a MySQL error log, a slow query log or a kernel log (dmesg)", path)
		}
		return []Capture{{Kind: kind, Dir: path, Source: source, Name: label, Ticket: ticket}}, nil
	}
	root := path
	if !st.IsDir() {
		root, err = Unpack(path, cache, lim)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		label = stripArchiveSuffix(label)
	}
	dirs, err := FindCollections(root, searchDepth)
	if err != nil {
		return nil, err
	}
	logs, err := FindLogs(root, dirs, searchDepth)
	if err != nil {
		return nil, err
	}
	var arcs []string
	if nest > 0 {
		if arcs, err = FindArchives(root, dirs, searchDepth); err != nil {
			return nil, err
		}
	}
	many := len(dirs)+len(logs)+len(arcs) > 1
	sub := func(p string) string {
		if rel, err := filepath.Rel(root, p); err == nil && rel != "." && many {
			return label + "/" + filepath.ToSlash(rel)
		}
		return label
	}

	var out []Capture
	for _, d := range dirs {
		name := sub(d)
		if !extract.IsPMMDump(d) {
			out = append(out, Capture{Kind: "pt-stalk", Dir: d, Source: source, Name: name, Ticket: ticketOr(ticket, TicketFromName(d))})
			continue
		}
		services, err := extract.PMMServices(d)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if len(services) == 0 {
			return nil, fmt.Errorf("%s: %s", path, extract.PMMWhyNoMySQL(d))
		}
		for _, sv := range services {
			n := name
			if len(services) > 1 {
				n = name + "/" + sv.Name
			}
			out = append(out, Capture{Kind: "pmm-dump", Dir: d, Source: source, Name: n, Ticket: ticketOr(ticket, TicketFromName(d)), Service: sv.Name})
		}
	}
	for _, l := range logs {
		// A loose log in a ticket folder names its ticket the way the
		// archives beside it do: CS0061688_mysqld.log is CS0061688's.
		out = append(out, Capture{Kind: l.Kind, Dir: l.Path, Source: source, Name: sub(l.Path), Ticket: ticketOr(ticket, TicketFromName(l.Path))})
	}
	// An archive in the pile that cannot be read -- truncated, unsafe, or
	// holding nothing ASH knows -- does not sink the ones that can; it is
	// only an error when nothing at all was found.
	var skipped, skippedArcs []string
	for _, a := range arcs {
		caps, err := resolveOne(a, source, sub(a), ticketOr(ticket, TicketFromName(a)), cache, lim, nest-1, notes)
		if err != nil {
			skipped = append(skipped, err.Error())
			skippedArcs = append(skippedArcs, a)
			continue
		}
		out = append(out, caps...)
	}
	if len(out) == 0 {
		msg := fmt.Sprintf("%s: no capture inside (no pt-stalk YYYY_MM_DD_HH_MM_SS-* files, "+
			"no pt-summary.out or pt-mysql-summary.out, no pmm-dump, no MySQL error log within %d levels", path, searchDepth)
		if len(arcs) > 0 {
			msg += fmt.Sprintf(", nor in the %d archive(s) there", len(arcs))
		}
		msg += ")"
		if len(skipped) > 0 {
			msg += ":\n  " + strings.Join(skipped, "\n  ")
		}
		return nil, errors.New(msg)
	}
	for i, a := range skippedArcs {
		// Named as the ticket names it, not by its place in the unpack
		// cache, and once even when a bundle holds a copy.
		*notes = append(*notes, "skipped "+filepath.Base(a)+": "+strings.TrimPrefix(skipped[i], a+": "))
	}
	return out, nil
}

func ticketOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// FindArchives returns the archives at or below root, at most depth levels
// down, outside the given collections.
func FindArchives(root string, collections []string, depth int) ([]string, error) {
	return findFiles(root, collections, depth, func(p, name string) bool {
		if IsArchive(name) {
			return true
		}
		// A file with no extension it is known by is looked inside.
		if logName.MatchString(name) || knownNotArchive.MatchString(name) {
			return false
		}
		_, ok := ArchiveKind(p)
		return ok
	})
}

// knownNotArchive are file types a ticket folder holds that are never
// archives, so they are not opened to check: screenshots, documents.
var knownNotArchive = regexp.MustCompile(`(?i)\.(png|jpe?g|gif|bmp|pdf|docx?|xlsx?|pptx?|csv|json|html?|md|svg|webp)$`)

// logName is what a log is usually called: mysqld.log, mysql-error.log,
// host.err, error.log.1, slow.log, mysql-slow.log.gz, dmesg.txt,
// kern.log, messages. Only files named like this are opened to check, so an
// archive of thousands of files is not read through.
var logName = regexp.MustCompile(`(?i)(\.err|\.log|\.txt|error|mysqld|slow|dmesg|kern|messages|syslog)[^/]*$`)

// LooksLikeLogName reports whether a file is named like a log, the cheap
// test made before its content is read.
func LooksLikeLogName(name string) bool { return logName.MatchString(name) }

// Log is a log file found among a ticket's attachments, with its kind:
// "error-log", "slow-log" or "dmesg".
type Log struct {
	Path, Kind string
}

// FindLogs returns the logs at or below root, at most depth levels down,
// outside the given collections: the error log pt-stalk tailed into its own
// collection belongs to that collection.
func FindLogs(root string, collections []string, depth int) ([]Log, error) {
	kinds := map[string]string{}
	paths, err := findFiles(root, collections, depth, func(p, name string) bool {
		if !logName.MatchString(name) || IsArchive(name) {
			return false
		}
		k := extract.LogKind(p)
		kinds[p] = k
		return k != ""
	})
	var out []Log
	for _, p := range paths {
		out = append(out, Log{Path: p, Kind: kinds[p]})
	}
	return out, err
}

// findFiles walks root at most depth levels down, outside the collections,
// and returns the regular files keep accepts.
func findFiles(root string, collections []string, depth int, keep func(path, name string) bool) ([]string, error) {
	inside := func(p string) bool {
		for _, c := range collections {
			if p == c || strings.HasPrefix(p, c+string(filepath.Separator)) {
				return true
			}
		}
		return false
	}
	var out []string
	var walk func(dir string, depth int) error
	walk = func(dir string, depth int) error {
		if inside(dir) {
			return nil
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			switch {
			case strings.HasPrefix(e.Name(), "."):
			case e.IsDir():
				if depth > 0 {
					if err := walk(p, depth-1); err != nil {
						return err
					}
				}
			case e.Type().IsRegular() && keep(p, e.Name()):
				out = append(out, p)
			case e.Type()&fs.ModeSymlink != 0:
				// A file linked into a ticket folder counts; a linked
				// directory is not followed, so a loop cannot be.
				if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && keep(p, e.Name()) {
					out = append(out, p)
				}
			}
		}
		return nil
	}
	if err := walk(root, depth); err != nil {
		return nil, err
	}
	sort.Strings(out)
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
	kind, _ := ArchiveKind(file)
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
		// Zips written on Windows may separate directories with
		// backslashes, which would otherwise unpack as one flat file name.
		p, err := target(dest, strings.ReplaceAll(zf.Name, "\\", "/"))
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
