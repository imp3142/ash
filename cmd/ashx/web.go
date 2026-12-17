package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"ash/internal/action"
	"ash/internal/archive"
	"ash/internal/brief"
	"ash/internal/casework"
	"ash/internal/classify"
	"ash/internal/cluster"
	"ash/internal/config"
	"ash/internal/derive"
	"ash/internal/explain"
	"ash/internal/extract"
	"ash/internal/feature"
	"ash/internal/guard"
	"ash/internal/llm"
	"ash/internal/mcpx"
	"ash/internal/selection"
	"ash/internal/summary"
)

// ---------------------------------------------------------------------------
// ashx serve: the same five stages, behind a browser
// ---------------------------------------------------------------------------
//
// The web interface is a thin layer over the functions the CLI already uses:
// analyse, selection.Select, brief.Build and the llm clients. It adds no
// logic of its own, so a figure on the page is the figure `ashx select`
// prints.
//
// It is built for one engineer on their own machine. Collections are named by
// path on the local filesystem, nothing is authenticated, and the listener is
// bound to loopback unless -listen says otherwise.

//go:embed web
var webFS embed.FS

// maxCached bounds the analyses kept in memory. Stages #1 to #3 take seconds
// per collection, and everything the page does afterwards -- moving a
// cut-off, opening a feature, drafting a reply -- reads the same result.
const maxCached = 6

type server struct {
	base   options
	public bool
	// port is the port the interface listens on: a login whose redirect URI
	// is this machine on this port comes back here (see loginCallback).
	port string

	// mu guards the cache and serialises analyses: they are CPU-bound, and
	// two of the same directory at once would do the work twice.
	mu    sync.Mutex
	cache map[string]*analysed
	order []string

	// cases works support cases with agents; gate holds their tool calls
	// waiting for approval and bus carries case events to the page.
	cases *casework.Engine
	gate  *guard.Gate
	bus   *casework.Bus
}

// analysed is one collection after stages #1 to #3.
type analysed struct {
	// mu guards the resolver, which caches as it reads and is not safe for
	// concurrent use.
	mu   sync.Mutex
	p    *problem
	at   time.Time
	took time.Duration
	from sources
}

type sources struct {
	Features    string `json:"features"`
	Classifiers string `json:"classifiers"`
	Clusters    string `json:"clusters"`
	Actions     string `json:"actions"`
}

func cmdServe(o *options) error {
	captureStderr()
	s := &server{base: *o, cache: map[string]*analysed{}}
	host, port, err := net.SplitHostPort(o.listen)
	if err != nil {
		return fmt.Errorf("-listen %q: %w", o.listen, err)
	}
	s.public = !isLoopback(host)
	s.port = port

	static, err := fs.Sub(webFS, "web")
	if err != nil {
		return err
	}
	if err := s.openCases(); err != nil {
		return fmt.Errorf("case database: %w", err)
	}
	defer s.cases.Store.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/meta", s.handleMeta)
	mux.HandleFunc("GET /api/catalogue", s.handleCatalogue)
	mux.HandleFunc("GET /api/browse", s.handleBrowse)
	mux.HandleFunc("GET /api/feature", s.handleFeature)
	mux.HandleFunc("GET /api/tickets", s.handleTickets)
	mux.HandleFunc("GET /api/ticket", s.handleTicket)
	mux.HandleFunc("GET /api/ticket/explain", s.handleTicketExplain)
	mux.HandleFunc("GET /api/explain", s.handleExplain)
	mux.HandleFunc("POST /api/analyse", s.handleAnalyse)
	mux.HandleFunc("POST /api/brief", s.handleBrief)
	mux.HandleFunc("POST /api/solve", s.handleSolve)
	mux.HandleFunc("GET /api/mcp/auth", s.handleMCPAuth)
	mux.HandleFunc("POST /api/mcp/login", s.handleMCPLogin)
	mux.HandleFunc("POST /api/store", s.handleStore)
	mux.HandleFunc("POST /api/ticket/delete", s.handleDeleteTicket)
	mux.HandleFunc("GET /api/cases", s.handleCases)
	mux.HandleFunc("POST /api/cases", s.handleCaseCreate)
	mux.HandleFunc("GET /api/case", s.handleCase)
	mux.HandleFunc("GET /api/case/activity", s.handleCaseActivity)
	mux.HandleFunc("GET /api/case/events", s.handleCaseEvents)
	for _, a := range []string{"investigate", "stop", "delete", "hint", "revise", "chat", "node"} {
		mux.HandleFunc("POST /api/case/"+a, s.handleCaseAction(a))
	}
	mux.HandleFunc("GET /api/approvals", s.handleApprovals)
	mux.HandleFunc("GET /api/logs", s.handleLogs)
	mux.HandleFunc("POST /api/approve", s.handleApprove)
	s.settingsRoutes(mux)
	mux.Handle("/mcp", s.mcpHandler())
	mux.Handle("/", http.FileServerFS(static))

	ln, err := net.Listen("tcp", o.listen)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: s.guard(s.loginCallback(mux)), ReadHeaderTimeout: 10 * time.Second}

	ctx, cancel := signalContext()
	defer cancel()
	go s.watchCases(ctx)
	go func() {
		<-ctx.Done()
		shut, done := context.WithTimeout(context.Background(), 3*time.Second)
		defer done()
		srv.Shutdown(shut)
	}()

	fmt.Fprintf(os.Stderr, "ashx: web interface on http://%s/ (history: %s)\n", ln.Addr(), o.db)
	fmt.Fprintf(os.Stderr, "ashx: MCP endpoint on http://%s/mcp\n", ln.Addr())
	if s.public {
		fmt.Fprintln(os.Stderr, "ashx: warning: listening beyond loopback with no authentication -- "+
			"anyone who can reach this port can read directories on this machine")
	}
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// guard keeps other web pages out. A loopback listener is still reachable
// from any site the engineer has open -- by a cross-origin request, or by a
// hostname rebound to 127.0.0.1 -- and this server reads directories by path
// and can spend API credit, so both doors are closed.
func (s *server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(r.Host); err == nil {
			host = h
		}
		if !s.public && !isLoopback(host) {
			http.Error(w, "unexpected Host header", http.StatusForbidden)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			if u, err := url.Parse(origin); err != nil || u.Host != r.Host {
				http.Error(w, "cross-origin request refused", http.StatusForbidden)
				return
			}
		}
		if r.Method == http.MethodPost && !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			http.Error(w, "POST bodies must be application/json", http.StatusUnsupportedMediaType)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		status = http.StatusInternalServerError
		body, _ = json.Marshal(map[string]string{"error": "encoding the response: " + err.Error()})
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	w.Write(body)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func readJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 4<<20))
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("request body: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// /api/meta: what this server was started with
// ---------------------------------------------------------------------------

type providerInfo struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Model       string `json:"model"`
	Credentials bool   `json:"credentials"`
	KeyEnv      string `json:"key_env"`
	Endpoint    string `json:"endpoint,omitempty"`
}

type configInfo struct {
	Path       string         `json:"path,omitempty"`
	Error      string         `json:"error,omitempty"`
	Default    string         `json:"default,omitempty"`
	Providers  []providerInfo `json:"providers"`
	MCPServers []string       `json:"mcp_servers"`
	TicketTool string         `json:"ticket_tool,omitempty"`
	Solve      config.Solve   `json:"solve"`
}

func (s *server) configInfo() configInfo {
	o := s.base
	info := configInfo{Providers: []providerInfo{}, MCPServers: []string{}}
	cfg, err := loadConfig(&o)
	if err != nil {
		info.Error = err.Error()
		return info
	}
	info.Path, info.Default, info.Solve = cfg.Path, cfg.Default, cfg.Solve
	info.TicketTool = cfg.Ticket.Tool
	for _, name := range cfg.ProviderNames() {
		p := cfg.Providers[name]
		_, ok := p.APIKey()
		info.Providers = append(info.Providers, providerInfo{
			Name: name, Kind: p.Kind, Model: p.Model, KeyEnv: p.KeyEnv(), Endpoint: p.BaseURL,
			// A self-hosted endpoint needs no key, which is how client()
			// treats it too.
			Credentials: ok || p.BaseURL != "",
		})
	}
	for _, name := range cfg.ServerNames() {
		if !cfg.MCPServers[name].Disabled {
			info.MCPServers = append(info.MCPServers, name)
		}
	}
	return info
}

func (s *server) handleMeta(w http.ResponseWriter, r *http.Request) {
	cwd, _ := os.Getwd()
	dbs, _ := filepath.Glob("*.db")
	if dbs == nil {
		dbs = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"cwd":    cwd,
		"dir":    s.base.dir,
		"db":     s.base.db,
		"dbs":    dbs,
		"config": s.configInfo(),
	})
}

// ---------------------------------------------------------------------------
// /api/catalogue: the three rule layers, as declared
// ---------------------------------------------------------------------------

// Pack is `json:"-"` on all three rule types, because a pack file must not
// carry its own name inside every rule. The catalogue wants it back.
type ruleOut struct {
	*feature.Rule
	Pack string `json:"pack"`
}

type classifierDefOut struct {
	*classify.Classifier
	Pack string `json:"pack"`
}

type clusterDefOut struct {
	*cluster.Cluster
	Pack string `json:"pack"`
}

type actionDefOut struct {
	*action.Action
	Pack string `json:"pack"`
}

type catalogue struct {
	Sources     sources            `json:"sources"`
	Accessors   []string           `json:"accessors"`
	Features    []ruleOut          `json:"features"`
	Classifiers []classifierDefOut `json:"classifiers"`
	Clusters    []clusterDefOut    `json:"clusters"`
	Actions     []actionDefOut     `json:"actions"`
}

// catalogue reads the three rule layers as declared, from disk each time so
// an edited pack shows without a restart.
func (s *server) catalogue() (*catalogue, error) {
	o := s.base
	o.packs = nil
	feats, err := loadRegistry(&o)
	if err != nil {
		return nil, err
	}
	cls, err := loadClassifiers(&o)
	if err != nil {
		return nil, err
	}
	clusters, err := loadClusters(&o)
	if err != nil {
		return nil, err
	}
	actions, err := loadActions(&o)
	if err != nil {
		return nil, err
	}
	doc := &catalogue{
		Sources:   sources{o.rulesFrom, o.clsFrom, o.clusterFrom, o.actionFrom},
		Accessors: derive.Accessors,
	}
	for _, f := range feats.Rules() {
		doc.Features = append(doc.Features, ruleOut{f, f.Pack})
	}
	for _, c := range cls.All() {
		doc.Classifiers = append(doc.Classifiers, classifierDefOut{c, c.Pack})
	}
	for _, c := range clusters.All() {
		doc.Clusters = append(doc.Clusters, clusterDefOut{c, c.Pack})
	}
	for _, a := range actions.All() {
		doc.Actions = append(doc.Actions, actionDefOut{a, a.Pack})
	}
	return doc, nil
}

func (s *server) handleCatalogue(w http.ResponseWriter, r *http.Request) {
	doc, err := s.catalogue()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

// ---------------------------------------------------------------------------
// /api/browse: picking a ticket's attachments
// ---------------------------------------------------------------------------

type dirEntry struct {
	Name       string `json:"name"`
	Collection bool   `json:"collection"`
	// Kind is pt-stalk or pmm-dump for a directory that is an attachment.
	Kind string `json:"kind,omitempty"`
}

type listing struct {
	Path       string     `json:"path"`
	Parent     string     `json:"parent"`
	Collection bool       `json:"collection"`
	Dirs       []dirEntry `json:"dirs"`
	// Archives are archives in the directory, analysed as they are; Logs are
	// MySQL error logs.
	Archives []string `json:"archives"`
	Logs     []string `json:"logs"`
}

// browse lists the subdirectories of path, marking those that are an
// attachment (a pt-stalk collection or a pmm-dump), and the archives and
// error logs in it.
func browse(path string) (*listing, error) {
	if path == "" {
		path = "."
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	dirs, archives, logs := []dirEntry{}, []string{}, []string{}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		full := filepath.Join(abs, e.Name())
		// Stat rather than e.IsDir so a symlinked capture directory shows.
		st, err := os.Stat(full)
		switch {
		case err != nil:
		case st.IsDir():
			d := dirEntry{Name: e.Name(), Collection: archive.LooksLikeCollection(full)}
			if d.Collection {
				d.Kind = "pt-stalk"
				if extract.IsPMMDump(full) {
					d.Kind = "pmm-dump"
				}
			}
			dirs = append(dirs, d)
		case archive.IsArchive(e.Name()) || isArchiveFile(full, e.Name()):
			archives = append(archives, e.Name())
		case archive.LooksLikeLogName(e.Name()) && extract.LogKind(full) != "":
			logs = append(logs, e.Name())
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name < dirs[j].Name })
	sort.Strings(archives)
	return &listing{Path: abs, Parent: filepath.Dir(abs), Collection: archive.LooksLikeCollection(abs),
		Dirs: dirs, Archives: archives, Logs: logs}, nil
}

func (s *server) handleBrowse(w http.ResponseWriter, r *http.Request) {
	l, err := browse(r.URL.Query().Get("path"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, l)
}

// ---------------------------------------------------------------------------
// stages #1 to #4 for one directory
// ---------------------------------------------------------------------------

// splitInputs reads the analysis form's inputs: one attachment per line --
// a directory, an archive, a pmm-dump, an error log, or a ticket folder
// holding several.
func splitInputs(dir string) ([]string, error) {
	var out []string
	for _, ln := range strings.Split(dir, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		abs, err := filepath.Abs(ln)
		if err != nil {
			return nil, err
		}
		out = append(out, abs)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no attachment given")
	}
	return out, nil
}

// analysis returns the cached stages #1 to #3 for a ticket's inputs (dir,
// one per line), running them if they have not been run or if force asks for
// the inputs and the packs to be read again.
func (s *server) analysis(dir string, force bool) (a *analysed, cached bool, err error) {
	inputs, err := splitInputs(dir)
	if err != nil {
		return nil, false, err
	}
	abs := strings.Join(inputs, "\n")
	s.mu.Lock()
	defer s.mu.Unlock()
	if a, ok := s.cache[abs]; ok && !force {
		return a, true, nil
	}
	o := s.base
	o.packs = nil
	start := time.Now()
	// Each input is a directory, an archive or a file; any may hold several
	// attachments.
	p, err := analyseInputs(&o, inputs)
	if err != nil {
		return nil, false, err
	}
	for _, r := range p.captures {
		sanitise(r.p.results)
	}
	if p.empty() {
		return nil, false, fmt.Errorf("%s: nothing to read", abs)
	}
	sanitise(p.results)
	a = &analysed{p: p, at: time.Now(), took: time.Since(start),
		from: sources{o.rulesFrom, o.clsFrom, o.clusterFrom, o.actionFrom}}
	if _, ok := s.cache[abs]; !ok {
		s.order = append(s.order, abs)
	}
	s.cache[abs] = a
	for len(s.order) > maxCached {
		delete(s.cache, s.order[0])
		s.order = s.order[1:]
	}
	return a, false, nil
}

// sanitise takes NaN and Inf out of the classifier results, which
// encoding/json refuses to write. A statistic that could not be computed is
// dropped rather than zeroed: zero would be a measurement.
func sanitise(results []*classify.Result) {
	bad := func(f float64) bool { return math.IsNaN(f) || math.IsInf(f, 0) }
	for _, r := range results {
		if bad(r.Confidence) {
			r.Confidence = 0
		}
		for i := range r.Groups {
			g := &r.Groups[i]
			if g.Value != nil && bad(*g.Value) {
				g.Value = nil
			}
			if bad(g.TopDegree) {
				g.TopDegree = 0
			}
			for k, v := range g.Statistics {
				if bad(v) {
					delete(g.Statistics, k)
				}
			}
			for j := range g.Modifiers {
				if bad(g.Modifiers[j].Degree) {
					g.Modifiers[j].Degree = 0
				}
			}
		}
	}
}

// problemRequest names a collection and how stage #4 should read it. Every
// endpoint that works on an analysed collection takes the same fields, so the
// reply is drafted from exactly the selection the page is showing.
type problemRequest struct {
	Dir     string            `json:"dir"`
	DB      string            `json:"db"`
	Force   bool              `json:"force"`
	Options selection.Options `json:"options"`
}

// selectFor runs stage #4 over an analysed collection. A history that cannot
// be read is reported alongside the result rather than instead of it: the
// cluster memberships do not depend on it and are still worth showing.
func (s *server) selectFor(a *analysed, req *problemRequest) (sel *selection.Selection, db, dbNote string) {
	o := s.base
	if req.DB != "" {
		o.db = req.DB
	}
	o.latest = true
	if _, err := os.Stat(o.db); err != nil {
		dbNote = o.db + " does not exist, so there is no history to compare against"
	}
	corpus, err := corpusFor(&o)
	if err != nil {
		dbNote = err.Error()
		corpus = nil
	}
	opts := req.Options
	if opts.ClusterCutoff == 0 {
		opts.ClusterCutoff = 0.4
	}
	if opts.MaxTickets == 0 {
		opts.MaxTickets = 10
	}
	p := a.p
	sel = selection.Select(p.clusters, p.selectionInput(), corpus, opts)
	return sel, o.db, dbNote
}

func (s *server) handleAnalyse(w http.ResponseWriter, r *http.Request) {
	var req problemRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	a, cached, err := s.analysis(req.Dir, req.Force)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	sel, db, dbNote := s.selectFor(a, &req)
	p := a.p

	type kind struct {
		Kind   string `json:"kind"`
		Copies int    `json:"copies"`
		Bytes  int64  `json:"bytes"`
	}
	type classifierOut struct {
		*classify.Result
		Label string `json:"label"`
	}
	type membershipOut struct {
		cluster.Membership
		Doc  string `json:"doc,omitempty"`
		From string `json:"from,omitempty"`
	}
	doc := struct {
		Dir        string   `json:"dir"`
		DB         string   `json:"db"`
		DBNote     string   `json:"db_note,omitempty"`
		Cached     bool     `json:"cached"`
		TookMS     int64    `json:"took_ms"`
		AnalysedAt string   `json:"analysed_at"`
		Sources    sources  `json:"sources"`
		Warnings   []string `json:"warnings,omitempty"`
		Collection struct {
			Dir        string   `json:"dir"`
			Files      int      `json:"files"`
			Iterations []string `json:"iterations"`
			Interval   float64  `json:"interval"`
			Trigger    string   `json:"trigger,omitempty"`
			Kinds      []kind   `json:"kinds"`
		} `json:"collection"`
		Summary     *summary.Summary     `json:"summary"`
		Facts       []brief.Fact         `json:"facts"`
		Classifiers []classifierOut      `json:"classifiers"`
		Clusters    []membershipOut      `json:"clusters"`
		Actions     []*action.Result     `json:"obvious_actions"`
		Selection   *selection.Selection `json:"selection"`
		// Captures names the problem's captures when it has several; the
		// classifiers and collection detail are the primary capture's.
		Captures []string `json:"captures,omitempty"`
		// Attachments are every capture with its kind and time span.
		Attachments []attachmentOut `json:"attachments"`
		Ticket      string          `json:"ticket,omitempty"`
	}{
		Dir: req.Dir, DB: db, DBNote: dbNote, Cached: cached,
		TookMS: a.took.Milliseconds(), AnalysedAt: a.at.Format(time.RFC3339),
		Sources: a.from, Selection: sel, Actions: action.Fired(p.actions),
		Captures: p.captureNames(), Ticket: p.ticket, Attachments: p.attachments(),
	}

	c := p.coll
	doc.Collection.Dir = c.Dir
	doc.Collection.Files = len(c.Files)
	doc.Collection.Iterations = c.Prefixes
	doc.Collection.Interval = c.Interval()
	doc.Collection.Trigger = c.Trigger()
	seen := map[string]*kind{}
	for _, f := range c.Files {
		k, ok := seen[f.Kind]
		if !ok {
			k = &kind{Kind: f.Kind}
			seen[f.Kind] = k
		}
		k.Copies++
		k.Bytes += f.Size
	}
	for _, k := range seen {
		doc.Collection.Kinds = append(doc.Collection.Kinds, *k)
	}
	sort.Slice(doc.Collection.Kinds, func(i, j int) bool {
		return doc.Collection.Kinds[i].Kind < doc.Collection.Kinds[j].Kind
	})
	if len(c.Prefixes) == 0 && c.Kind() == "pt-stalk" {
		doc.Warnings = append(doc.Warnings, "no pt-stalk iteration files (YYYY_MM_DD_HH_MM_SS-*) were found "+
			"in this directory: check that the path points at the capture itself, not its parent")
	}
	doc.Warnings = append(doc.Warnings, p.notes...)

	a.mu.Lock()
	b := brief.Build(brief.Input{Dir: req.Dir, Resolver: p.res})
	doc.Summary = p.summary(sel.Options.ClusterCutoff)
	a.mu.Unlock()
	doc.Facts = b.Facts

	for _, res := range p.results {
		doc.Classifiers = append(doc.Classifiers, classifierOut{res, res.Label()})
	}
	for _, m := range p.memberships {
		out := membershipOut{Membership: m, From: p.clusterFrom[m.Cluster]}
		if cl, ok := p.clusters.Get(m.Cluster); ok {
			out.Doc = cl.Doc
		}
		doc.Clusters = append(doc.Clusters, out)
	}
	writeJSON(w, http.StatusOK, doc)
}

// ---------------------------------------------------------------------------
// /api/feature: one feature of an analysed collection, for a chart
// ---------------------------------------------------------------------------

// maxFeatureValues bounds an instanced feature: a wildcard rule can resolve
// to a thousand series, and the page draws one small chart per instance.
const maxFeatureValues = 24

// featureValue is one resolved value of a feature. A point is [seconds from
// the first sample, value]; the value is null where the sample could not be
// read.
type featureValue struct {
	outValue
	Start  string   `json:"start,omitempty"`
	Points [][2]any `json:"points,omitempty"`
}

// feature resolves a selector against an analysed collection. At most
// maxFeatureValues values are returned; total says how many there were.
// maxPoints, when positive, thins each series to about that many points --
// the statistics are still computed over all of them.
func (s *server) feature(dir, sel string, maxPoints int) (total int, out []featureValue, err error) {
	if sel == "" {
		return 0, nil, fmt.Errorf("no feature selector given")
	}
	a, _, err := s.analysis(dir, false)
	if err != nil {
		return 0, nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return featureValues(a.p.res, sel, maxPoints)
}

// featureValues resolves a selector into the values a reader sees: counters
// as rates, series thinned to about maxPoints points, timed from the start.
func featureValues(res *derive.Resolver, sel string, maxPoints int) (total int, out []featureValue, err error) {
	vals, err := res.Resolve(sel)
	if err != nil {
		return 0, nil, err
	}
	vals = res.Present(sel, vals)
	total = len(vals)
	if total > maxFeatureValues {
		vals = vals[:maxFeatureValues]
	}
	opts := options{stats: true}
	out = make([]featureValue, 0, len(vals))
	for _, v := range vals {
		vo := featureValue{outValue: toOut(&opts, res, v)}
		for k, f := range vo.Stats {
			if math.IsNaN(f) || math.IsInf(f, 0) {
				delete(vo.Stats, k)
			}
		}
		if v.Type == feature.TypeSeries && !v.Missing && len(v.Points) > 0 {
			first := v.Points[0]
			if !first.T.IsZero() {
				vo.Start = first.T.Format(time.RFC3339)
			}
			step := 1
			if maxPoints > 0 && len(v.Points) > maxPoints {
				step = (len(v.Points) + maxPoints - 1) / maxPoints
			}
			for i := 0; i < len(v.Points); i += step {
				pt := v.Points[i]
				x := float64(pt.I-first.I) * res.Interval
				if !first.T.IsZero() && !pt.T.IsZero() {
					x = pt.T.Sub(first.T).Seconds()
				}
				vo.Points = append(vo.Points, [2]any{x, jsonFloat(pt.V)})
			}
		}
		out = append(out, vo)
	}
	return total, out, nil
}

func (s *server) handleFeature(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	sel := q.Get("select")
	total, out, err := s.feature(q.Get("dir"), sel, 0)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"select": sel, "total": total, "values": out})
}

// ---------------------------------------------------------------------------
// stage #5: the brief, and the reply drafted from it
// ---------------------------------------------------------------------------

type solveRequest struct {
	problemRequest
	Ticket     string `json:"ticket"`
	TicketText string `json:"ticket_text"`
	Question   string `json:"question"`
	Provider   string `json:"provider"`
	Tools      bool   `json:"tools"`
	Anyway     bool   `json:"anyway"`
	// MaxSteps overrides solve.max_steps for this draft.
	MaxSteps int `json:"max_steps"`
	// Brevity overrides solve.brevity for this draft.
	Brevity string `json:"brevity"`
	// NoCheck skips ASH's check of the reply's rule names.
	NoCheck bool `json:"no_check"`

	// ticketTool is the guarded ticket tool's name, once the tools are built.
	ticketTool string
}

func (s *server) buildBrief(a *analysed, req *solveRequest, sel *selection.Selection, ticketText string) *brief.Brief {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.p
	return brief.Build(brief.Input{
		Ticket:      req.Ticket,
		Dir:         req.Dir,
		Question:    strings.TrimSpace(req.Question),
		TicketText:  ticketText,
		Memberships: p.memberships,
		Clusters:    p.clusters,
		Classifiers: p.ce.Reg,
		Caveats:     p.caveats,
		Selection:   sel,
		Resolver:    p.res,
		Actions:     p.actions,
		Captures:    p.captureNames(),
		ClusterFrom: p.clusterFrom,
		Seen:        p.seenPerCapture(),
		Asked:       p.askedAbout(ticketText + "\n" + req.Question),
		Explain: func(name string) *explain.Explanation {
			x, err := p.explainCluster(name)
			if err != nil {
				return nil
			}
			return x
		},
		TicketTool: req.ticketTool,
	})
}

// handleBrief is `ashx solve -show-prompt`: what the model would be sent,
// without sending it.
func (s *server) handleBrief(w http.ResponseWriter, r *http.Request) {
	var req solveRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	o := s.base
	cfg, err := loadConfig(&o)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	o.brevity = req.Brevity
	system, err := systemPrompt(cfg, &o)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	a, _, err := s.analysis(req.Dir, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	sel, _, _ := s.selectFor(a, &req.problemRequest)
	b := s.buildBrief(a, &req, sel, req.TicketText)
	writeJSON(w, http.StatusOK, map[string]any{"system": system, "brief": b.Markdown()})
}

// events writes a server-sent event stream. A reply takes minutes and the
// model's tool calls arrive one at a time, so the page is told what is
// happening as it happens rather than shown a spinner.
type events struct {
	mu sync.Mutex
	w  http.ResponseWriter
	f  http.Flusher
}

func (e *events) send(event string, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		body, _ = json.Marshal(map[string]string{"text": "encoding " + event + ": " + err.Error()})
		event = "error"
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	fmt.Fprintf(e.w, "event: %s\ndata: %s\n\n", event, body)
	e.f.Flush()
}

func (e *events) status(format string, args ...any) {
	e.send("status", map[string]string{"text": fmt.Sprintf(format, args...)})
}

// keepAlive stops an idle connection being dropped while the model thinks.
func (e *events) keepAlive(ctx context.Context) {
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.mu.Lock()
			fmt.Fprint(e.w, ": waiting\n\n")
			e.f.Flush()
			e.mu.Unlock()
		}
	}
}

// handleSolve is `ashx solve`, streamed. It ends with exactly one of the
// events reply, declined, refused or error.
func (s *server) handleSolve(w http.ResponseWriter, r *http.Request) {
	var req solveRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("streaming is not supported by this connection"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	ev := &events{w: w, f: flusher}

	// The request context ends when the page's Stop button aborts the fetch,
	// which is what cancels a model call nobody is waiting for any more.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go ev.keepAlive(ctx)

	if err := s.solve(ctx, ev, &req); err != nil && ctx.Err() == nil {
		var refusal *llm.RefusalError
		if errors.As(err, &refusal) {
			ev.send("refused", map[string]string{"text": err.Error()})
			return
		}
		ev.send("error", map[string]string{"text": err.Error()})
	}
}

func (s *server) solve(ctx context.Context, ev *events, req *solveRequest) error {
	o := s.base
	o.provider, o.ticket, o.ticketFile = req.Provider, strings.TrimSpace(req.Ticket), ""
	cfg, err := loadConfig(&o)
	if err != nil {
		return err
	}
	wantTools := req.Tools || cfg.Solve.AllowTools
	ticketText := strings.TrimSpace(req.TicketText)
	fetchTicket := ticketText == "" && o.ticket != "" && cfg.Ticket.Tool != ""

	// The CLI connects to every configured server up front. Here a server is
	// only started when this request will use it: pasting the ticket text and
	// leaving tools off needs none of them.
	var pool *mcpx.Pool
	if len(cfg.MCPServers) > 0 && (wantTools || fetchTicket) {
		ev.status("connecting to %d MCP server(s)", len(cfg.MCPServers))
		pool, err = mcpx.Connect(ctx, cfg, nil)
		if err != nil {
			return err
		}
		defer pool.Close()
		for _, srv := range pool.Servers() {
			if srv.Err != nil {
				ev.send("warning", map[string]string{
					"text": fmt.Sprintf("MCP server %q is unavailable: %v", srv.Name, srv.Err)})
			}
		}
	}
	if fetchTicket {
		ev.status("fetching ticket %s", o.ticket)
		ticketText, err = ticketContent(ctx, cfg, pool, &o)
		if err != nil {
			return err
		}
	}

	a, cached, err := s.analysis(req.Dir, false)
	if err != nil {
		return err
	}
	if !cached {
		ev.status("analysed %s in %s", req.Dir, a.took.Round(100*time.Millisecond))
	}
	sel, _, _ := s.selectFor(a, &req.problemRequest)
	if req.Ticket == "" {
		req.Ticket = a.p.ticket
	}
	var tools []llm.Tool
	if pool != nil && wantTools {
		var ticketTool string
		tools, ticketTool = guardedTools(pool, cfg, allowedTickets(req.Ticket, sel), false)
		req.ticketTool = ticketTool
		if ticketTool == "" {
			ev.send("warning", map[string]string{"text": "no ticket tool is configured (ticket.tool in ash.json), so the model cannot read the precedents"})
		}
	}
	// ASH's own tools are always there: they read only this problem.
	tools = append(ashTools(s, a.p, &a.mu), tools...)
	b := s.buildBrief(a, req, sel, ticketText)
	o.brevity = req.Brevity
	system, err := systemPrompt(cfg, &o)
	if err != nil {
		return err
	}

	// Stage #4 already decided there is nothing to reason from; see cmdSolve.
	if sel.Decision == selection.Declined && !req.Anyway && !cfg.Solve.AskWithoutPrecedents {
		ev.send("declined", map[string]any{"reasons": sel.Reasons, "symptoms": b.Symptoms, "actions": b.Actions})
		return nil
	}

	c, prov, err := client(&o, cfg, cfg.Solve.Provider)
	if err != nil {
		return err
	}
	llmReq := llm.Request{System: system, Prompt: b.Markdown(), MaxSteps: cfg.Solve.MaxSteps}
	if req.MaxSteps > 0 {
		llmReq.MaxSteps = req.MaxSteps
	}
	llmReq.Tools = tools
	llmReq.Trace = func(step llm.Step) { ev.send("step", step) }
	llmReq.Progress = func(e llm.Event) {
		if e.Step != nil {
			// What the page shows as the question, in words.
			ev.send("progress", struct {
				llm.Event
				Question string `json:"question"`
			}{e, describeCall(e.Step.Tool, e.Step.Input)})
			return
		}
		ev.send("progress", e)
	}

	ev.status("asking %s (%s) with %d symptom cluster(s), %d precedent(s), %d tool(s)",
		prov.Name, prov.Model, len(b.Symptoms), len(b.Precedents), len(llmReq.Tools))
	resp, err := checkedChat(ctx, c, llmReq, namesFor(&o, a.p, &a.mu), !req.NoCheck,
		func(s string) { ev.status("%s", s) })
	if err != nil {
		return err
	}
	ev.send("reply", struct {
		*checked
		Decision   selection.Decision `json:"decision"`
		Precedents []brief.Precedent  `json:"precedents"`
	}{resp, b.Decision, b.Precedents})
	return nil
}

// isArchiveFile reports whether a file that is not named like an archive is
// one anyway, by its content -- unless it is named like a log, which is
// listed as a log.
func isArchiveFile(path, name string) bool {
	if archive.LooksLikeLogName(name) {
		return false
	}
	_, ok := archive.ArchiveKind(path)
	return ok
}
