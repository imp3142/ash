package main

import (
	"fmt"
	"net/http"
	"time"

	"ash/internal/classify"
	"ash/internal/explain"
	"ash/internal/selection"
	"ash/internal/store"
)

// handleExplain is why one cluster matched a collection under analysis: each
// member, how much it counted, and the classifier evidence behind it.
func (s *server) handleExplain(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	a, _, err := s.analysis(q.Get("dir"), false)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	x, err := a.p.explainCluster(q.Get("cluster"))
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, x)
}

// handleTicketExplain is the same for a stored ticket: the membership is
// recomputed from the stored vectors, and the evidence is the one stored with
// the capture in which the cluster was strongest.
func (s *server) handleTicketExplain(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	st, _, err := s.openHistory(q.Get("db"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	defer st.Close()
	o := s.base
	clusters, err := loadClusters(&o)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	name := q.Get("cluster")
	c, ok := clusters.Get(name)
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Errorf("no cluster %q", name))
		return
	}
	vecs, err := st.TicketVectors(q.Get("ticket"))
	if err != nil || len(vecs) == 0 {
		writeError(w, http.StatusNotFound, fmt.Errorf("no stored ticket %q", q.Get("ticket")))
		return
	}
	// Each member's evidence is the one stored with the run that supplied it
	// in the combination the cluster was read from.
	comb := selection.CombineRuns(clusters, vecs)
	evCache := map[int64]map[string]*classify.Evidence{}
	recorded := false
	evidenceOf := func(run int64) map[string]*classify.Evidence {
		if evs, ok := evCache[run]; ok {
			return evs
		}
		evs, err := st.Evidence(run)
		if err != nil {
			evs = nil
		}
		recorded = recorded || evs != nil
		evCache[run] = evs
		return evs
	}
	for _, m := range comb.Memberships {
		if m.Cluster != name {
			continue
		}
		run := func(cls string) *store.RunVector {
			if j := comb.Supplier(name, cls); j >= 0 {
				return vecs[j]
			}
			return vecs[0]
		}
		x := explain.Explain(m, c, func(cls string) *classify.Evidence { return evidenceOf(run(cls).RunID)[cls] })
		if len(vecs) > 1 {
			x.Capture = selection.CaptureLabel(vecs[comb.Best[name].Base])
			for i := range x.Members {
				r := run(x.Members[i].Classifier)
				x.Members[i].From, x.Members[i].FromKind = selection.CaptureLabel(r), r.Kind
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"explanation": x, "evidence_recorded": recorded})
		return
	}
	writeError(w, http.StatusNotFound, fmt.Errorf("cluster %q was not evaluated for this ticket", name))
}

// attachmentOut is one attachment of a ticket for the web interface: what
// kind it is and the stretch of time it observed, so the page can line the
// attachments up on one time axis.
type attachmentOut struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
	// Zoned is false when the times are a wall clock of unknown zone.
	Zoned bool `json:"zoned"`
}

func newAttachmentOut(name, kind string, from, to time.Time, zoned bool) attachmentOut {
	a := attachmentOut{Name: name, Kind: kind, Zoned: zoned}
	if !from.IsZero() {
		a.From = from.Format(time.RFC3339)
	}
	if !to.IsZero() {
		a.To = to.Format(time.RFC3339)
	}
	return a
}

// attachments lists the problem's attachments.
func (p *problem) attachments() []attachmentOut {
	if len(p.captures) == 0 && p.coll != nil {
		sp := p.coll.Span()
		return []attachmentOut{newAttachmentOut(p.dir, p.coll.Kind(), sp.From, sp.To, sp.Zoned)}
	}
	var out []attachmentOut
	for _, r := range p.captures {
		if r.p.coll == nil {
			continue
		}
		sp := r.p.coll.Span()
		out = append(out, newAttachmentOut(r.Name, r.p.coll.Kind(), sp.From, sp.To, sp.Zoned))
	}
	return out
}
