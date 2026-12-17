package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"ash/internal/archive"
	"ash/internal/brief"
	"ash/internal/config"
	"ash/internal/explain"
	"ash/internal/llm"
	"ash/internal/mcpx"
	"ash/internal/selection"
	"ash/internal/store"
)

// ---------------------------------------------------------------------------
// stage #5: talking to a model, with the MCP servers it is allowed to call
// ---------------------------------------------------------------------------

// signalContext cancels on Ctrl-C so that a long model call, or an MCP server
// that has stopped answering, can be interrupted without orphaning the child
// processes the pool started.
func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func loadConfig(o *options) (*config.Config, error) {
	return config.Load(o.configPath)
}

// client builds the LLM client for this invocation: the chosen provider,
// with its fallbacks behind it.
func client(o *options, cfg *config.Config, prefer string) (llm.Client, *config.Provider, error) {
	name := o.provider
	if name == "" {
		name = prefer
	}
	p, err := cfg.Provider(name)
	if err != nil {
		return nil, nil, err
	}
	c, err := oneClient(o, cfg, p)
	if err != nil {
		return nil, nil, err
	}
	var others []llm.Client
	for _, f := range p.Fallback {
		fp, ok := cfg.Providers[f]
		if !ok {
			continue
		}
		// A fallback that cannot be built is skipped: the primary may well
		// be all this run needs, and failing over to a model with no key
		// would only fail again.
		if fc, err := oneClient(o, cfg, fp); err == nil {
			others = append(others, fc)
		}
	}
	out := llm.WithFallback(c, others...)
	if f, ok := out.(*llm.Fallback); ok {
		f.Note = func(msg string) { fmt.Fprintln(os.Stderr, "model fallback: "+msg) }
	}
	return out, p, nil
}

// oneClient builds one provider's client.
func oneClient(o *options, cfg *config.Config, p *config.Provider) (llm.Client, error) {
	key, ok := p.APIKey()
	if !ok && p.BaseURL == "" {
		// A hosted endpoint with no key will fail on the first request with
		// something less helpful than this.
		return nil, fmt.Errorf("provider %q has no credentials: set %s (or store it in Settings → Models)", p.Name, p.KeyEnv())
	}
	hc, err := cfg.HTTPClient(p.Proxy, 0, false)
	if err != nil {
		return nil, fmt.Errorf("provider %q: %w", p.Name, err)
	}
	opts := llm.Options{
		MaxTokens:   p.MaxTokens,
		Effort:      p.Effort,
		Thinking:    p.Thinking,
		Temperature: p.Temperature,
		Headers:     p.Headers,
		Timeout:     time.Duration(o.timeout) * time.Second,
		HTTPClient:  hc,
		Retries:     p.Retries,
	}
	if o.maxTokens > 0 {
		opts.MaxTokens = o.maxTokens
	}
	return llm.New(p.Kind, p.Name, p.Model, p.BaseURL, key, opts)
}

// ---------------------------------------------------------------------------
// ashx config
// ---------------------------------------------------------------------------

func cmdConfig(o *options) error {
	if o.example {
		fmt.Print(config.Example)
		return nil
	}
	cfg, err := loadConfig(o)
	if err != nil {
		return err
	}
	if cfg.Path == "" {
		fmt.Printf("no config found (looked for ./%s, $ASH_CONFIG, ~/.config/ash/%s)\n",
			config.Filename, config.Filename)
		fmt.Println("\nwrite one with:  ashx config -example > " + config.Filename)
		return nil
	}
	fmt.Printf("config: %s\n\n", cfg.Path)

	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "PROVIDER\tKIND\tMODEL\tCREDENTIALS\tENDPOINT")
	for _, name := range cfg.ProviderNames() {
		p := cfg.Providers[name]
		cred := "missing (" + p.KeyEnv() + ")"
		if _, ok := p.APIKey(); ok {
			cred = "ok (" + p.KeyEnv() + ")"
		} else if p.BaseURL != "" {
			cred = "none set"
		}
		mark := name
		if name == cfg.Default {
			mark += " (default)"
		}
		endpoint := p.BaseURL
		if endpoint == "" {
			endpoint = "(provider default)"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", mark, p.Kind, p.Model, cred, endpoint)
	}
	if err := w.Flush(); err != nil {
		return err
	}

	if len(cfg.MCPServers) > 0 {
		fmt.Println()
		w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
		fmt.Fprintln(w, "MCP SERVER\tTRANSPORT\tTARGET\tSTATE")
		for _, name := range cfg.ServerNames() {
			s := cfg.MCPServers[name]
			transport, target := "stdio", s.Command+" "+strings.Join(s.Args, " ")
			if s.URL != "" {
				transport, target = "http", s.URL
			}
			state := "enabled"
			if s.Disabled {
				state = "disabled"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", name, transport, cell(strings.TrimSpace(target)), state)
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	if cfg.Ticket.Tool != "" {
		fmt.Printf("\nticket fetch: %s(%s=<id>)\n", cfg.Ticket.Tool, ticketArg(cfg))
	} else {
		fmt.Printf("\nticket fetch: not configured -- `ashx solve` will need -ticket-file\n")
	}
	return nil
}

func ticketArg(cfg *config.Config) string {
	if cfg.Ticket.Arg != "" {
		return cfg.Ticket.Arg
	}
	return "ticket_id"
}

// ---------------------------------------------------------------------------
// ashx mcp
// ---------------------------------------------------------------------------

func cmdMCP(o *options, args []string) error {
	cfg, err := loadConfig(o)
	if err != nil {
		return err
	}
	if len(cfg.MCPServers) == 0 {
		return fmt.Errorf("no MCP servers configured in %s", orNone(cfg.Path))
	}
	ctx, cancel := signalContext()
	defer cancel()

	if len(args) > 0 && (args[0] == "login" || args[0] == "logout") {
		return mcpLogin(ctx, cfg, o, args)
	}

	var only []string
	if o.server != "" {
		only = strings.Split(o.server, ",")
	}
	pool, err := mcpx.Connect(ctx, cfg, only)
	if err != nil {
		return err
	}
	defer pool.Close()

	if o.call != "" {
		return mcpCall(ctx, pool, o)
	}

	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "SERVER\tTOOL\tDESCRIPTION")
	failed := 0
	for _, s := range pool.Servers() {
		if s.Err != nil {
			failed++
			fmt.Fprintf(w, "%s\t(unavailable)\t%s\n", s.Name, cell(s.Err.Error()))
			continue
		}
		if len(s.Tools) == 0 {
			fmt.Fprintf(w, "%s\t(no tools)\t\n", s.Name)
			continue
		}
		for _, t := range s.Tools {
			fmt.Fprintf(w, "%s\t%s\t%s\n", s.Name, t.Name, cell(oneLine(t.Description)))
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "\n%d of %d server(s) connected, %d tool(s) available\n",
		len(pool.Live()), len(pool.Servers()), len(pool.ToolNames()))
	if failed > 0 {
		return fmt.Errorf("%d MCP server(s) could not be reached", failed)
	}
	return nil
}

func mcpCall(ctx context.Context, pool *mcpx.Pool, o *options) error {
	srv, tool, err := pool.Resolve(o.call)
	if err != nil {
		return err
	}
	input := json.RawMessage(o.args)
	if strings.TrimSpace(o.args) == "" {
		input = json.RawMessage(`{}`)
	}
	out, callErr := srv.Call(ctx, tool, input)
	if out != "" {
		fmt.Println(out)
	}
	return callErr
}

// ---------------------------------------------------------------------------
// ashx ask
// ---------------------------------------------------------------------------

func cmdAsk(o *options, args []string) error {
	question := strings.TrimSpace(strings.Join(args, " "))
	if question == "" {
		return fmt.Errorf("nothing to ask: ashx ask [-provider name] [-tools] \"your question\"")
	}
	cfg, err := loadConfig(o)
	if err != nil {
		return err
	}
	c, p, err := client(o, cfg, "")
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()

	req := llm.Request{
		Prompt:   question,
		System:   o.system,
		MaxSteps: o.maxSteps,
	}
	if o.tools {
		pool, err := mcpx.Connect(ctx, cfg, splitList(o.server))
		if err != nil {
			return err
		}
		defer pool.Close()
		reportUnavailable(pool)
		req.Tools = pool.Tools()
	}
	if o.verbose {
		req.Trace = traceStep
	}

	fmt.Fprintf(os.Stderr, "asking %s (%s)...\n", p.Name, p.Model)
	resp, err := c.Chat(ctx, req)
	if err != nil {
		return err
	}
	return printReply(o, resp)
}

func printReply(o *options, resp *llm.Response) error {
	if o.format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(resp)
	}
	if o.thinking && resp.Thinking != "" {
		fmt.Println("--- reasoning ---")
		fmt.Println(resp.Thinking)
		fmt.Println("--- reply ---")
	}
	fmt.Println(resp.Text)
	switch {
	case resp.Truncated:
		fmt.Fprintln(os.Stderr, "\nwarning: the model still wanted tools after its budget ran out; "+
			"the answer above may be incomplete (raise -max-steps or solve.max_steps)")
	case resp.BudgetUsed:
		fmt.Fprintf(os.Stderr, "\nnote: the model used its whole budget of %d tool calls and was asked to finish; "+
			"the reply is complete but may say what it could not check (raise -max-steps or solve.max_steps for more)\n", len(resp.Steps))
	}
	fmt.Fprintf(os.Stderr, "\n[%s/%s: %d in, %d out",
		resp.Provider, resp.Model, resp.Usage.InputTokens, resp.Usage.OutputTokens)
	if resp.Usage.CacheReadTokens > 0 {
		fmt.Fprintf(os.Stderr, ", %d cached", resp.Usage.CacheReadTokens)
	}
	if n := len(resp.Steps); n > 0 {
		fmt.Fprintf(os.Stderr, ", %d tool call(s)", n)
	}
	fmt.Fprintln(os.Stderr, "]")
	return nil
}

func traceStep(s llm.Step) {
	status := "ok"
	if s.Error != "" {
		status = "error: " + s.Error
	}
	fmt.Fprintf(os.Stderr, "  [tool %d] %s %s -> %s (%s)\n",
		s.N, s.Tool, oneLine(truncateTo(s.Input, 120)), status, s.Duration.Round(time.Millisecond))
}

// traceProgress prints a run as it happens, for `ashx solve -v`: each turn,
// what the model says between calls, and each call with its outcome.
func traceProgress(e llm.Event) {
	switch e.Kind {
	case "turn":
		fmt.Fprintf(os.Stderr, "  [turn %d] asking the model (%d of %d tool calls used)\n", e.Turn, e.Calls, e.MaxSteps)
	case "text":
		fmt.Fprintf(os.Stderr, "  [model] %s\n", oneLine(truncateTo(e.Text, 300)))
	case "thinking":
		fmt.Fprintf(os.Stderr, "  [reasoning] %s\n", oneLine(truncateTo(e.Text, 300)))
	case "call":
		fmt.Fprintf(os.Stderr, "  [tool %d] %s\n", e.Step.N, describeCall(e.Step.Tool, e.Step.Input))
	case "result":
		traceStep(*e.Step)
	}
}

// describeCall says what a tool call asks, in words.
func describeCall(tool, input string) string {
	var in map[string]any
	_ = json.Unmarshal([]byte(input), &in)
	str := func(k string) string {
		if v, ok := in[k]; ok && v != nil {
			return fmt.Sprint(v)
		}
		return ""
	}
	where := ""
	if a := str("attachment"); a != "" {
		where = " in " + a
	}
	switch tool {
	case ashToolPrefix + "analyse_series":
		d := "asks ASH to analyse " + str("select")
		if t := str("threshold"); t != "" {
			d += " (time above " + t + ")"
		}
		return d + where
	case ashToolPrefix + "evaluate":
		return "asks ASH to compute " + str("expr") + where
	case ashToolPrefix + "correlate":
		var cands []string
		if c, ok := in["candidates"].([]any); ok {
			for _, x := range c {
				cands = append(cands, fmt.Sprint(x))
			}
		}
		return "asks ASH what moves with " + str("metric") + ": " + strings.Join(cands, ", ") + where
	case ashToolPrefix + "classifier_verdicts":
		d := "asks ASH for the classifier verdicts"
		if m := str("match"); m != "" {
			d += " matching \"" + m + "\""
		}
		return d + where
	case ashToolPrefix + "explain_cluster":
		return "asks ASH why " + str("cluster") + " matched or not"
	case ashToolPrefix + "search_rules":
		return "searches ASH's rules for \"" + str("query") + "\""
	case ashToolPrefix + "describe_rule":
		return "asks ASH what " + str("name") + " is"
	}
	for _, k := range []string{"ticket_id", "ticket", "number", "id"} {
		if v := str(k); v != "" {
			return "reads ticket " + v + " (" + tool + ")"
		}
	}
	return "calls " + tool + " " + oneLine(truncateTo(input, 160))
}

// ---------------------------------------------------------------------------
// ashx solve
// ---------------------------------------------------------------------------

// allowedTickets are the tickets a reply may read: the new one and the
// precedents stage #4 selected. Nothing else is evidence for this problem.
func allowedTickets(ticket string, sel *selection.Selection) []string {
	var out []string
	if ticket != "" {
		out = append(out, ticket)
	}
	for _, c := range sel.Selected {
		out = append(out, c.Ticket)
	}
	return out
}

// guardedTools is what the model may call while drafting a reply: the ticket
// tool, restricted to the allowed tickets, and -- only with all -- every other
// tool the configured servers offer. It returns the ticket tool's name as the
// model sees it, or "" when none is configured or reachable.
//
// The restriction is enforced here rather than requested in the prompt. ASH's
// point is to bound the problem before a model sees it; a model that can read
// any ticket can go and find a different, more convenient precedent.
func guardedTools(pool *mcpx.Pool, cfg *config.Config, allowed []string, all bool) ([]llm.Tool, string) {
	var ticketName string
	if cfg.Ticket.Tool != "" {
		if srv, tool, err := pool.Resolve(cfg.Ticket.Tool); err == nil {
			ticketName = mcpx.QualifiedName(srv.Name, tool)
		}
	}
	var out []llm.Tool
	for _, t := range pool.Tools() {
		switch {
		case t.Name == ticketName:
			out = append(out, guardTicketTool(t, ticketArg(cfg), allowed))
		case all:
			out = append(out, t)
		}
	}
	return out, ticketName
}

func normTicket(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

// guardTicketTool wraps the ticket tool so that it refuses any ticket outside
// allowed. The refusal goes back to the model as the tool's error, which tells
// it what it may read instead.
func guardTicketTool(t llm.Tool, arg string, allowed []string) llm.Tool {
	ok := map[string]bool{}
	for _, a := range allowed {
		ok[normTicket(a)] = true
	}
	list := strings.Join(allowed, ", ")
	inner := t.Call
	t.Description = strings.TrimSpace(t.Description + "\nASH restricts this tool to the tickets of this reply: " + list + ".")
	t.Call = func(ctx context.Context, input json.RawMessage) (string, error) {
		var args map[string]any
		if err := json.Unmarshal(input, &args); err != nil {
			return "", fmt.Errorf("ASH could not read the tool input: %w", err)
		}
		id := normTicket(fmt.Sprint(args[arg]))
		if !ok[id] {
			return "", fmt.Errorf("ASH refused ticket %q: this reply may read only %s", id, list)
		}
		return inner(ctx, input)
	}
	return t
}

func cmdSolve(o *options, args []string) error {
	// Leading arguments that exist on disk are the ticket's captures --
	// directories or archives; whatever follows is the question.
	var inputs []string
	for len(args) > 0 {
		if _, err := os.Stat(args[0]); err != nil {
			break
		}
		inputs, args = append(inputs, args[0]), args[1:]
	}
	fmt.Fprintf(os.Stderr, "reading the captures...\n")
	caps, err := resolveInputs(o, inputs)
	if err != nil {
		return err
	}
	// The ticket is -ticket, else the identifier the inputs' names carry.
	if o.ticket == "" {
		for _, c := range caps {
			if c.Ticket != "" {
				o.ticket = c.Ticket
				break
			}
		}
	}
	cfg, err := loadConfig(o)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()

	// Connect first: fetching the ticket and answering both need the pool,
	// and a config that names servers but cannot reach them should say so
	// before the analysis runs rather than after.
	var pool *mcpx.Pool
	if len(cfg.MCPServers) > 0 {
		pool, err = mcpx.Connect(ctx, cfg, splitList(o.server))
		if err != nil {
			return err
		}
		defer pool.Close()
		reportUnavailable(pool)
	}

	// The customer's own words sharpen the reply but are not needed to
	// analyse the captures, so a ticket that cannot be fetched is a warning.
	ticketText, err := ticketContent(ctx, cfg, pool, o)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v; continuing without the ticket text\n", err)
	}

	var question string
	if len(args) > 0 {
		question = strings.TrimSpace(strings.Join(args, " "))
	}
	if o.question != "" {
		question = o.question
	}

	fmt.Fprintf(os.Stderr, "analysing %d capture(s)...\n", len(caps))
	p, err := analyseCaptures(o, caps)
	if err != nil {
		return err
	}
	if o.ticket != "" {
		p.ticket = o.ticket
	}
	corpus, err := corpusFor(o)
	if err != nil {
		return err
	}
	sel := selection.Select(p.clusters, p.selectionInput(), corpus, o.selectionOptions())

	var tools []llm.Tool
	var ticketTool string
	if pool != nil && (o.tools || o.allTools || cfg.Solve.AllowTools) {
		tools, ticketTool = guardedTools(pool, cfg, allowedTickets(o.ticket, sel), o.allTools)
		if ticketTool == "" {
			fmt.Fprintln(os.Stderr, "warning: no ticket tool is configured (ticket.tool in ash.json), so the model cannot read the precedents")
		}
	}
	// ASH's own tools are always there: they read only this problem.
	tools = append(ashTools(&server{base: *o}, p, nil), tools...)

	b := brief.Build(brief.Input{
		Ticket:      o.ticket,
		Dir:         p.describe(),
		Question:    question,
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
		Asked:       p.askedAbout(ticketText + "\n" + question),
		Explain: func(name string) *explain.Explanation {
			x, err := p.explainCluster(name)
			if err != nil {
				return nil
			}
			return x
		},
		TicketTool: ticketTool,
	})
	system, err := systemPrompt(cfg, o)
	if err != nil {
		return err
	}
	body := b.Markdown()

	if o.showPrompt {
		fmt.Println("=== system ===")
		fmt.Println(system)
		fmt.Println("\n=== brief ===")
		fmt.Println(body)
		return nil
	}
	if o.format == "brief" {
		fmt.Println(body)
		return nil
	}

	// Stage #4 already decided there is nothing to reason from. Asking a
	// model anyway is exactly how a pipeline built to say "I can't" stops
	// being able to, so it takes an explicit flag.
	if sel.Decision == selection.Declined && !o.anyway && !cfg.Solve.AskWithoutPrecedents {
		if err := declined(b, sel); err != nil {
			return err
		}
		return recordTicket(o, caps, b, body, nil)
	}

	c, prov, err := client(o, cfg, cfg.Solve.Provider)
	if err != nil {
		return err
	}
	req := llm.Request{System: system, Prompt: body, MaxSteps: o.maxSteps}
	if req.MaxSteps == 0 {
		req.MaxSteps = cfg.Solve.MaxSteps
	}
	req.Tools = tools
	if o.verbose {
		req.Progress = traceProgress
	}

	fmt.Fprintf(os.Stderr, "asking %s (%s) with %d symptom cluster(s), %d precedent(s), %d tool(s)...\n",
		prov.Name, prov.Model, len(b.Symptoms), len(b.Precedents), len(req.Tools))
	reply, err := checkedChat(ctx, c, req, namesFor(o, p, nil), !o.noCheck,
		func(s string) { fmt.Fprintln(os.Stderr, s) })
	if err != nil {
		return err
	}
	resp := reply.Response
	if o.format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(struct {
			Brief *brief.Brief `json:"brief"`
			Reply *checked     `json:"reply"`
		}{b, reply}); err != nil {
			return err
		}
		return recordTicket(o, caps, b, body, resp)
	}
	printHeader(b)
	if err := printReply(o, resp); err != nil {
		return err
	}
	printUnresolved(reply)
	return recordTicket(o, caps, b, body, resp)
}

// recordTicket stores the new ticket's captures and what stage #5 said about
// it. That is what turns a solved ticket into history: once its resolution is
// recorded (ashx annotate), it is a precedent for the next one. It runs after
// the reply is printed, because storing reads every feature and takes a while.
//
// The ticket was excluded from its own selection, so storing it first would
// not have changed the answer; doing it last keeps the answer first.
func recordTicket(o *options, caps []archive.Capture, b *brief.Brief, body string, resp *llm.Response) error {
	switch {
	case o.noStore:
		return nil
	case o.ticket == "":
		fmt.Fprintln(os.Stderr, "\nnot stored: no ticket identifier (give -ticket, or name the archive CS0012345_...)")
		return nil
	}
	db, err := store.Open(o.db)
	if err != nil {
		return fmt.Errorf("storing %s: %w", o.ticket, err)
	}
	defer db.Close()
	rules, err := loadStoreRules(o)
	if err != nil {
		return err
	}
	reply := store.Reply{Ticket: o.ticket, Decision: string(b.Decision), Brief: body}
	for _, pr := range b.Precedents {
		reply.Precedents = append(reply.Precedents, pr.Ticket)
	}
	if resp != nil {
		reply.Text, reply.Provider, reply.Model = resp.Text, resp.Provider, resp.Model
	}
	for _, cp := range caps {
		fmt.Fprintf(os.Stderr, "storing %s under %s...\n", cp.Name, o.ticket)
		res, err := rules.store(db, o, cp, o.ticket)
		if err != nil {
			return fmt.Errorf("storing %s: %w", cp.Name, err)
		}
		reply.RunIDs = append(reply.RunIDs, res.RunID)
	}
	id, err := db.SaveReply(reply)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "stored %s in %s: %d capture(s), reply #%d. Record how it was resolved with "+
		"ashx annotate -ticket %s -resolution \"...\"\n", o.ticket, o.db, len(caps), id, o.ticket)
	return nil
}

func printHeader(b *brief.Brief) {
	fmt.Printf("ticket:   %s\n", orNone(b.Ticket))
	fmt.Printf("decision: %s\n", b.Decision)
	if len(b.Precedents) > 0 {
		var names []string
		for _, p := range b.Precedents {
			names = append(names, fmt.Sprintf("%s (%.0f%%)", p.Ticket, p.Relevance*100))
		}
		fmt.Printf("based on: %s\n", strings.Join(names, ", "))
	}
	fmt.Println(strings.Repeat("-", 72))
}

// declined prints ASH's own refusal. It deliberately reads like an answer,
// because it is one.
func declined(b *brief.Brief, sel *selection.Selection) error {
	fmt.Printf("ticket:   %s\n", orNone(b.Ticket))
	fmt.Printf("decision: %s\n", sel.Decision)
	fmt.Println(strings.Repeat("-", 72))
	fmt.Println("I'm sorry Dave, I'm afraid I can't do that.")
	fmt.Println()
	fmt.Println("ASH analysed the collection but has no basis for a reply, so it has not")
	fmt.Println("asked a model to produce one.")
	if len(sel.Reasons) > 0 {
		fmt.Println()
		for _, r := range sel.Reasons {
			fmt.Printf("  - %s\n", wrapIndent(r, 70, "    "))
		}
	}
	if len(b.Actions) > 0 {
		fmt.Println("\nNone of that stops these from being worth doing. They rest on rules")
		fmt.Println("applied to every server, or on evidence one step from the fix, not on")
		fmt.Println("a precedent:")
		printActions(b.Actions)
	}
	if len(b.Symptoms) > 0 {
		fmt.Println("\nThe analysis itself is not empty -- these shapes did match:")
		for _, f := range b.Symptoms {
			fmt.Printf("  - %s  %s (%.0f%%)\n", f.Cluster, f.Title, f.Degree*100)
		}
		fmt.Println("\nWhat is missing is a stored ticket resembling them closely enough to")
		fmt.Println("reason from. Store and annotate more tickets, or answer this one by hand.")
	}
	fmt.Println("\nTo ask the model anyway, with the brief stating plainly that there are no")
	fmt.Println("precedents:  ashx solve ... -anyway")
	return nil
}

// ticketContent gets the customer's own words, from a file or over MCP.
func ticketContent(ctx context.Context, cfg *config.Config, pool *mcpx.Pool, o *options) (string, error) {
	if o.ticketFile != "" {
		b, err := os.ReadFile(o.ticketFile)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	if o.ticket == "" || cfg.Ticket.Tool == "" || pool == nil {
		return "", nil
	}
	srv, tool, err := pool.Resolve(cfg.Ticket.Tool)
	if err != nil {
		return "", fmt.Errorf("ticket fetch: %w", err)
	}
	args := map[string]any{}
	for k, v := range cfg.Ticket.Args {
		args[k] = v
	}
	args[ticketArg(cfg)] = o.ticket
	input, err := json.Marshal(args)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(os.Stderr, "fetching %s via %s...\n", o.ticket, mcpx.QualifiedName(srv.Name, tool))
	out, err := srv.Call(ctx, tool, input)
	if err != nil {
		return "", fmt.Errorf("ticket fetch: %w", err)
	}
	return out, nil
}

func systemPrompt(cfg *config.Config, o *options) (string, error) {
	path := o.systemFile
	if path == "" && cfg.Solve.SystemPromptFile != "" {
		// A relative file is found in the working directory, as before, or
		// beside ash.json, where the web interface writes it.
		path = cfg.Solve.SystemPromptFile
		if _, err := os.Stat(path); err != nil {
			path = promptPath(cfg, path)
		}
	}
	prompt := brief.SystemPrompt
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		prompt = string(b)
	}
	// The length comes last, so it is the instruction the model reads
	// closest to the brief.
	level := o.brevity
	if level == "" {
		level = cfg.Solve.Brevity
	}
	rule, err := brief.BrevityRule(level)
	if err != nil {
		return "", err
	}
	if cfg.Language != "" {
		prompt = strings.TrimRight(prompt, "\n") + fmt.Sprintf("\n\nWrite the reply in %s. Keep commands, configuration, metric and rule names, queries and log lines exactly as they are.\n", cfg.Language)
	}
	if rule != "" {
		prompt = strings.TrimRight(prompt, "\n") + "\n\n" + rule + "\n"
	}
	return prompt, nil
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func reportUnavailable(pool *mcpx.Pool) {
	for _, s := range pool.Servers() {
		if s.Err != nil {
			fmt.Fprintf(os.Stderr, "warning: MCP server %q unavailable: %v\n", s.Name, s.Err)
		}
	}
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateTo(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// mcpLogin runs `ashx mcp login [server]` or `ashx mcp logout [server]` for a
// server with OAuth configured. Without a name it takes the one server that
// has auth.
func mcpLogin(ctx context.Context, cfg *config.Config, o *options, args []string) error {
	name := o.server
	if len(args) > 1 {
		name = args[1]
	}
	if name == "" {
		var withAuth []string
		for _, n := range cfg.ServerNames() {
			if cfg.MCPServers[n].Auth != nil {
				withAuth = append(withAuth, n)
			}
		}
		switch len(withAuth) {
		case 0:
			return fmt.Errorf("no MCP server in %s has \"auth\" configured", orNone(cfg.Path))
		case 1:
			name = withAuth[0]
		default:
			return fmt.Errorf("several servers have auth (%s): name one, e.g. ashx mcp %s %s",
				strings.Join(withAuth, ", "), args[0], withAuth[0])
		}
	}
	spec, ok := cfg.MCPServers[name]
	if !ok {
		return fmt.Errorf("no MCP server %q (have: %s)", name, strings.Join(cfg.ServerNames(), ", "))
	}
	if spec.Auth == nil {
		return fmt.Errorf("mcp server %q has no \"auth\" configured", name)
	}
	if args[0] == "logout" {
		revoked, err := mcpx.Logout(ctx, spec)
		if err != nil {
			return err
		}
		if revoked != "" {
			revoked = " (" + revoked + ")"
		}
		fmt.Fprintf(os.Stderr, "Forgot the tokens for %s%s.\n", name, revoked)
		return nil
	}
	ask := func(prompt string) (string, error) {
		fmt.Fprint(os.Stderr, prompt)
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return "", fmt.Errorf("reading the address: %w", err)
		}
		return line, nil
	}
	if err := mcpx.Login(ctx, spec, func(s string) { fmt.Fprintln(os.Stderr, s) }, ask); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Logged in to %s. Tokens are stored for this user and renewed automatically; `ashx mcp` lists the tools.\n", name)
	return nil
}

// printUnresolved warns about rule names the reply still has no basis for
// after its revisions: the engineer is the last check, and has to know.
func printUnresolved(r *checked) {
	if len(r.Unresolved) == 0 {
		return
	}
	fmt.Println()
	fmt.Println(strings.Repeat("-", 72))
	fmt.Printf("ASH's check: after %d revision(s) the reply still names rules it had no basis for.\n"+
		"Verify these before sending it:\n", r.Revisions)
	for _, p := range r.Unresolved {
		fmt.Printf("  - %s: %s\n", p.Name, p.Detail)
	}
}
