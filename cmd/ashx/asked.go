package main

import (
	"fmt"
	"strconv"
	"strings"

	"ash/internal/brief"
	"ash/internal/classify"
	"ash/internal/cluster"
	"ash/internal/relevance"
)

// A reply answers what was asked. Stage #3 ranks the shapes a server shows by
// how strongly they hold, and stage #2 grades every classifier there is; the
// customer wrote about one thing. This file puts the two side by side: which
// shapes and which readings are about the customer's subject, what each
// attachment says on them -- including "evaluated, and it does not hold",
// which is half of every assessment -- and, for a ticket with several hosts,
// where each shape was seen and where it was not.

// hostOf names the server a capture is about: what the capture itself says
// (pt-stalk's hostname file, the server's hostname variable, a dump's node),
// never its file name. Empty when it does not say.
func hostOf(p *problem) string {
	if p == nil {
		return ""
	}
	if n := p.coll.PMMNode(); n != "" {
		return n
	}
	if p.res == nil {
		return ""
	}
	for _, sel := range []string{"collection.hostname", "mysql.var.hostname", "mysql.summary.hostname"} {
		vals, err := p.res.Resolve(sel)
		if err != nil || len(vals) == 0 || vals[0].Missing {
			continue
		}
		if s := strings.TrimSpace(vals[0].Str); s != "" {
			return s
		}
	}
	return ""
}

// captureLabels names each capture for a reader: its host and kind when the
// host is known ("db1 (pt-stalk)"), its attachment name otherwise, and the
// attachment name added wherever two would read the same.
func captureLabels(rs []captureResult) []string {
	out := make([]string, len(rs))
	count := map[string]int{}
	for i, r := range rs {
		out[i] = r.Name
		if h := hostOf(r.p); h != "" {
			out[i] = fmt.Sprintf("%s (%s)", h, r.Kind)
		}
		count[out[i]]++
	}
	for i, r := range rs {
		if count[out[i]] > 1 && out[i] != r.Name {
			out[i] += " " + r.Name
		}
	}
	return out
}

// seenPerCapture says how strongly each capture, read on its own, shows each
// cluster. Nil for a single capture.
func (p *problem) seenPerCapture() map[string][]brief.Presence {
	if len(p.captures) < 2 {
		return nil
	}
	labels := captureLabels(p.captures)
	out := map[string][]brief.Presence{}
	for i, r := range p.captures {
		for _, m := range r.p.memberships {
			out[m.Cluster] = append(out[m.Cluster], brief.Presence{
				Attachment: labels[i], Degree: m.Degree, Evaluated: m.Support > 0,
			})
		}
	}
	return out
}

// maxAsked bounds each list: the best few say what the subject is, and a
// long tail of weak lexical matches would bury them.
const maxAsked = 12

// askedAbout ranks the problem's shapes and readings against the customer's
// text. Nil when there is no text or nothing bears on it.
func (p *problem) askedAbout(text string) *brief.Asked {
	if strings.TrimSpace(text) == "" || p.clusters == nil {
		return nil
	}
	out := &brief.Asked{}
	degree := map[string]float64{}
	evaluated := map[string]bool{}
	for _, m := range p.memberships {
		degree[m.Cluster] = m.Degree
		evaluated[m.Cluster] = m.Support > 0
	}
	for _, h := range clusterIndex(p.clusters).Rank(text) {
		c, ok := p.clusters.Get(h.Name)
		if !ok || strings.HasSuffix(h.Name, ".healthy") {
			continue
		}
		out.Shapes = append(out.Shapes, brief.AskedShape{
			Cluster: h.Name, Title: c.Title, Degree: degree[h.Name],
			Evaluated: evaluated[h.Name], Terms: h.Terms,
		})
		if len(out.Shapes) == maxAsked {
			break
		}
	}
	if p.ce != nil && p.ce.Reg != nil {
		caps := p.captures
		labels := captureLabels(caps)
		if len(caps) == 0 {
			caps, labels = []captureResult{{p: p}}, []string{""}
		}
		for _, h := range classifierIndex(p.ce.Reg).Rank(text) {
			c, ok := p.ce.Reg.Get(h.Name)
			if !ok {
				continue
			}
			v := brief.AskedReading{Classifier: h.Name, Title: c.Title, Unit: c.Unit, Terms: h.Terms}
			for i, r := range caps {
				if s := reading(r.p.results, h.Name); s != "" {
					v.Readings = append(v.Readings, brief.Reading{Attachment: labels[i], Verdict: s})
				}
			}
			if len(v.Readings) == 0 {
				continue
			}
			out.Readings = append(out.Readings, v)
			if len(out.Readings) == maxAsked {
				break
			}
		}
	}
	if len(out.Shapes) == 0 && len(out.Readings) == 0 {
		return nil
	}
	return out
}

// reading is one classifier's verdict on one capture, with the value it
// judged: "moderate, intermittently (103)". Empty when the capture could not
// decide it.
func reading(results []*classify.Result, name string) string {
	for _, r := range results {
		if r.Name != name {
			continue
		}
		if !r.Applicable || r.Unknown {
			return ""
		}
		s := r.Label()
		for _, g := range r.Groups {
			if g.Value != nil {
				s += " (" + strconv.FormatFloat(*g.Value, 'g', 4, 64) + ")"
				break
			}
		}
		return s
	}
	return ""
}

func clusterIndex(reg *cluster.Registry) *relevance.Index {
	var docs []relevance.Doc
	for _, c := range reg.All() {
		docs = append(docs, relevance.Doc{Name: c.Name,
			Head: c.Title + " " + strings.Join(c.Tags, " "), Body: c.Doc})
	}
	return relevance.NewIndex(docs)
}

func classifierIndex(reg *classify.Registry) *relevance.Index {
	var docs []relevance.Doc
	for _, c := range reg.All() {
		docs = append(docs, relevance.Doc{Name: c.Name,
			Head: c.Title + " " + strings.Join(c.Tags, " "), Body: c.Doc})
	}
	return relevance.NewIndex(docs)
}
