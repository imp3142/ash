package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"ash/internal/brief"
	"ash/internal/selection"
)

// ---------------------------------------------------------------------------
// ashx mcp-server: ASH as tools for Claude
// ---------------------------------------------------------------------------
//
// `ashx mcp` is ASH as an MCP client: stage #5 calling out to the ticket
// system. This is the other direction. Claude Code, Claude Desktop or any
// other MCP host calls ASH, and the model on the far side does stage #5
// itself, from the same brief `ashx solve` would have sent.
//
// The tools are read-only views over the functions the web interface uses,
// sharing its in-memory cache of analyses. Nothing here talks to an LLM, so
// no API key is needed: the host brings the model.
//
// The decline survives the change of direction. analyse_collection says
// "declined" in its first line when stage #4 found nothing to reason from, the
// server instructions tell the model what that means, and the diagnose prompt
// carries ASH's full stage #5 rules.

const mcpInstructions = `ASH analyses a support ticket's attachments from MySQL / Percona servers -- pt-stalk captures, pmm-dumps and MySQL error logs, several per ticket, often from different moments -- with Percona Support's rule packs: features (stage #1), classifiers (#2), clusters of classifiers (#3) and fuzzy selection of precedent tickets (#4). You are stage #5.

Start with analyse_collection on the ticket's attachments: pass them all in inputs, or a folder or archive holding them in dir (find_collections helps locate them). The attachments are read together: a finding names the attachment each piece of evidence came from, and two attachments' observations are simultaneous only when their time spans overlap. Its brief is your evidence; drill into it with classifier_verdicts and feature_series, and read rule definitions with search_rules / describe_rule.

Percentages are fuzzy membership degrees, not probabilities or measurements.

When analyse_collection reports the stage #4 decision "declined", ASH found no precedents to support a reply. Say so plainly first, say what is missing and what would change it (a better collection, more stored tickets, or a human). Do not produce a plausible-sounding diagnosis anyway. With "answerable_with_caveats", carry every caveat into the reply. Something below the cut-off or not measured is not evidence of absence.

The brief's "Obvious actions" do not depend on precedents: each is against a rule applied to every server, or the one clear remedy for something the collection shows. Put every one of them in the reply, with its severity and cost, whatever the decision -- a declined diagnosis still reports them.`

// mcpServer builds the MCP server over s. Both transports use it: stdio for
// `ashx mcp-server`, and streamable HTTP at /mcp under `ashx serve`.
func (s *server) mcpServer() *mcp.Server {
	m := mcp.NewServer(&mcp.Implementation{Name: "ash", Title: "ASH", Version: "1"},
		&mcp.ServerOptions{Instructions: mcpInstructions})
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true}

	mcp.AddTool(m, &mcp.Tool{
		Name:        "analyse_collection",
		Title:       "Analyse a ticket's attachments",
		Annotations: ro,
		Description: "Run ASH stages #1-#4 over a ticket's attachments -- pt-stalk captures, pmm-dumps and MySQL " +
			"error logs (directories, archives or files; a folder or archive may hold several) -- and return the brief: " +
			"the attachments and their time spans, the instance, what the attachments cannot support, the matched clusters with their classifier " +
			"evidence, obvious actions (violations of good practice and dead-clear remedies, reported whatever " +
			"stage #4 decides), standing facts, near misses, the stage #4 decision (answerable, answerable_with_caveats " +
			"or declined) and the selected precedent tickets. The first analysis of a ticket takes several " +
			"seconds; later calls are cached.",
	}, s.toolAnalyse)

	mcp.AddTool(m, &mcp.Tool{
		Name:        "classifier_verdicts",
		Title:       "Classifier verdicts",
		Annotations: ro,
		Description: "Stage #2 detail for an analysed ticket (its primary attachment): each classifier's label (its strongest " +
			"modifier per group, e.g. saturation.cpu = high), confidence and, with detail, every modifier degree " +
			"and the measured value. Filter by a name substring; by default classifiers that were not " +
			"applicable or could not be evaluated are left out.",
	}, s.toolClassifiers)

	mcp.AddTool(m, &mcp.Tool{
		Name:        "feature_series",
		Title:       "Feature values and series",
		Annotations: ro,
		Description: "Stage #1 data for an analysed ticket (its primary attachment): resolve a feature selector (a feature name, " +
			"optionally with an accessor such as .avg, .p95, .rate, or a wildcard like disk.*.util) and return " +
			"its values, statistics and the time series as [seconds, value] points, thinned to max_points.",
	}, s.toolFeature)

	mcp.AddTool(m, &mcp.Tool{
		Name:        "search_rules",
		Title:       "Search the rule catalogue",
		Annotations: ro,
		Description: "Search ASH's rule packs -- features, classifiers and clusters -- by name, title, doc or tag.",
	}, s.toolSearch)

	mcp.AddTool(m, &mcp.Tool{
		Name:        "describe_rule",
		Title:       "Describe a rule",
		Annotations: ro,
		Description: "The full definition of one feature, classifier or cluster, as declared in its pack.",
	}, s.toolDescribe)

	mcp.AddTool(m, &mcp.Tool{
		Name:        "find_collections",
		Title:       "Find a ticket's attachments",
		Annotations: ro,
		Description: "List a path on the machine running ASH: its subdirectories, marking those that are an " +
			"attachment (a pt-stalk capture or a pmm-dump), and the archives and MySQL error logs in it. " +
			"Any of them can be passed to analyse_collection, and so can the folder itself.",
	}, s.toolBrowse)

	m.AddPrompt(&mcp.Prompt{
		Name:        "diagnose",
		Title:       "Diagnose a ticket",
		Description: "Draft a reply to a support ticket from its attachments (pt-stalk captures, pmm-dumps, error logs), with ASH's stage #5 rules.",
		Arguments: []*mcp.PromptArgument{
			{Name: "dir", Description: "the ticket's attachments: one path, or several one per line", Required: true},
			{Name: "question", Description: "a specific question to answer, beyond diagnosing the ticket"},
		},
	}, s.promptDiagnose)
	return m
}

func cmdMCPServer(o *options) error {
	s := &server{base: *o, cache: map[string]*analysed{}}
	ctx, cancel := signalContext()
	defer cancel()
	// stdout is the protocol; anything for a human goes to stderr.
	fmt.Fprintf(os.Stderr, "ashx: MCP server on stdio (history: %s)\n", o.db)
	err := s.mcpServer().Run(ctx, &mcp.StdioTransport{})
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// mcpHandler serves the same tools over streamable HTTP, for `ashx serve`.
func (s *server) mcpHandler() http.Handler {
	m := s.mcpServer()
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return m }, nil)
}

// ---------------------------------------------------------------------------
// tools
// ---------------------------------------------------------------------------

type analyseIn struct {
	Dir           string   `json:"dir,omitempty" jsonschema:"one attachment, or a folder or archive holding a ticket's attachments, absolute or relative to where ASH runs"`
	Inputs        []string `json:"inputs,omitempty" jsonschema:"the ticket's attachments, one path each: pt-stalk directories or archives, pmm-dumps, MySQL error logs"`
	DB            string   `json:"db,omitempty" jsonschema:"the ticket history (SQLite) to select precedents from; default is the server's -db"`
	Question      string   `json:"question,omitempty" jsonschema:"a specific question to answer, beyond diagnosing the ticket"`
	Ticket        string   `json:"ticket,omitempty" jsonschema:"the ticket id, for the record"`
	TicketText    string   `json:"ticket_text,omitempty" jsonschema:"the customer's own words, if you have them"`
	ClusterCutoff float64  `json:"cluster_cutoff,omitempty" jsonschema:"membership a cluster needs to count, 0..1 (default 0.4)"`
	TicketCutoff  float64  `json:"ticket_cutoff,omitempty" jsonschema:"relevance a stored ticket needs to be selected, 0..1 (default 0.5)"`
	MaxTickets    int      `json:"max_tickets,omitempty" jsonschema:"cap on selected precedents (default 10)"`
	Refresh       bool     `json:"refresh,omitempty" jsonschema:"re-read the attachments and rule packs instead of using the cached analysis"`
}

// toolAnalyse returns the brief as text only. Given structured content as
// well, a host may show the model that instead -- and the brief, which is the
// evidence, would be lost behind a summary of it.
func (s *server) toolAnalyse(_ context.Context, _ *mcp.CallToolRequest, in analyseIn) (*mcp.CallToolResult, any, error) {
	a, _, err := s.analysis(inputKey(in.Dir, in.Inputs), in.Refresh)
	if err != nil {
		return nil, nil, err
	}
	opts := selection.Defaults()
	if in.ClusterCutoff > 0 {
		opts.ClusterCutoff = in.ClusterCutoff
	}
	if in.TicketCutoff > 0 {
		opts.TicketCutoff = in.TicketCutoff
	}
	if in.MaxTickets > 0 {
		opts.MaxTickets = in.MaxTickets
	}
	req := solveRequest{
		problemRequest: problemRequest{Dir: inputKey(in.Dir, in.Inputs), DB: in.DB, Options: opts},
		Ticket:         in.Ticket,
		Question:       in.Question,
	}
	sel, _, dbNote := s.selectFor(a, &req.problemRequest)
	if req.Ticket == "" {
		req.Ticket = a.p.ticket
	}
	b := s.buildBrief(a, &req, sel, strings.TrimSpace(in.TicketText))

	// The decision goes first, ahead of the brief, so that a model skimming
	// the result cannot miss a decline.
	var head strings.Builder
	switch b.Decision {
	case selection.Declined:
		head.WriteString("ASH stage #4 DECLINED: no precedent supports a reply to this problem. " +
			"Your answer must say so first, say what is missing and what would change it; " +
			"do not offer a diagnosis as if one were supported.\n")
		if len(b.Actions) > 0 {
			fmt.Fprintf(&head, "The %d obvious action(s) in the brief do not depend on precedents and still go into the reply.\n",
				len(b.Actions))
		}
	case selection.Caveated:
		head.WriteString("ASH stage #4: answerable with caveats. Every caveat below has to be carried into the reply.\n")
	default:
		fmt.Fprintf(&head, "ASH stage #4: %s.\n", b.Decision)
	}
	if dbNote != "" {
		fmt.Fprintf(&head, "History: %s.\n", dbNote)
	}
	head.WriteString("\n")
	text := head.String() + b.Markdown()
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
}

type classifiersIn struct {
	Dir    string   `json:"dir,omitempty" jsonschema:"as given to analyse_collection"`
	Inputs []string `json:"inputs,omitempty" jsonschema:"as given to analyse_collection"`
	Match  string   `json:"match,omitempty" jsonschema:"keep classifiers whose name or title contains this text (case-insensitive)"`
	All    bool     `json:"all,omitempty" jsonschema:"include classifiers that were not applicable or could not be evaluated"`
	Detail bool     `json:"detail,omitempty" jsonschema:"include every group's modifier degrees and measured value"`
}

type verdictOut struct {
	Name       string  `json:"name"`
	Title      string  `json:"title"`
	Label      string  `json:"label"`
	Confidence float64 `json:"confidence"`
	Reason     string  `json:"reason,omitempty"`
	Groups     any     `json:"groups,omitempty"`
}

type classifiersOut struct {
	Total       int          `json:"total"`
	Classifiers []verdictOut `json:"classifiers"`
}

func (s *server) toolClassifiers(_ context.Context, _ *mcp.CallToolRequest, in classifiersIn) (*mcp.CallToolResult, classifiersOut, error) {
	a, _, err := s.analysis(inputKey(in.Dir, in.Inputs), false)
	if err != nil {
		return nil, classifiersOut{}, err
	}
	match := strings.ToLower(in.Match)
	out := classifiersOut{Total: len(a.p.results), Classifiers: []verdictOut{}}
	for _, r := range a.p.results {
		if !in.All && (!r.Applicable || r.Unknown) {
			continue
		}
		if match != "" && !strings.Contains(strings.ToLower(r.Name+" "+r.Title), match) {
			continue
		}
		v := verdictOut{Name: r.Name, Title: r.Title, Label: r.Label(), Confidence: r.Confidence, Reason: r.Reason}
		if in.Detail {
			v.Groups = r.Groups
		}
		out.Classifiers = append(out.Classifiers, v)
	}
	return nil, out, nil
}

type featureIn struct {
	Dir       string   `json:"dir,omitempty" jsonschema:"as given to analyse_collection"`
	Inputs    []string `json:"inputs,omitempty" jsonschema:"as given to analyse_collection"`
	Select    string   `json:"select" jsonschema:"a feature selector, e.g. os.cpu.util, mysql.threads_running.p95, disk.*.util"`
	MaxPoints int      `json:"max_points,omitempty" jsonschema:"thin each series to about this many points (default 60, 0 or negative for the default)"`
}

type featureOut struct {
	Select string         `json:"select"`
	Total  int            `json:"total"`
	Values []featureValue `json:"values"`
}

func (s *server) toolFeature(_ context.Context, _ *mcp.CallToolRequest, in featureIn) (*mcp.CallToolResult, featureOut, error) {
	if in.MaxPoints <= 0 {
		in.MaxPoints = 60
	}
	total, vals, err := s.feature(inputKey(in.Dir, in.Inputs), in.Select, in.MaxPoints)
	if err != nil {
		return nil, featureOut{}, err
	}
	return nil, featureOut{in.Select, total, vals}, nil
}

type searchIn struct {
	Query string `json:"query" jsonschema:"text to look for in names, titles, docs and tags (case-insensitive); empty lists everything"`
	Kind  string `json:"kind,omitempty" jsonschema:"feature, classifier, cluster or action; empty searches all four"`
	Limit int    `json:"limit,omitempty" jsonschema:"maximum matches (default 30)"`
}

type ruleMatch struct {
	Kind  string   `json:"kind"`
	Name  string   `json:"name"`
	Title string   `json:"title,omitempty"`
	Doc   string   `json:"doc,omitempty"`
	Pack  string   `json:"pack"`
	Tags  []string `json:"tags,omitempty"`
}

type searchOut struct {
	Total   int         `json:"total"`
	Matches []ruleMatch `json:"matches"`
}

// firstSentence keeps search results short; describe_rule has the rest.
func firstSentence(doc string) string {
	doc = strings.Join(strings.Fields(doc), " ")
	if i := strings.Index(doc, ". "); i >= 0 {
		return doc[:i+1]
	}
	return doc
}

func (s *server) toolSearch(_ context.Context, _ *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, searchOut, error) {
	cat, err := s.catalogue()
	if err != nil {
		return nil, searchOut{}, err
	}
	kind, err := ruleKind(in.Kind)
	if err != nil {
		return nil, searchOut{}, err
	}
	if in.Limit <= 0 {
		in.Limit = 30
	}
	q := strings.ToLower(strings.TrimSpace(in.Query))
	out := searchOut{Matches: []ruleMatch{}}
	add := func(m ruleMatch, doc string) {
		if kind != "" && kind != m.Kind {
			return
		}
		hay := strings.ToLower(strings.Join(append([]string{m.Name, m.Title, doc}, m.Tags...), " "))
		if q != "" && !strings.Contains(hay, q) {
			return
		}
		out.Total++
		if len(out.Matches) < in.Limit {
			m.Doc = firstSentence(doc)
			out.Matches = append(out.Matches, m)
		}
	}
	for _, f := range cat.Features {
		add(ruleMatch{Kind: "feature", Name: f.Name, Pack: f.Pack, Tags: f.Tags}, f.Doc)
	}
	for _, c := range cat.Classifiers {
		add(ruleMatch{Kind: "classifier", Name: c.Name, Title: c.Title, Pack: c.Pack, Tags: c.Tags}, c.Doc)
	}
	for _, c := range cat.Clusters {
		add(ruleMatch{Kind: "cluster", Name: c.Name, Title: c.Title, Pack: c.Pack, Tags: c.Tags}, c.Doc)
	}
	for _, a := range cat.Actions {
		add(ruleMatch{Kind: "action", Name: a.Name, Title: a.Title, Pack: a.Pack, Tags: a.Labels}, a.Why)
	}
	return nil, out, nil
}

// ruleKind accepts the singular, the plural and the CLI's spelling.
func ruleKind(k string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "":
		return "", nil
	case "feature", "features", "rule", "rules":
		return "feature", nil
	case "classifier", "classifiers":
		return "classifier", nil
	case "cluster", "clusters":
		return "cluster", nil
	case "action", "actions":
		return "action", nil
	}
	return "", fmt.Errorf("unknown kind %q: use feature, classifier, cluster or action", k)
}

type describeIn struct {
	Name string `json:"name" jsonschema:"the rule's name, e.g. saturation.cpu or cluster.io_bound_pileup"`
	Kind string `json:"kind,omitempty" jsonschema:"feature, classifier, cluster or action; needed only when a name is used by more than one"`
}

func (s *server) toolDescribe(_ context.Context, _ *mcp.CallToolRequest, in describeIn) (*mcp.CallToolResult, any, error) {
	cat, err := s.catalogue()
	if err != nil {
		return nil, nil, err
	}
	kind, err := ruleKind(in.Kind)
	if err != nil {
		return nil, nil, err
	}
	type hit struct {
		Kind       string `json:"kind"`
		Definition any    `json:"definition"`
	}
	var hits []hit
	for _, f := range cat.Features {
		if f.Name == in.Name && (kind == "" || kind == "feature") {
			hits = append(hits, hit{"feature", f})
		}
	}
	for _, c := range cat.Classifiers {
		if c.Name == in.Name && (kind == "" || kind == "classifier") {
			hits = append(hits, hit{"classifier", c})
		}
	}
	for _, c := range cat.Clusters {
		if c.Name == in.Name && (kind == "" || kind == "cluster") {
			hits = append(hits, hit{"cluster", c})
		}
	}
	for _, a := range cat.Actions {
		if a.Name == in.Name && (kind == "" || kind == "action") {
			hits = append(hits, hit{"action", a})
		}
	}
	if len(hits) == 0 {
		return nil, nil, fmt.Errorf("no rule named %q; search_rules finds names", in.Name)
	}
	body, err := json.MarshalIndent(hits, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(body)}}}, nil, nil
}

type browseIn struct {
	Path string `json:"path,omitempty" jsonschema:"the directory to list (default: where ASH runs)"`
}

func (s *server) toolBrowse(_ context.Context, _ *mcp.CallToolRequest, in browseIn) (*mcp.CallToolResult, *listing, error) {
	l, err := browse(in.Path)
	return nil, l, err
}

// ---------------------------------------------------------------------------
// the stage #5 prompt
// ---------------------------------------------------------------------------

// promptDiagnose hands the host model the same instructions `ashx solve`
// gives the configured one, and tells it where its evidence comes from.
func (s *server) promptDiagnose(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	dir := strings.TrimSpace(req.Params.Arguments["dir"])
	if dir == "" {
		return nil, fmt.Errorf("dir is required")
	}
	o := s.base
	system := brief.SystemPrompt
	if cfg, err := loadConfig(&o); err == nil {
		if sp, err := systemPrompt(cfg, &o); err == nil {
			system = sp
		}
	}
	var b strings.Builder
	b.WriteString(system)
	if lines := strings.Split(dir, "\n"); len(lines) > 1 {
		fmt.Fprintf(&b, "\n\n---\n\nCall the ASH tool analyse_collection with inputs %q", lines)
	} else {
		fmt.Fprintf(&b, "\n\n---\n\nCall the ASH tool analyse_collection with dir %q", dir)
	}
	if q := strings.TrimSpace(req.Params.Arguments["question"]); q != "" {
		fmt.Fprintf(&b, " and question %q", q)
	}
	b.WriteString(". Its result is the brief referred to above. Use classifier_verdicts and feature_series " +
		"only to check or sharpen what the brief says, never to argue past a declined decision. Then write the reply.")
	return &mcp.GetPromptResult{
		Description: "Diagnose " + dir + " with ASH",
		Messages:    []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: b.String()}}},
	}, nil
}

// inputKey turns a tool's dir and inputs into the analysis form's input: one
// attachment per line, the same key the web interface caches by.
func inputKey(dir string, inputs []string) string {
	all := append([]string(nil), inputs...)
	if strings.TrimSpace(dir) != "" {
		all = append([]string{dir}, all...)
	}
	return strings.Join(all, "\n")
}
