package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"ash/internal/action"
	"ash/internal/archive"
	"ash/internal/cluster"
	"ash/internal/selection"
)

// A ticket arrives with one or more pt-stalk captures -- archives or
// directories, one per node or one per moment -- and ASH analyses them as one
// problem. Each capture goes through stages #1 to #3 on its own; the problem's
// position in cluster space is their fuzzy union, each cluster at its
// strongest in any capture, and the capture it came from is recorded so a
// reply can say "on node 2".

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
	inputs := args
	if len(inputs) == 0 {
		inputs = []string{o.dir}
	}
	return archive.Resolve(inputs, unpackDir(o), archive.DefaultLimits)
}

// captureResult is one capture of a problem, analysed.
type captureResult struct {
	archive.Capture
	p *problem
}

// analyseInputs runs stages #1 to #3 over every capture the inputs hold and
// combines them into one problem.
func analyseInputs(o *options, args []string) (*problem, error) {
	caps, err := resolveInputs(o, args)
	if err != nil {
		return nil, err
	}
	return analyseCaptures(o, caps)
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
	return combine(results), nil
}

// combine merges analysed captures into one problem. With one capture it is
// that capture's analysis; with several:
//
//   - each cluster membership is the strongest any capture reached, and
//     clusterFrom records which capture that was;
//   - the classifier vector, the resolver and the stage #1/#2 detail come from
//     the primary capture, the one with the most cluster mass above zero --
//     they are what a reader drills into, and they cannot be merged;
//   - caveats and obvious actions are pooled, an action carrying the capture
//     it fired in.
func combine(rs []captureResult) *problem {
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
	out.label = fmt.Sprintf("%d captures", len(rs))
	out.ticket = p.ticket
	out.clusterFrom = map[string]string{}

	best := map[string]cluster.Membership{}
	for _, r := range rs {
		for _, m := range r.p.memberships {
			if cur, ok := best[m.Cluster]; !ok || m.Degree > cur.Degree {
				best[m.Cluster] = m
				out.clusterFrom[m.Cluster] = r.Name
			}
		}
	}
	out.memberships = nil
	for _, m := range best {
		out.memberships = append(out.memberships, m)
	}
	sort.SliceStable(out.memberships, func(i, j int) bool {
		if out.memberships[i].Degree != out.memberships[j].Degree {
			return out.memberships[i].Degree > out.memberships[j].Degree
		}
		return out.memberships[i].Cluster < out.memberships[j].Cluster
	})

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
	for _, r := range p.captures {
		out = append(out, r.Name)
	}
	return out
}
