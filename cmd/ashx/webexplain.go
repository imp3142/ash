package main

import (
	"fmt"
	"net/http"

	"ash/internal/classify"
	"ash/internal/explain"
	"ash/internal/selection"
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
	ms, from := ticketMemberships(clusters, vecs)
	var run int64
	for _, v := range vecs {
		if selection.CaptureLabel(v) == from[name] {
			run = v.RunID
		}
	}
	for _, m := range ms {
		if m.Cluster != name {
			continue
		}
		evs, err := st.Evidence(run)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		x := explain.Explain(m, c, func(cls string) *classify.Evidence { return evs[cls] })
		if len(vecs) > 1 {
			x.Capture = from[name]
		}
		writeJSON(w, http.StatusOK, map[string]any{"explanation": x, "evidence_recorded": evs != nil})
		return
	}
	writeError(w, http.StatusNotFound, fmt.Errorf("cluster %q was not evaluated for this ticket", name))
}
