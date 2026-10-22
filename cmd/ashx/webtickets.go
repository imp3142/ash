package main

import (
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"

	"ash/internal/action"
	"ash/internal/cluster"
	"ash/internal/selection"
	"ash/internal/store"
)

// ---------------------------------------------------------------------------
// /api/tickets: the shape of every stored ticket
// ---------------------------------------------------------------------------
//
// A ticket's shape is its position in cluster space: which clusters it belongs
// to and how strongly. It is what stage #4 compares the new problem against,
// so putting every stored ticket's shape side by side shows what the history
// can and cannot support before any problem is asked about.
//
// As in `ashx show`, classifier verdicts are stored but cluster memberships
// are recomputed from the stored vector with the packs loaded now: clusters
// are a rule layer, not data.

type ticketShape struct {
	Ticket       string          `json:"ticket"`
	RunID        int64           `json:"run_id"`
	Hostname     string          `json:"hostname,omitempty"`
	CollectedAt  string          `json:"collected_at,omitempty"`
	MySQLVersion string          `json:"mysql_version,omitempty"`
	ImportedAt   string          `json:"imported_at,omitempty"`
	Runs         int             `json:"runs"`
	PackStale    bool            `json:"packs_stale"`
	Summary      string          `json:"summary,omitempty"`
	Resolution   string          `json:"resolution,omitempty"`
	Shape        string          `json:"shape"`
	Clusters     []clusterDegree `json:"clusters"`
	// Actions counts the obvious actions that fired when the run was stored,
	// by severity; nil when the run predates them.
	Actions map[string]int `json:"actions,omitempty"`
	// Captures is how many captures the ticket's profile is the union of.
	Captures int `json:"captures"`
	// Traits are the plain facts the list is scanned by (see traits.go),
	// and Problems its strongest symptom clusters, strongest first.
	Traits   []string     `json:"traits"`
	Problems []problemTop `json:"problems"`
}

// problemTop is one of a ticket's strongest symptom clusters.
type problemTop struct {
	Cluster string  `json:"cluster"`
	Title   string  `json:"title"`
	Degree  float64 `json:"degree"`
}

// maxProblems is how many clusters a ticket's row names.
const maxProblems = 3

type clusterDegree struct {
	Cluster    string  `json:"cluster"`
	Degree     float64 `json:"degree"`
	Confidence float64 `json:"confidence"`
}

type clusterHead struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Context bool   `json:"context,omitempty"`
}

// openHistory opens the ticket database a request names, or the server's.
// A missing file is an error here, not an empty history: this page is about
// what is in it.
func (s *server) openHistory(db string) (*store.Store, string, error) {
	if db == "" {
		db = s.base.db
	}
	if _, err := os.Stat(db); err != nil {
		return nil, db, fmt.Errorf("%s does not exist", db)
	}
	st, err := store.Open(db)
	return st, db, err
}

// cutoffs reads the two stage #4 cut-offs that decide a shape, defaulting to
// the values selection uses.
func cutoffs(r *http.Request) (cut, minConf float64) {
	d := selection.Defaults()
	cut, minConf = d.ClusterCutoff, d.MinClusterConfidence
	if v, err := strconv.ParseFloat(r.URL.Query().Get("cutoff"), 64); err == nil && v > 0 {
		cut = v
	}
	if v, err := strconv.ParseFloat(r.URL.Query().Get("min_confidence"), 64); err == nil && v >= 0 {
		minConf = v
	}
	return cut, minConf
}

func shapeOf(ms []cluster.Membership, cut, minConf float64) string {
	p := selection.Profile{}
	for _, m := range ms {
		if m.Degree >= cut && m.Confidence >= minConf {
			p[m.Cluster] = m.Degree
		}
	}
	return selection.ShapeOf(p)
}

func (s *server) handleTickets(w http.ResponseWriter, r *http.Request) {
	st, db, err := s.openHistory(r.URL.Query().Get("db"))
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
	vecs, err := st.Vectors(true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	runs, err := st.Runs("")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	byID := map[int64]*store.Run{}
	perTicket := map[string]int{}
	for i := range runs {
		byID[runs[i].ID] = &runs[i]
		perTicket[runs[i].Ticket]++
	}
	current, _ := st.CurrentPackID()
	cut, minConf := cutoffs(r)

	doc := struct {
		DB            string        `json:"db"`
		ClustersFrom  string        `json:"clusters_from"`
		Cutoff        float64       `json:"cutoff"`
		MinConfidence float64       `json:"min_confidence"`
		Clusters      []clusterHead `json:"clusters"`
		Traits        []trait       `json:"traits"`
		Tickets       []ticketShape `json:"tickets"`
	}{DB: db, ClustersFrom: o.clusterFrom, Cutoff: cut, MinConfidence: minConf,
		Clusters: []clusterHead{}, Traits: traits, Tickets: []ticketShape{}}
	for _, c := range clusters.All() {
		doc.Clusters = append(doc.Clusters, clusterHead{c.Name, c.Title, c.Kind == "context"})
	}
	for _, group := range byTicketOrder(vecs) {
		v := group[0]
		t := ticketShape{Ticket: v.Ticket, RunID: v.RunID, Hostname: v.Hostname, Captures: len(group),
			Summary: v.Summary, Resolution: v.Resolution, Runs: perTicket[v.Ticket], Clusters: []clusterDegree{}}
		if run := byID[v.RunID]; run != nil {
			t.CollectedAt, t.MySQLVersion, t.ImportedAt = run.CollectedAt, run.MySQLVersion, run.ImportedAt
		}
		// The latest run may be a log that knows neither the host nor the
		// version; another attachment of the ticket usually does.
		for _, c := range group {
			if t.Hostname == "" && c.Hostname != "" {
				t.Hostname = c.Hostname
			}
			if run := byID[c.RunID]; run != nil && t.MySQLVersion == "" && run.MySQLVersion != "" {
				t.MySQLVersion = run.MySQLVersion
			}
		}
		for _, c := range group {
			if run := byID[c.RunID]; run != nil && current != "" && run.PackID != current {
				t.PackStale = true
			}
		}
		acts, recorded, err := ticketActions(st, group)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if recorded {
			t.Actions = map[string]int{}
			for _, a := range acts {
				t.Actions[a.Severity]++
			}
		}
		ms, _ := ticketMemberships(clusters, group)
		t.Shape = shapeOf(ms, cut, minConf)
		for _, m := range ms {
			if m.Degree > 0 {
				t.Clusters = append(t.Clusters, clusterDegree{m.Cluster, m.Degree, m.Confidence})
			}
		}
		var degrees []map[string]float64
		for _, c := range group {
			degrees = append(degrees, c.Degrees)
		}
		t.Traits = traitsOf(degrees)
		if t.Traits == nil {
			t.Traits = []string{}
		}
		t.Problems = topProblems(ms, cut, minConf)
		doc.Tickets = append(doc.Tickets, t)
	}
	writeJSON(w, http.StatusOK, doc)
}

// handleTicket is one stored ticket's shape with the evidence behind each
// membership: `ashx show` without the features.
func (s *server) handleTicket(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	st, db, err := s.openHistory(q.Get("db"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	defer st.Close()
	run, err := st.FindRun(q.Get("ticket"), 0)
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	note, err := st.Note(run.Ticket)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	vecs, err := st.TicketVectors(run.Ticket)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	replies, err := st.Replies(run.Ticket)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	o := s.base
	clusters, err := loadClusters(&o)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	type membershipOut struct {
		cluster.Membership
		Doc  string `json:"doc,omitempty"`
		From string `json:"from,omitempty"`
	}
	type captureOut struct {
		RunID    int64  `json:"run_id"`
		Name     string `json:"name"`
		Dir      string `json:"dir"`
		Hostname string `json:"hostname,omitempty"`
		attachmentOut
	}
	ms, from := ticketMemberships(clusters, vecs)
	cut, minConf := cutoffs(r)
	doc := struct {
		DB          string           `json:"db"`
		Run         *store.Run       `json:"run"`
		Note        store.TicketNote `json:"note"`
		PackStale   bool             `json:"packs_stale"`
		Shape       string           `json:"shape"`
		Cutoff      float64          `json:"cutoff"`
		ClusterNote string           `json:"cluster_note"`
		Clusters    []membershipOut  `json:"clusters"`
		// Actions are the obvious actions as evaluated and worded when the
		// run was stored -- unlike the clusters, they are not recomputed,
		// because most read raw features the store does not keep in full.
		Actions         []*action.Result `json:"obvious_actions"`
		ActionsRecorded bool             `json:"actions_recorded"`
		// Captures are the ticket's captures; the clusters are their union.
		Captures []captureOut `json:"captures"`
		// Replies are what stage #5 said about the ticket, newest first.
		Replies []store.Reply `json:"replies"`
	}{DB: db, Run: run, Note: note, Shape: shapeOf(ms, cut, minConf), Cutoff: cut,
		ClusterNote: "recomputed from the stored classifier vectors using the cluster packs in " + o.clusterFrom,
		Clusters:    []membershipOut{}, Captures: []captureOut{}, Replies: replies}
	if doc.Replies == nil {
		doc.Replies = []store.Reply{}
	}
	if len(vecs) > 1 {
		doc.ClusterNote += "; each cluster at its strongest across the ticket's captures"
	}
	current, _ := st.CurrentPackID()
	runs, err := st.Runs(run.Ticket)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	packOf := map[int64]string{}
	for _, r := range runs {
		packOf[r.ID] = r.PackID
	}
	for _, v := range vecs {
		doc.Captures = append(doc.Captures, captureOut{v.RunID, selection.CaptureLabel(v), v.Dir, v.Hostname,
			newAttachmentOut(selection.CaptureLabel(v), v.Kind, v.SpanFrom, v.SpanTo, v.SpanZoned)})
		if current != "" && packOf[v.RunID] != current {
			doc.PackStale = true
		}
	}
	acts, recorded, err := ticketActions(st, vecs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	doc.Actions, doc.ActionsRecorded = acts, recorded
	if doc.Actions == nil {
		doc.Actions = []*action.Result{}
	}
	for _, m := range ms {
		if m.Degree <= 0 {
			continue
		}
		out := membershipOut{Membership: m}
		if len(vecs) > 1 {
			out.From = from[m.Cluster]
		}
		if cl, ok := clusters.Get(m.Cluster); ok {
			out.Doc = cl.Doc
		}
		doc.Clusters = append(doc.Clusters, out)
	}
	writeJSON(w, http.StatusOK, doc)
}

// byTicketOrder groups per-capture vectors into tickets, keeping the order in
// which each ticket first appears (newest first, as the store returns them).
func byTicketOrder(vecs []*store.RunVector) [][]*store.RunVector {
	var out [][]*store.RunVector
	at := map[string]int{}
	for _, v := range vecs {
		i, ok := at[v.Ticket]
		if !ok {
			i = len(out)
			at[v.Ticket] = i
			out = append(out, nil)
		}
		out[i] = append(out[i], v)
	}
	return out
}

// ticketMemberships is a stored ticket's position in cluster space, the way
// stage #4 sees it: each cluster at its strongest across the ticket's
// captures, with the evidence of the capture it came from. from names that
// capture.
func ticketMemberships(reg *cluster.Registry, vecs []*store.RunVector) ([]cluster.Membership, map[string]string) {
	comb := selection.CombineRuns(reg, vecs)
	from := map[string]string{}
	for name, k := range comb.Best {
		from[name] = selection.CaptureLabel(vecs[k.Base])
	}
	return comb.Memberships, from
}

// ticketActions pools the obvious actions stored with a ticket's captures:
// those that fired in any, each once, carrying the capture it fired in when
// there are several. recorded is false only when no capture recorded any.
func ticketActions(st *store.Store, vecs []*store.RunVector) ([]*action.Result, bool, error) {
	byName := map[string]*action.Result{}
	var order []string
	recorded := false
	for _, v := range vecs {
		acts, rec, err := st.Actions(v.RunID)
		if err != nil {
			return nil, false, err
		}
		recorded = recorded || rec
		for _, a := range action.Fired(acts) {
			if len(vecs) > 1 {
				a.Capture = selection.CaptureLabel(v)
			}
			if cur, ok := byName[a.Name]; !ok || a.Degree > cur.Degree {
				if !ok {
					order = append(order, a.Name)
				}
				byName[a.Name] = a
			}
		}
	}
	var out []*action.Result
	for _, n := range order {
		out = append(out, byName[n])
	}
	action.Sort(out)
	return out, recorded, nil
}

// topProblems are a ticket's strongest symptom clusters above the cut-off:
// what went wrong, as opposed to the standing facts about the server.
func topProblems(ms []cluster.Membership, cut, minConf float64) []problemTop {
	out := []problemTop{}
	sorted := append([]cluster.Membership(nil), ms...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Degree > sorted[j].Degree })
	for _, m := range sorted {
		if len(out) == maxProblems {
			break
		}
		if m.Context || m.Degree < cut || m.Confidence < minConf {
			continue
		}
		out = append(out, problemTop{Cluster: m.Cluster, Title: m.Title, Degree: m.Degree})
	}
	return out
}
