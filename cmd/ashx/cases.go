package main

import (
	"ash/internal/cluster"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"ash/internal/casework"
	"ash/internal/config"
	"ash/internal/guard"
	"ash/internal/llm"
	"ash/internal/mcpx"
	"ash/internal/selection"
	"ash/internal/skills"
)

// ---------------------------------------------------------------------------
// Cases: the five stages, worked by agents
// ---------------------------------------------------------------------------
//
// A case is a ticket and its attachments. Stages #1 to #4 run exactly as in
// `ashx solve`; then, instead of one model drafting one reply, a planner
// forms hypotheses, workers check them with ASH's tools, the engineer steers
// through hints and chat, and a reporter drafts the reply from what was
// established. MCP tools pass the approval gate; nothing is posted.

// defaultCasesDB is where cases are kept unless agents.cases_db says.
const defaultCasesDB = "ash-cases.db"

// caseBackend is the engine's view of ASH: the same analysis, selection,
// brief, tools and grounding check that solve uses.
type caseBackend struct {
	s *server
}

func (b *caseBackend) Client(role string) (llm.Client, error) {
	o := b.s.base
	cfg, err := loadConfig(&o)
	if err != nil {
		return nil, err
	}
	c, _, err := client(&o, cfg, cfg.Role(role))
	return c, err
}

func (b *caseBackend) Prepare(ctx context.Context, c *casework.Case, say func(string)) (*casework.Prepared, error) {
	s := b.s
	o := s.base
	o.ticket, o.ticketFile = strings.TrimSpace(c.Ticket), ""
	cfg, err := loadConfig(&o)
	if err != nil {
		return nil, err
	}

	var pool *mcpx.Pool
	if len(cfg.MCPServers) > 0 {
		say(fmt.Sprintf("connecting to %d MCP server(s)", len(cfg.MCPServers)))
		pool, err = mcpx.Connect(ctx, cfg, nil)
		if err != nil {
			return nil, err
		}
		for _, srv := range pool.Servers() {
			if srv.Err != nil {
				say(fmt.Sprintf("MCP server %q is unavailable: %v", srv.Name, srv.Err))
			}
		}
	}
	closePool := func() {
		if pool != nil {
			pool.Close()
		}
	}

	ticketText := strings.TrimSpace(c.TicketText)
	if ticketText == "" && o.ticket != "" && cfg.Ticket.Tool != "" && pool != nil {
		say("fetching ticket " + o.ticket)
		ticketText, err = ticketContent(ctx, cfg, pool, &o)
		if err != nil {
			say("could not fetch the ticket: " + err.Error() + "; continuing without its text")
			ticketText = ""
		}
	}

	if strings.TrimSpace(c.Dir) == "" {
		closePool()
		return nil, errors.New("the case has no attachments: give the pt-stalk, pmm-dump or error-log paths")
	}
	a, cached, err := s.analysis(c.Dir, false)
	if err != nil {
		closePool()
		return nil, err
	}
	if !cached {
		say(fmt.Sprintf("analysed the attachments in %s", a.took.Round(100*time.Millisecond)))
	}
	sel, _, dbNote := s.selectFor(a, &problemRequest{Dir: c.Dir})
	if dbNote != "" {
		say(dbNote)
	}
	ticket := o.ticket
	if ticket == "" {
		ticket = a.p.ticket
	}

	var mcpTools []llm.Tool
	trusted := map[string]bool{}
	req := &solveRequest{problemRequest: problemRequest{Dir: c.Dir}, Ticket: ticket, Question: c.Question}
	if pool != nil {
		var ticketTool string
		mcpTools, ticketTool = guardedTools(pool, cfg, allowedTickets(ticket, sel), true)
		if ticketTool != "" {
			trusted[ticketTool] = true
			req.ticketTool = ticketTool
		}
	}
	br := s.buildBrief(a, req, sel, ticketText)
	system, err := systemPrompt(cfg, &o)
	if err != nil {
		closePool()
		return nil, err
	}
	names := namesFor(&o, a.p, &a.mu)
	leads := caseLeads(a, sel, ticketText+"\n"+c.Question)
	return &casework.Prepared{
		Leads:       leads,
		Precedents:  len(sel.Selected),
		Brief:       br.Markdown(),
		Ticket:      ticket,
		TicketText:  ticketText,
		ReplySystem: system,
		Declined:    sel.Decision == selection.Declined && !cfg.Solve.AskWithoutPrecedents,
		Decision:    string(sel.Decision),
		Reasons:     sel.Reasons,
		Analysis:    ashTools(s, a.p, &a.mu),
		MCP:         mcpTools,
		Trusted:     trusted,
		Draft: func(ctx context.Context, cl llm.Client, req llm.Request, note func(string)) (*casework.Drafted, error) {
			r, err := checkedChat(ctx, cl, req, names, true, note)
			if err != nil {
				return nil, err
			}
			var unresolved []string
			for _, p := range r.Unresolved {
				unresolved = append(unresolved, p.Name+" ("+p.Kind+")")
			}
			return &casework.Drafted{Response: r.Response, Revisions: r.Revisions, Unresolved: unresolved}, nil
		},
		Close: closePool,
	}, nil
}

// caseSettings reads the agents' settings and skills afresh.
func (s *server) caseSettings() casework.Settings {
	o := s.base
	cfg, err := loadConfig(&o)
	if err != nil {
		return casework.Settings{}
	}
	set, _ := skills.Load(cfg.Skills.SkillDirs(), cfg.Skills.Disabled)
	return casework.Settings{Agents: cfg.Agents, Skills: set, Language: cfg.Language}
}

// openCases opens the case database and starts the engine.
func (s *server) openCases() error {
	o := s.base
	cfg, err := loadConfig(&o)
	if err != nil {
		cfg = &config.Config{}
	}
	path := o.casesDB
	if path == "" {
		path = cfg.Agents.CasesDB
	}
	if path == "" {
		path = defaultCasesDB
	}
	st, err := casework.Open(path)
	if err != nil {
		return err
	}
	timeout := time.Duration(cfg.Agents.ApprovalTimeoutSeconds) * time.Second
	s.gate = guard.NewGate(timeout)
	s.bus = casework.NewBus()
	s.cases = casework.NewEngine(st, &caseBackend{s: s}, s.gate, s.bus, s.caseSettings)
	return s.cases.Recover()
}

// ---------------------------------------------------------------------------
// /api/cases
// ---------------------------------------------------------------------------

type caseOut struct {
	*casework.Case
	Live          bool `json:"live"`
	Investigating bool `json:"investigating"`
	Approvals     int  `json:"approvals"`
}

func (s *server) caseOut(c *casework.Case) caseOut {
	live, inv := s.cases.Running(c.ID)
	return caseOut{Case: c, Live: live, Investigating: inv, Approvals: len(s.gate.Pending(c.ID))}
}

func (s *server) handleCases(w http.ResponseWriter, r *http.Request) {
	list, err := s.cases.Store.Cases()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	out := []caseOut{}
	for _, c := range list {
		out = append(out, s.caseOut(c))
	}
	writeJSON(w, http.StatusOK, map[string]any{"cases": out, "db": s.cases.Store.Path})
}

func (s *server) handleCaseCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Ticket      string `json:"ticket"`
		Title       string `json:"title"`
		Dir         string `json:"dir"`
		Question    string `json:"question"`
		TicketText  string `json:"ticket_text"`
		Investigate bool   `json:"investigate"`
		Anyway      bool   `json:"anyway"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if _, err := splitInputs(req.Dir); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("attachments: %w", err))
		return
	}
	c := &casework.Case{Ticket: strings.ToUpper(strings.TrimSpace(req.Ticket)), Title: strings.TrimSpace(req.Title),
		Dir: strings.TrimSpace(req.Dir), Question: strings.TrimSpace(req.Question), TicketText: strings.TrimSpace(req.TicketText),
		Anyway: req.Anyway}
	if err := s.cases.Store.CreateCase(c); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	var err error
	if req.Investigate {
		err = s.cases.Investigate(c.ID, req.Anyway)
	} else {
		err = s.cases.Open(c.ID)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, s.caseOut(c))
}

func caseID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("want ?id=<case>")
	}
	return id, nil
}

func (s *server) handleCase(w http.ResponseWriter, r *http.Request) {
	id, err := caseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	c, err := s.cases.Store.Case(id)
	if errors.Is(err, casework.ErrNotFound) {
		writeError(w, http.StatusNotFound, err)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	g, err := s.cases.Store.Graph(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	chat, _ := s.cases.Store.Chat(id)
	pending := s.gate.Pending(id)
	if pending == nil {
		pending = []*guard.Request{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"case": s.caseOut(c), "graph": g, "chat": chat, "approvals": pending})
}

func (s *server) handleCaseActivity(w http.ResponseWriter, r *http.Request) {
	id, err := caseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	q := casework.ActivityQuery{Limit: 2000}
	q.After, _ = strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	q.Intent, _ = strconv.ParseInt(r.URL.Query().Get("intent"), 10, 64)
	q.Search = r.URL.Query().Get("q")
	acts, err := s.cases.Store.Activity(id, q)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"activity": acts})
}

// handleCaseEvents streams a case's changes, or every case's with id=0.
func (s *server) handleCaseEvents(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("streaming is not supported by this connection"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	ev := &events{w: w, f: flusher}
	ch, cancel := s.bus.Subscribe(id)
	defer cancel()
	ctx := r.Context()
	go ev.keepAlive(ctx)
	ev.send("hello", map[string]any{"case_id": id})
	for {
		select {
		case <-ctx.Done():
			return
		case e, ok := <-ch:
			if !ok {
				return
			}
			ev.send(e.Type, e)
		}
	}
}

// caseAction reads {"id": ...} plus whatever else the action takes.
type caseAction struct {
	ID           int64  `json:"id"`
	Anyway       bool   `json:"anyway"`
	Text         string `json:"text"`
	Instructions string `json:"instructions"`
	Node         int64  `json:"node"`
	Status       string `json:"status"`
}

func (s *server) handleCaseAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req caseAction
		if err := readJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if _, err := s.cases.Store.Case(req.ID); err != nil {
			writeError(w, http.StatusNotFound, err)
			return
		}
		var err error
		switch action {
		case "investigate":
			err = s.cases.Investigate(req.ID, req.Anyway)
		case "stop":
			s.cases.Stop(req.ID)
		case "delete":
			err = s.cases.Delete(req.ID)
		case "hint":
			_, err = s.cases.Hint(req.ID, req.Text)
		case "revise":
			err = s.cases.Revise(req.ID, req.Instructions)
		case "chat":
			// The answer arrives as a chat event; the request does not wait
			// for a model that may take minutes.
			text := req.Text
			if strings.TrimSpace(text) == "" {
				err = errors.New("an empty message")
				break
			}
			go func() {
				if _, err := s.cases.Chat(context.Background(), req.ID, text); err != nil {
					s.cases.ChatError(req.ID, err)
				}
			}()
		case "node":
			err = s.cases.SetNodeStatus(req.ID, req.Node, req.Status)
		default:
			err = fmt.Errorf("unknown action %q", action)
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

func (s *server) handleApprove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID       int64  `json:"id"`
		Allow    bool   `json:"allow"`
		Remember bool   `json:"remember"`
		Note     string `json:"note"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.gate.Decide(req.ID, req.Allow, req.Remember, req.Note); err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleApprovals lists every call waiting, for the badge in the header.
func (s *server) handleApprovals(w http.ResponseWriter, r *http.Request) {
	p := s.gate.Pending(0)
	if p == nil {
		p = []*guard.Request{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"approvals": p})
}

// caseLeads are the shapes stage #3 matched, with the members that held:
// where the agents start looking. The ones about what the customer wrote
// come first, then the rest, each group strongest first -- the strongest
// shape on a server is often not the one that was asked about.
func caseLeads(a *analysed, sel *selection.Selection, text string) []casework.Lead {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.p
	best := map[string]*cluster.Membership{}
	for i := range p.memberships {
		m := &p.memberships[i]
		if b := best[m.Cluster]; b == nil || m.Degree > b.Degree {
			best[m.Cluster] = m
		}
	}
	asked := map[string][]string{}
	if strings.TrimSpace(text) != "" {
		for _, h := range clusterIndex(p.clusters).Rank(text) {
			asked[h.Name] = h.Terms
		}
	}
	seen := p.seenPerCapture()
	var out []casework.Lead
	for _, name := range sel.Profile.Sorted() {
		l := casework.Lead{Cluster: name, Title: name, Degree: sel.Profile[name], Asked: asked[name]}
		if c, ok := p.clusters.Get(name); ok {
			l.Title, l.Doc, l.Context = c.Title, c.Doc, c.Kind == "context"
		}
		if m := best[name]; m != nil {
			if m.Title != "" {
				l.Title = m.Title
			}
			l.Context = l.Context || m.Context
			for _, ms := range m.Members {
				if ms.Supported && ms.Degree >= 0.5 {
					l.Basis = append(l.Basis, fmt.Sprintf("%s %.0f%%", ms.Key, ms.Degree*100))
				}
			}
		}
		for _, s := range seen[name] {
			if s.Evaluated && s.Degree >= 0.05 {
				l.Where = append(l.Where, fmt.Sprintf("%s %.0f%%", s.Attachment, s.Degree*100))
			}
		}
		out = append(out, l)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return len(out[i].Asked) > 0 && len(out[j].Asked) == 0
	})
	return out
}
