package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ash/internal/action"
	"ash/internal/archive"
	"ash/internal/cluster"
	"ash/internal/extract"
	"ash/internal/selection"
)

// A ticket arrives with one or more attachments -- pt-stalk captures,
// pmm-dumps, error logs; archives, directories or files; one per node or one
// per moment -- and ASH analyses them as one problem. Each goes through
// stages #1 and #2 on its own; stage #3 reads them together (see combine),
// and the attachment each cluster and each of its members came from is
// recorded so a reply can say "on node 2, with the crash from the error log".

// unpackDir is where archives are unpacked: -unpack-dir, else the user's
// cache directory. Archives are unpacked once per content hash.
func unpackDir(o *options) string {
	if o.unpackDir != "" {
		return o.unpackDir
	}
	if d, err := os.UserCacheDir(); err == nil {
		return filepath.Join(d, "ash", "unpacked")
	}
	return filepath.Join(os.TempDir(), "ash-unpacked")
}

// resolveInputs turns the command line's inputs, or -dir when there are none,
// into captures.
func resolveInputs(o *options, args []string) ([]archive.Capture, error) {
	caps, notes, err := resolveWithNotes(o, args)
	printNotes(notes)
	return caps, err
}

// resolveWithNotes resolves the inputs and says what was set aside on the
// way: archives that could not be read, attachments that were there twice.
func resolveWithNotes(o *options, args []string) ([]archive.Capture, []string, error) {
	inputs := args
	if len(inputs) == 0 {
		inputs = []string{o.dir}
	}
	return archive.ResolveWithNotes(inputs, unpackDir(o), archive.DefaultLimits)
}

func printNotes(notes []string) {
	for _, n := range notes {
		fmt.Fprintf(os.Stderr, "ashx: note: %s\n", n)
	}
}

// captureResult is one capture of a problem, analysed.
type captureResult struct {
	archive.Capture
	p *problem
}

// analyseInputs runs stages #1 to #3 over every capture the inputs hold and
// combines them into one problem.
func analyseInputs(o *options, args []string) (*problem, error) {
	caps, notes, err := resolveWithNotes(o, args)
	if err != nil {
		return nil, err
	}
	printNotes(notes)
	p, err := analyseCaptures(o, caps)
	if err != nil {
		return nil, err
	}
	p.notes = append(notes, p.notes...)
	return p, nil
}

// empty reports whether none of the problem's attachments holds anything to
// read. A pmm-dump keeps its data in VictoriaMetrics chunks rather than
// files, so it counts by being a dump.
func (p *problem) empty() bool {
	colls := []*extract.Collection{p.coll}
	for _, r := range p.captures {
		colls = append(colls, r.p.coll)
	}
	for _, c := range colls {
		if c != nil && (len(c.Files) > 0 || c.IsPMM()) {
			return false
		}
	}
	return true
}

func analyseCaptures(o *options, caps []archive.Capture) (*problem, error) {
	var results []captureResult
	for _, c := range caps {
		if len(caps) > 1 {
			fmt.Fprintf(os.Stderr, "analysing %s...\n", c.Name)
		}
		p, err := analyse(o, c.Dir, c.Service)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.Name, err)
		}
		results = append(results, captureResult{c, p})
	}
	results, twice := dropRepeats(results)
	out := combine(results[0].p.clusters, results)
	out.notes = append(out.notes, twice...)
	return out, nil
}

// dropRepeats sets aside a capture that is another one again: the same kind,
// from the same host, over the same span to the second. A ticket folder often
// holds an archive and the directory it was unpacked into, and counting the
// capture twice would show a shape "on two attachments" that one host showed
// once. Only captures that name their host and their time are compared.
func dropRepeats(rs []captureResult) ([]captureResult, []string) {
	type key struct {
		kind, host, service string
		from, to            int64
	}
	seen := map[key]string{}
	var out []captureResult
	var notes []string
	for _, r := range rs {
		host := strings.ToLower(hostOf(r.p))
		if host == "" || r.p.coll == nil {
			out = append(out, r)
			continue
		}
		sp := r.p.coll.Span()
		if sp.From.IsZero() || sp.To.IsZero() {
			out = append(out, r)
			continue
		}
		k := key{r.Kind, host, r.Service, sp.From.Unix(), sp.To.Unix()}
		if first, ok := seen[k]; ok {
			notes = append(notes, fmt.Sprintf("%s is the same capture as %s (same host, same span); read once", r.Name, first))
			continue
		}
		seen[k] = r.Name
		out = append(out, r)
	}
	return out, notes
}

// combine merges analysed captures into one problem. With one capture it is
// that capture's analysis; with several:
//
//   - cluster memberships come from cluster.Combine: each capture as a base,
//     completed with what captures of other kinds decided and it could not
//     (an error log's crash, a dump's saturation), never mixed with another
//     capture of its own kind or with one that names a different host; each cluster at its best combination, and
//     clusterFrom records that combination's base;
//   - the classifier vector, the resolver and the stage #1/#2 detail come from
//     the primary capture, the one with the most cluster mass above zero --
//     they are what a reader drills into, and they cannot be merged;
//   - caveats and obvious actions are pooled, an action carrying the capture
//     it fired in.
func combine(clusters *cluster.Registry, rs []captureResult) *problem {
	p := rs[0].p
	p.captures = rs
	p.label = rs[0].Name
	for _, r := range rs {
		if p.ticket == "" {
			p.ticket = r.Ticket
		}
	}
	if len(rs) == 1 {
		return p
	}

	primary := rs[0]
	bestMass := -1.0
	for _, r := range rs {
		m := 0.0
		for _, ms := range r.p.memberships {
			m += ms.Degree
		}
		if m > bestMass {
			bestMass, primary = m, r
		}
	}
	out := *primary.p
	out.captures = rs
	out.label = fmt.Sprintf("%d attachments", len(rs))
	out.ticket = p.ticket

	var atts []cluster.Attachment
	for _, r := range rs {
		atts = append(atts, cluster.Attachment{Name: r.Name, Kind: r.Kind, Host: hostOf(r.p),
			Vector: cluster.Vector{Degrees: r.p.degrees, Confidence: r.p.conf}})
	}
	out.combined = cluster.Combine(clusters, atts)
	out.memberships = out.combined.Memberships
	out.clusterFrom = map[string]string{}
	for name, k := range out.combined.Best {
		out.clusterFrom[name] = suppliedBy(clusters, out.combined, rs, name, k.Base)
	}

	seen := map[string]bool{}
	out.caveats = nil
	for _, r := range rs {
		for _, c := range r.p.caveats {
			if !seen[c] {
				seen[c] = true
				out.caveats = append(out.caveats, c)
			}
		}
	}
	out.caveats = append(out.caveats, timeline(rs)...)

	byName := map[string]*action.Result{}
	var order []string
	for _, r := range rs {
		for _, a := range r.p.actions {
			cp := *a
			cp.Capture = r.Name
			cur, ok := byName[a.Name]
			switch {
			case !ok:
				byName[a.Name] = &cp
				order = append(order, a.Name)
			case cp.Fired && !cur.Fired, cp.Fired == cur.Fired && cp.Degree > cur.Degree:
				byName[a.Name] = &cp
			}
		}
	}
	out.actions = nil
	for _, n := range order {
		out.actions = append(out.actions, byName[n])
	}
	action.Sort(out.actions)
	return &out
}

// suppliedBy names the attachments a cluster's members were read from. A
// combination is named after its base, but when every member came from
// another attachment -- a slow log completing a pt-stalk capture -- that
// attachment is where the cluster was seen, and saying the base would send
// the reader to the wrong file.
func suppliedBy(reg *cluster.Registry, comb *cluster.Combined, rs []captureResult, name string, base int) string {
	c, ok := reg.Get(name)
	if !ok {
		return rs[base].Name
	}
	// Only members some attachment decided count: an undecided one is
	// "supplied" by the base only in the sense that nobody had it.
	vec := comb.Best[name].Vector
	decided := func(cls string) bool {
		_, ok := vec.Confidence[cls]
		return ok
	}
	seen := map[int]bool{}
	var order []int
	for _, m := range c.Members {
		if !decided(m.Classifier) {
			continue
		}
		j := comb.Supplier(name, m.Classifier)
		if j < 0 || seen[j] {
			continue
		}
		seen[j] = true
		order = append(order, j)
	}
	if len(order) == 0 {
		return rs[base].Name
	}
	names := make([]string, len(order))
	for i, j := range order {
		names[i] = rs[j].Name
	}
	return strings.Join(names, " + ")
}

// selectionInput is what stage #4 needs from a problem.
func (p *problem) selectionInput() selection.Input {
	in := selection.Input{
		Memberships:    p.memberships,
		Degrees:        p.degrees,
		QualityCaveats: p.caveats,
		Exclude:        p.ticket,
	}
	if len(p.captures) > 1 {
		for _, r := range p.captures {
			in.Captures = append(in.Captures, selection.CaptureInput{
				Name: r.Name, Degrees: r.p.degrees, Memberships: r.p.memberships,
			})
		}
	}
	return in
}

// describe names the problem's inputs for a header line.
func (p *problem) describe() string {
	if len(p.captures) <= 1 {
		if len(p.captures) == 1 && p.captures[0].Source != p.captures[0].Dir {
			return p.captures[0].Source
		}
		return p.dir
	}
	var names []string
	for _, r := range p.captures {
		names = append(names, r.Name)
	}
	return fmt.Sprintf("%d captures: %s", len(p.captures), strings.Join(names, ", "))
}

// captureNames lists the capture names when there are several, for the brief.
func (p *problem) captureNames() []string {
	if len(p.captures) <= 1 {
		return nil
	}
	var out []string
	for _, a := range p.attachments() {
		out = append(out, a.describe())
	}
	return out
}

// describe names an attachment for the brief: what it is and when it looked.
func (a attachmentOut) describe() string {
	kind := strings.ReplaceAll(a.Kind, "-", " ")
	if a.From == "" {
		return fmt.Sprintf("%s (%s)", a.Name, kind)
	}
	zone := " UTC"
	if !a.Zoned {
		zone = ", the host's clock"
	}
	f := func(s string) string { return strings.TrimSuffix(strings.Replace(s, "T", " ", 1), "Z") }
	return fmt.Sprintf("%s (%s, %s to %s%s)", a.Name, kind, f(a.From), f(a.To), zone)
}

// timeline says how a ticket's attachments sit in time against each other,
// where that limits what they can show together: an attachment with no date,
// a kernel log that starts at a boot after the others end, a capture taken
// before or after the window in which the slow queries piled up. Times are
// compared on the host's wall clock, the one every attachment can be read
// against.
func timeline(rs []captureResult) []string {
	type placed struct {
		name     string
		from, to time.Time
	}
	var on []placed
	var out []string
	for _, r := range rs {
		c := r.p.coll
		if c == nil {
			continue
		}
		if c.Undated() {
			out = append(out, fmt.Sprintf("%s holds no dated line: what it shows is real, but it cannot be placed in time against the other attachments", r.Name))
			continue
		}
		if from, to, ok := c.WallSpan(); ok {
			on = append(on, placed{r.Name, from, to})
		}
	}
	for _, r := range rs {
		c := r.p.coll
		if c == nil || !c.DmesgFromBoot() {
			continue
		}
		boot, _, ok := c.WallSpan()
		if !ok {
			continue
		}
		var before []string
		for _, p := range on {
			if p.name != r.Name && !p.to.After(boot) {
				before = append(before, fmt.Sprintf("%s (ends %s)", p.name, at(p.to, boot)))
			}
		}
		if len(before) > 0 {
			out = append(out, fmt.Sprintf("%s starts at a kernel boot at %s, host clock, after %s: the host restarted after that, and its kernel log cannot show what happened before the boot",
				r.Name, boot.Format("2006-01-02 15:04:05"), strings.Join(before, ", ")))
		}
	}
	for _, r := range rs {
		c := r.p.coll
		if c == nil {
			continue
		}
		wf, wt, ok := c.SlowWindow()
		if !ok {
			continue
		}
		var parts []string
		for _, p := range on {
			if p.name == r.Name {
				continue
			}
			span := fmt.Sprintf("%s (%s–%s)", p.name, at(p.from, wf), at(p.to, p.from))
			switch {
			case !p.to.After(wf):
				parts = append(parts, span+" "+distance(wf.Sub(p.to))+" before it")
			case !p.from.Before(wt):
				parts = append(parts, span+" "+distance(p.from.Sub(wt))+" after it")
			default:
				parts = append(parts, span+" during it")
			}
		}
		if len(parts) > 0 {
			out = append(out, fmt.Sprintf("the slow queries piled up between %s and %s, host clock (%s); against that window: %s. Only what was captured during it shows the incident itself",
				wf.Format("2006-01-02 15:04"), at(wt, wf), r.Name, strings.Join(parts, "; ")))
		}
	}
	return out
}

// at writes a time as a clock reading, with its date when it is not on the
// same day as ref.
func at(t, ref time.Time) string {
	if t.Year() == ref.Year() && t.YearDay() == ref.YearDay() {
		return t.Format("15:04")
	}
	return t.Format("2006-01-02 15:04")
}

// distance says how far apart two moments are, roughly.
func distance(d time.Duration) string {
	switch {
	case d < 2*time.Hour:
		return fmt.Sprintf("%.0f min", d.Minutes())
	case d < 48*time.Hour:
		return fmt.Sprintf("%.0f h", d.Hours())
	}
	return fmt.Sprintf("%.0f days", d.Hours()/24)
}
