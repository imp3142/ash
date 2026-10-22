package main

import (
	"fmt"
	"net/http"
	"strings"
	"sync"

	"ash/internal/store"
)

// ---------------------------------------------------------------------------
// /api/store: adding a ticket to the history from the page
// ---------------------------------------------------------------------------
//
// The same work as `ashx store`: every attachment the inputs hold is
// analysed and stored as a run of the ticket, and a summary and resolution,
// when given, are recorded as `ashx annotate` would. Stores run one at a
// time -- they write the database and are CPU-bound.

var storing sync.Mutex

type storeRequest struct {
	DB string `json:"db"`
	// Ticket is the ticket the attachments belong to; empty takes it from
	// each attachment's name (CS0036004_node1.tar.gz -> CS0036004).
	Ticket string `json:"ticket"`
	// Inputs are paths, one per line, as the Analyse page takes them.
	Inputs     string `json:"inputs"`
	Summary    string `json:"summary"`
	Resolution string `json:"resolution"`
	// Replace stores again attachments that are already in the history.
	Replace bool `json:"replace"`
}

type storedRun struct {
	Ticket     string `json:"ticket"`
	Attachment string `json:"attachment"`
	Kind       string `json:"kind"`
	RunID      int64  `json:"run_id,omitempty"`
	Status     string `json:"status"`
	Error      string `json:"error,omitempty"`
}

func (s *server) handleStore(w http.ResponseWriter, r *http.Request) {
	var req storeRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if s.public {
		writeError(w, http.StatusForbidden, fmt.Errorf("adding tickets is offered only on loopback: "+
			"it reads paths on this machine and writes its history"))
		return
	}
	inputs, err := splitInputs(req.Inputs)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if len(inputs) == 0 {
		writeError(w, http.StatusBadRequest, fmt.Errorf("name the ticket's attachments: one path per line"))
		return
	}
	ticket := strings.TrimSpace(req.Ticket)
	if strings.ContainsAny(ticket, "\n\r\t") {
		writeError(w, http.StatusBadRequest, fmt.Errorf("a ticket is one word, such as CS0042687"))
		return
	}

	storing.Lock()
	defer storing.Unlock()

	o := s.base
	if req.DB != "" {
		o.db = req.DB
	}
	o.ticket = ticket
	o.replace = req.Replace
	caps, notes, err := resolveWithNotes(&o, inputs)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	rules, err := loadStoreRules(&o)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	db, err := store.Open(o.db)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer db.Close()

	out := struct {
		DB      string      `json:"db"`
		Runs    []storedRun `json:"runs"`
		Notes   []string    `json:"notes,omitempty"`
		Tickets []string    `json:"tickets"`
	}{DB: o.db, Runs: []storedRun{}, Notes: notes, Tickets: []string{}}
	seen := map[string]bool{}
	for _, cp := range caps {
		t := captureTicket(&o, cp)
		run := storedRun{Ticket: t, Attachment: cp.Name, Kind: cp.Kind}
		res, err := rules.store(db, &o, cp, t)
		switch {
		case err != nil:
			run.Status, run.Error = "failed", err.Error()
		case res.Skipped:
			run.Status, run.RunID = "already stored", res.RunID
		case res.Replaced:
			run.Status, run.RunID = "replaced", res.RunID
		default:
			run.Status, run.RunID = "stored", res.RunID
		}
		out.Runs = append(out.Runs, run)
		if err == nil && !seen[t] {
			seen[t] = true
			out.Tickets = append(out.Tickets, t)
		}
	}
	// A summary and resolution belong to one ticket: the one named, or the
	// only one the attachments were stored under.
	if req.Summary != "" || req.Resolution != "" {
		if len(out.Tickets) != 1 {
			out.Notes = append(out.Notes, fmt.Sprintf("the summary and resolution were not recorded: the attachments went to %d tickets; "+
				"name the ticket, or annotate each from its page", len(out.Tickets)))
		} else if err := db.Annotate(store.TicketNote{Ticket: out.Tickets[0],
			Summary: strings.TrimSpace(req.Summary), Resolution: strings.TrimSpace(req.Resolution)}); err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("stored, but recording the resolution failed: %w", err))
			return
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// handleDeleteTicket removes a ticket from the history: its runs and all
// they stored, its replies, its summary and resolution. The page asks for
// confirmation first; this is the one thing on it that cannot be undone
// short of storing the ticket again.
func (s *server) handleDeleteTicket(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DB     string `json:"db"`
		Ticket string `json:"ticket"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if s.public {
		writeError(w, http.StatusForbidden, fmt.Errorf("removing tickets is offered only on loopback: it writes the history"))
		return
	}
	if strings.TrimSpace(req.Ticket) == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("name the ticket to remove"))
		return
	}
	storing.Lock()
	defer storing.Unlock()
	st, db, err := s.openHistory(req.DB)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	defer st.Close()
	f, err := st.DeleteTicket(req.Ticket)
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"db": db, "ticket": req.Ticket, "removed": f})
}
