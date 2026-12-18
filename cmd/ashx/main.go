// Command ashx runs ASH over a ticket's attachments: pt-stalk captures,
// pmm-dumps and MySQL error logs.
//
//	ashx list                                   # what can be extracted
//	ashx list -tags io,saturation
//	ashx describe mysql.status.Threads_running  # show the rule
//	ashx extract -dir notek -select 'os.cpu.*,mysql.innodb.*'
//	ashx extract -dir notek -tags saturation -format json -stats
package main

import (
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	ash "ash"
	"ash/internal/action"
	"ash/internal/archive"
	"ash/internal/classify"
	"ash/internal/cluster"
	"ash/internal/derive"
	"ash/internal/expect"
	"ash/internal/extract"
	"ash/internal/feature"
	"ash/internal/selection"
	"ash/internal/store"
	"ash/internal/summary"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "ashx: "+err.Error())
		os.Exit(1)
	}
}

type options struct {
	dir          string
	clusters     string
	clusterFrom  string
	actions      string
	actionFrom   string
	cutoff       float64
	minConf      float64
	ticketCutoff float64
	minTickets   int
	coverage     float64
	tnorm        string
	tconorm      string
	gate         string
	labels       string
	showRejected bool
	features     bool
	top          int
	k            int
	minRuns      int
	method       string
	minSupport   float64
	minMembers   int
	present      float64
	tolerance    float64
	saveTo       string
	requireShare bool
	latest       bool
	summary      string
	resolution   string
	db           string
	ticket       string
	notes        string
	replace      bool
	run          int64
	packs        []store.Pack
	classifiers  string
	clsFrom      string
	vector       bool
	evidence     bool
	rulesFrom    string
	rules        string
	sel          string
	tags         string
	typ          string
	pack         string
	format       string
	all          bool
	series       bool
	stats        bool
	missing      bool
	limit        int

	// stage #5: models, MCP servers and the solve loop
	configPath string
	provider   string
	server     string
	call       string
	args       string
	tools      bool
	allTools   bool
	system     string
	systemFile string
	question   string
	ticketFile string
	showPrompt bool
	anyway     bool
	noStore    bool
	noCheck    bool
	verbose    bool
	thinking   bool
	example    bool
	maxSteps   int
	maxTokens  int
	timeout    int

	// the web interface
	listen  string
	casesDB string

	// archives and PMM dumps
	unpackDir string
	brevity   string
	service   string
	attach    string
}

func run(args []string) error {
	if len(args) == 0 {
		usage()
		return nil
	}
	cmd := args[0]
	fl := flag.NewFlagSet("ashx "+cmd, flag.ContinueOnError)
	var o options
	fl.StringVar(&o.dir, "dir", ".", "extract/classify/info: one attachment -- a pt-stalk directory or archive, a pmm-dump, or a MySQL error log")
	fl.StringVar(&o.rules, "rules", "", "load feature rule packs from this directory (default: ./features if present, else the packs embedded in the binary)")
	fl.StringVar(&o.classifiers, "classifiers", "", "load classifier packs from this directory (default: ./classifiers if present, else embedded)")
	fl.BoolVar(&o.vector, "vector", false, "classify: emit the flat classifier.modifier -> degree vector that stage #3 consumes")
	fl.BoolVar(&o.evidence, "evidence", false, "classify: show the statistics behind each verdict")
	fl.StringVar(&o.db, "db", "ash.db", "SQLite database for stored runs")
	fl.StringVar(&o.ticket, "ticket", "", "store/vector: ticket identifier (default: the ticket number the input names start with, else the input's name)")
	fl.StringVar(&o.notes, "notes", "", "store: free-text note kept with the run")
	fl.BoolVar(&o.replace, "replace", false, "store: overwrite an existing run with the same ticket, collection and packs")
	fl.Int64Var(&o.run, "run", 0, "vector: read a specific run id instead of the ticket's latest")
	fl.StringVar(&o.clusters, "clusters", "", "load cluster packs from this directory (default: ./clusters if present, else embedded)")
	fl.StringVar(&o.actions, "actions", "", "load obvious-action packs from this directory (default: ./actions if present, else embedded)")
	fl.Float64Var(&o.cutoff, "cutoff", 0.4, "match: membership below which a cluster is not acted on")
	fl.StringVar(&o.gate, "gate", "", "clusters: how required members are enforced -- hard (veto below the floor, full above it) or soft (veto below, ramp in up to 0.5)")
	fl.StringVar(&o.labels, "labels", "labels.json", "eval: the hand-labelled tickets to score clustering against")
	fl.Float64Var(&o.minConf, "min-confidence", 0, "match: reject cluster matches resting on less evidence than this")
	fl.IntVar(&o.top, "top", 10, "match: how many precedent tickets to propose")
	fl.Float64Var(&o.ticketCutoff, "ticket-cutoff", 0, "select: relevance a stored ticket needs to be selected (default 0.5)")
	fl.IntVar(&o.minTickets, "min-tickets", 0, "select: precedents wanted before a reply counts as well supported (default 2)")
	fl.Float64Var(&o.coverage, "require-coverage", 0, "select: share of the new problem's cluster mass the selection must account for (default 0.6)")
	fl.StringVar(&o.tnorm, "tnorm", "", "select: fuzzy intersection -- min, product or lukasiewicz")
	fl.StringVar(&o.tconorm, "tconorm", "", "select: fuzzy union -- max, probor or lukasiewicz")
	fl.BoolVar(&o.features, "features", false, "show: include the stored features, not just the classifiers")
	fl.BoolVar(&o.showRejected, "rejected", false, "select: also list the tickets that were considered and why they were not selected")
	fl.BoolVar(&o.requireShare, "require-shared", false, "match: only propose tickets that share a matched cluster")
	fl.BoolVar(&o.latest, "latest", true, "match/cluster: use only the newest run per ticket")
	fl.IntVar(&o.k, "k", 0, "cluster: number of groups to propose (0 = one per four runs)")
	fl.StringVar(&o.method, "method", "kmedoids", "cluster: discovery method -- kmedoids (one group per run), itemsets (modifiers present together; groups may overlap) or both")
	fl.IntVar(&o.minMembers, "min-members", 0, "cluster: with -method itemsets, the smallest signature proposed (default 2; 1 allows single-classifier shapes)")
	fl.Float64Var(&o.present, "present", 0, "cluster: degree at which a modifier counts as present for discovery (default 0.5)")
	fl.Float64Var(&o.tolerance, "tolerance", 0, "cluster: with -method itemsets, share of a group's runs a supporting member may be missing from (default 0.2)")
	fl.Float64Var(&o.minSupport, "min-support", 0, "cluster: with -method itemsets, share of stored runs a group needs (default 0.1, never fewer than two runs)")
	fl.IntVar(&o.minRuns, "min-runs", 0, "cluster: stored runs required before discovery will propose anything (default 6)")
	fl.StringVar(&o.saveTo, "save", "", "cluster: write the proposed pack to this file")
	fl.StringVar(&o.summary, "summary", "", "annotate: one-line description of the ticket")
	fl.StringVar(&o.resolution, "resolution", "", "annotate: what the ticket turned out to be and how it was fixed")
	fl.StringVar(&o.sel, "select", "", "comma-separated feature selectors; globs and .accessor suffixes allowed")
	fl.StringVar(&o.tags, "tags", "", "comma-separated tag filter (any match)")
	fl.StringVar(&o.typ, "type", "", "filter by feature type: bool|numeric|string|timeseries|enum")
	fl.StringVar(&o.pack, "pack", "", "filter by rule pack (glob)")
	fl.StringVar(&o.format, "format", "table", "output format: table|json|csv")
	fl.BoolVar(&o.all, "all", false, "include bulk features (wildcard rules with hundreds of instances)")
	fl.BoolVar(&o.series, "series", false, "include raw series points in json output")
	fl.BoolVar(&o.stats, "stats", false, "include the derived accessors (avg/min/max/p95/slope/...) for every time-series")
	fl.BoolVar(&o.missing, "missing", true, "report features that could not be extracted")
	fl.IntVar(&o.limit, "limit", 0, "stop after N features (0 = no limit)")
	fl.StringVar(&o.configPath, "config", "", "ash.json to read (default: ./ash.json, $ASH_CONFIG, ~/.config/ash/ash.json)")
	fl.StringVar(&o.provider, "provider", "", "ask/solve: which configured LLM to use")
	fl.StringVar(&o.server, "server", "", "mcp/ask/solve: limit to these MCP servers (comma-separated)")
	fl.StringVar(&o.call, "call", "", "mcp: call this tool, as server.tool")
	fl.StringVar(&o.args, "args", "", "mcp: JSON arguments for -call")
	fl.BoolVar(&o.tools, "tools", false, "ask/solve: let the model read tickets with the configured ticket tool (solve: only this ticket and the selected precedents)")
	fl.BoolVar(&o.allTools, "all-tools", false, "solve: also give the model every other configured MCP tool (the ticket tool stays restricted)")
	fl.StringVar(&o.system, "system", "", "ask: system prompt")
	fl.StringVar(&o.systemFile, "system-file", "", "solve: replace the built-in instructions with this file")
	fl.StringVar(&o.question, "question", "", "solve: a specific question to answer, beyond diagnosing the collection")
	fl.StringVar(&o.ticketFile, "ticket-file", "", "solve: read the ticket text from a file instead of fetching it over MCP")
	fl.BoolVar(&o.showPrompt, "show-prompt", false, "solve: print the system prompt and brief, and stop")
	fl.BoolVar(&o.anyway, "anyway", false, "solve: ask the model even when stage #4 found no precedents")
	fl.StringVar(&o.brevity, "brevity", "", "solve: reply length -- normal, brief (about 250 words) or terse (about 120); default solve.brevity")
	fl.BoolVar(&o.noCheck, "no-check", false, "solve: do not check the reply's rule names, nor send a draft back that names rules it had no basis for")
	fl.BoolVar(&o.noStore, "no-store", false, "solve: do not store the new ticket's captures and reply in -db")
	fl.BoolVar(&o.verbose, "v", false, "ask/solve: trace tool calls as they happen")
	fl.BoolVar(&o.thinking, "show-thinking", false, "ask/solve: print the model's reasoning summary before the reply")
	fl.BoolVar(&o.example, "example", false, "config: print a starter ash.json")
	fl.IntVar(&o.maxSteps, "max-steps", 0, "ask/solve: cap the tool-calling loop (default 12)")
	fl.IntVar(&o.maxTokens, "max-tokens", 0, "ask/solve: cap the reply length (default 16000)")
	fl.IntVar(&o.timeout, "timeout", 0, "ask/solve: per-request timeout in seconds (default 600)")
	fl.StringVar(&o.casesDB, "cases", "", "serve/investigate: SQLite file cases are kept in (default agents.cases_db, else ash-cases.db)")
	fl.StringVar(&o.listen, "listen", "127.0.0.1:8347", "serve: address the web interface listens on")
	fl.StringVar(&o.service, "service", "", "extract/classify/info: the MySQL service to read from a pmm-dump that holds several")
	fl.StringVar(&o.attach, "attachment", "", "extract/classify/info: which attachment to read when -dir holds several (a part of its name)")
	fl.StringVar(&o.unpackDir, "unpack-dir", "", "where archives are unpacked, once per content (default: the user cache directory)")
	if err := fl.Parse(args[1:]); err != nil {
		return err
	}

	switch cmd {
	case "list":
		return cmdList(&o)
	case "describe":
		return cmdDescribe(&o, fl.Args())
	case "extract":
		return cmdExtract(&o, fl.Args())
	case "accessors":
		for _, a := range derive.Accessors {
			fmt.Println(a)
		}
		fmt.Println("pNN (any percentile, e.g. p99.9)")
		return nil
	case "validate":
		return cmdValidate(&o)
	case "classify":
		return cmdClassify(&o, fl.Args())
	case "classifiers":
		return cmdClassifiers(&o)
	case "store":
		return cmdStore(&o, fl.Args())
	case "runs":
		return cmdRuns(&o)
	case "vector":
		return cmdVector(&o)
	case "sql":
		return cmdSQL(&o, fl.Args())
	case "actions":
		return cmdActions(&o)
	case "clusters":
		return cmdClusters(&o)
	case "cluster":
		return cmdCluster(&o)
	case "rules":
		return cmdRules(&o)
	case "eval":
		return cmdEval(&o)
	case "explain":
		return cmdExplain(&o, fl.Args())
	case "match":
		return cmdMatch(&o, fl.Args())
	case "annotate":
		return cmdAnnotate(&o)
	case "select":
		return cmdSelect(&o, fl.Args())
	case "show":
		return cmdShow(&o, fl.Args())
	case "info":
		return cmdInfo(&o)
	case "queries":
		return cmdQueries(&o)
	case "config":
		return cmdConfig(&o)
	case "mcp":
		return cmdMCP(&o, fl.Args())
	case "ask":
		return cmdAsk(&o, fl.Args())
	case "solve":
		return cmdSolve(&o, fl.Args())
	case "skills":
		return cmdSkills(&o, fl.Args())
	case "investigate":
		return cmdInvestigate(&o, fl.Args())
	case "serve", "web":
		return cmdServe(&o)
	case "mcp-server":
		return cmdMCPServer(&o)
	case "help", "-h", "--help":
		usage()
		return nil
	}
	return fmt.Errorf("unknown command %q (try: list, describe, extract, accessors, validate, info)", cmd)
}

func usage() {
	fmt.Print(`ashx -- ASH: features, classifiers, clusters, precedent selection and the drafted reply

stage #1, features:
  ashx list      [-tags ...] [-type ...] [-pack ...] [-select glob] [-all]
  ashx describe  <feature>
  ashx extract   -dir <attachment> [-select ...] [-tags ...] [-format table|json|csv]
                 [-series] [-stats] [-all]
  ashx accessors
  ashx info      -dir <attachment>
  ashx queries   -dir <attachment> [-all] [-format json]
                 the statements the capture shows -- processlist, InnoDB
                 status, error-log deadlocks, slow log -- each distinct
                 statement once, with how it ran and its flags

  extract, classify and info read one attachment: a pt-stalk directory or
  archive, a pmm-dump (-service picks the MySQL service when it holds several)
  or a MySQL error log of any version. When -dir holds several (a ticket
  folder or archive), -attachment picks one by name.

stage #2, classifiers:
  ashx classifiers [-tags ...] [-pack ...] [-select glob]
  ashx describe    <classifier>
  ashx classify  -dir <attachment> [-select ...] [-tags ...] [-pack ...]
                 [-format table|json|csv] [-evidence] [-vector]

storage (the history stage #3 clusters over: which ticket had what):
  ashx store   -db ash.db [-ticket ID] <input> [<input> ...] [-series] [-replace]

  A ticket has one or more attachments, of three kinds: pt-stalk captures,
  pmm-dumps (one attachment per MySQL service) and MySQL error logs (any
  version, plain or gzipped). An input is any of them -- a directory, an
  archive (.tar.gz, .tgz, .tar.bz2, .tar, .zip) or a file -- or a folder or
  archive holding several. They may come from different moments: each keeps
  its time span, and they are read together by kind (see README). Without
  -ticket each takes the ticket its name starts with
  (CS0036004_node1.tar.gz -> CS0036004), else its directory name. Archives
  are unpacked once into the cache (-unpack-dir to move it).
  ashx runs    [-db ash.db] [-ticket ID]
  ashx show    -ticket ID [-db ash.db] [-run N] [-features] [-select glob]
               [-evidence] [-all] [-format json|csv]
  ashx vector  -db ash.db -ticket ID
  ashx sql     -db ash.db "SELECT ..."

stage #3, clusters:
  ashx clusters  [-tags ...] [-pack ...]
  ashx match     [-db cases.db] [-cutoff 0.4] <input> [<input> ...]
  ashx explain   [-select cluster.a,cluster.b] [-format json] <input> [<input> ...]
                 why each matched cluster was selected: every member, how much
                 it counted, the value its classifier judged and the stretches
                 of the capture in which the condition held
  ashx rules     -db cases.db [-limit N] [-format json]
  ashx cluster   -db cases.db [-method kmedoids|itemsets|both] [-k N] [-min-runs N] [-min-support F] [-min-members N] [-present F] [-tolerance F] [-save clusters/discovered.json]
  ashx annotate  -ticket ID -summary "..." -resolution "..."
  ashx eval      -db cases.db [-labels labels.json] [-gate hard|soft|compare] [-format json]
                 replay hand-labelled tickets, each left out of the corpus, and
                 score the clusters they matched and the precedents proposed
                 against the labels (see labels.example.json)

obvious actions (against good practice, or a remedy one step from the evidence;
reported by match, select, solve, the web interface and the MCP tools whether
or not stage #4 finds a precedent):
  ashx actions   [-tags ...] [-pack ...] [-select glob] [-format json]

stage #4, selecting the tickets needed to form a reply:
  ashx select    -db cases.db [-cutoff 0.4] <input> [<input> ...]
                 [-ticket-cutoff 0.5] [-require-coverage 0.6] [-min-tickets 2]
                 [-tnorm min|product|lukasiewicz] [-tconorm max|probor|lukasiewicz]
                 [-rejected] [-format json]

stage #5, asking a model to draft the reply:
  ashx config    [-example]
  ashx mcp       [-server a,b] [-call server.tool -args '{"k":"v"}']
  ashx mcp login [server]    log in to an MCP server that wants OAuth (opens
                             the browser once; tokens are kept and renewed)
  ashx mcp logout [server]   forget its tokens
  ashx ask       [-provider claude] [-tools] [-v] "question"
  ashx solve     -db cases.db [-ticket <id>] <input> [<input> ...] ["question"]
                 [-provider claude] [-tools] [-all-tools] [-ticket-file t.txt]
                 [-show-prompt] [-anyway] [-no-store] [-v] [-show-thinking]
                 [-format table|json|brief]

  solve fetches the ticket over MCP, runs stages #1 to #4 over every capture
  (a ticket's profile is each cluster at its strongest in any capture), and
  hands the model the findings, the obvious actions and the precedents with
  why they matched. With -tools the model can read tickets through the
  configured ticket tool -- but only this ticket and the selected precedents;
  ASH refuses any other. When stage #4 declines, solve declines too and does
  not call the model; -anyway overrides that. Afterwards the ticket's captures
  and the reply are stored in -db (unless -no-store), so that once its
  resolution is recorded it becomes a precedent.

cases worked by agents (planner, workers, reporter; the engineer steers):
  ashx investigate <attachment>... [question] [-ticket CS0012345] [-ticket-file f]
                 [-anyway] [-cases ash-cases.db] [-v]

  investigate runs stages #1 to #4, then a planner forms hypotheses and
  assigns checks to workers (agents.workers at once), which measure with
  ASH's tools and record facts and findings; a reporter drafts the reply from
  what was established. MCP tools pass the approval gate: ASH's own tools and
  the ticket tool run, tools that look like writes are denied, the rest are
  asked on the terminal (agents.approval overrides). Nothing is posted.

skills (Percona know-how the agents load on demand; SKILL.md folders):
  ashx skills    [list|show <name>|remove <name>|enable <name>|disable <name>]
  ashx skills    install owner/repo[/path][@ref] [-replace]   (GITHUB_TOKEN for private repos)
  ashx skills    new <name> -summary "when it applies" [-notes "body"]

the web interface (cases, analysis, the rule catalogue, settings):
  ashx serve     [-listen 127.0.0.1:8347] [-db cases.db] [-cases ash-cases.db] [-dir <collection>]

ASH as tools for Claude (Claude Code, Claude Desktop, any MCP host):
  ashx mcp-server [-db cases.db]
  claude mcp add ash -- /path/to/ashx mcp-server -db /path/to/cases.db

  The host's model does stage #5 itself; no API key is needed here. The same
  tools are served over HTTP at /mcp by ashx serve.

all layers:
  ashx validate

Feature selectors accept globs and reducer suffixes:

  -select 'os.cpu.*'
  -select 'mysql.status.Threads_running,mysql.status.Threads_running.max'
  -select 'os.disk.util_pct{nvme0n1}.p95'
`)
}

// loadRegistry reads the rule packs. Precedence: -rules, then a features/
// directory in the working directory, then the packs embedded in the binary.
// The directory wins by default so that editing a rule takes effect without a
// rebuild.
func loadRegistry(o *options) (*feature.Registry, error) {
	reg := feature.NewRegistry()
	var fsys fs.FS
	switch {
	case o.rules != "":
		fsys = os.DirFS(o.rules)
		o.rulesFrom = o.rules
	case hasPacks("features"):
		fsys = os.DirFS("features")
		o.rulesFrom = "./features"
	default:
		fsys = ash.RulesFS()
		o.rulesFrom = "embedded"
	}
	names, err := fs.Glob(fsys, "*.json")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	if len(names) == 0 {
		return nil, fmt.Errorf("no rule packs found (looked in %q)", o.rules)
	}
	for _, n := range names {
		if strings.HasPrefix(filepath.Base(n), "_") {
			continue
		}
		data, err := fs.ReadFile(fsys, n)
		if err != nil {
			return nil, err
		}
		if err := reg.LoadPack(filepath.Base(n), data); err != nil {
			return nil, err
		}
		o.packs = append(o.packs, store.Pack{Kind: "feature", Name: filepath.Base(n), Body: data})
	}
	return reg, nil
}

// loadClassifiers reads the classifier packs, with the same precedence as the
// feature packs: -classifiers, then ./classifiers, then embedded.
func loadClassifiers(o *options) (*classify.Registry, error) {
	reg := classify.NewRegistry()
	var fsys fs.FS
	switch {
	case o.classifiers != "":
		fsys = os.DirFS(o.classifiers)
		o.clsFrom = o.classifiers
	case hasPacks("classifiers"):
		fsys = os.DirFS("classifiers")
		o.clsFrom = "./classifiers"
	default:
		fsys = ash.ClassifiersFS()
		o.clsFrom = "embedded"
	}
	names, err := fs.Glob(fsys, "*.json")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	for _, n := range names {
		if strings.HasPrefix(filepath.Base(n), "_") {
			continue
		}
		data, err := fs.ReadFile(fsys, n)
		if err != nil {
			return nil, err
		}
		if err := reg.LoadPack(filepath.Base(n), data); err != nil {
			return nil, err
		}
		o.packs = append(o.packs, store.Pack{Kind: "classifier", Name: filepath.Base(n), Body: data})
	}
	return reg, nil
}

// pickClassifiers applies -select/-tags/-pack to the classifier registry.
func pickClassifiers(reg *classify.Registry, o *options) []*classify.Classifier {
	sels := splitList(o.sel)
	tags := splitList(o.tags)
	var out []*classify.Classifier
	for _, c := range reg.All() {
		if o.pack != "" {
			if ok, _ := filepath.Match(o.pack, c.Pack); !ok {
				continue
			}
		}
		if len(tags) > 0 {
			hit := false
			for _, t := range tags {
				if c.HasTag(t) {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		if len(sels) > 0 {
			hit := false
			for _, sl := range sels {
				if ok, _ := filepath.Match(sl, c.Name); ok || sl == c.Name {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

// pick applies the -select/-tags/-type/-pack filters to the declared rules.
// A selector with a reducer suffix ("...max") is kept verbatim so extract can
// resolve it dynamically.
func pick(reg *feature.Registry, o *options) (rules []*feature.Rule, extra []string) {
	var sels []string
	for _, s := range strings.Split(o.sel, ",") {
		if s = strings.TrimSpace(s); s != "" {
			sels = append(sels, s)
		}
	}
	tags := splitList(o.tags)
	matchedSel := map[string]bool{}
	for _, r := range reg.Rules() {
		if o.typ != "" && string(r.Type) != o.typ {
			continue
		}
		if o.pack != "" {
			if ok, _ := filepath.Match(o.pack, r.Pack); !ok {
				continue
			}
		}
		if len(tags) > 0 {
			hit := false
			for _, t := range tags {
				if r.HasTag(t) {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		if len(sels) > 0 {
			hit := false
			for _, s := range sels {
				if strings.Contains(s, "{") {
					continue // names an instance: the resolver handles it
				}
				if ok, _ := filepath.Match(s, r.Name); ok || s == r.Name {
					hit = true
					matchedSel[s] = true
				}
			}
			if !hit {
				continue
			}
		} else if r.Bulk && !o.all {
			continue
		}
		rules = append(rules, r)
	}
	for _, s := range sels {
		if !matchedSel[s] {
			extra = append(extra, s)
		}
	}
	return rules, extra
}

// hasPacks reports whether dir holds at least one rule pack.
func hasPacks(dir string) bool {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range ents {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") && !strings.HasPrefix(e.Name(), "_") {
			return true
		}
	}
	return false
}

func splitList(s string) []string {
	var out []string
	for _, t := range strings.Split(s, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func cmdList(o *options) error {
	reg, err := loadRegistry(o)
	if err != nil {
		return err
	}
	rules, _ := pick(reg, o)
	if o.format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rules)
	}
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "FEATURE\tTYPE\tUNIT\tSOURCE\tTAGS")
	for _, r := range rules {
		src := r.Source.Kind
		if r.Source.File != "" {
			src += ":" + r.Source.File
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", r.Name, r.Type, r.Unit, src, strings.Join(r.Tags, ","))
	}
	w.Flush()
	fmt.Fprintf(os.Stderr, "\n%d of %d declared features from %s (packs: %s)\n",
		len(rules), reg.Len(), o.rulesFrom, strings.Join(reg.Packs, ", "))
	return nil
}

func cmdDescribe(o *options, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("describe needs a feature or classifier name")
	}
	reg, err := loadRegistry(o)
	if err != nil {
		return err
	}
	cls, cerr := loadClassifiers(o)
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	for _, name := range args {
		if cerr == nil {
			if c, ok := cls.Get(name); ok {
				if err := enc.Encode(struct {
					*classify.Classifier
					Pack string `json:"pack"`
				}{Classifier: c, Pack: c.Pack}); err != nil {
					return err
				}
				continue
			}
		}
		r, ok := reg.Get(name)
		if !ok {
			// Maybe it is a reducer selector.
			trimmed := name
			for {
				i := strings.LastIndex(trimmed, ".")
				if i < 0 {
					break
				}
				acc := trimmed[i+1:]
				trimmed = trimmed[:i]
				if base, found := reg.Get(trimmed); found && derive.IsAccessor(acc) {
					fmt.Printf("// %s = %s applied to the time-series below\n", name, acc)
					r, ok = base, true
					break
				}
			}
		}
		if !ok {
			return fmt.Errorf("unknown feature %q", name)
		}
		out := struct {
			*feature.Rule
			Pack      string   `json:"pack"`
			Accessors []string `json:"accessors,omitempty"`
		}{Rule: r, Pack: r.Pack}
		if r.Type == feature.TypeSeries {
			out.Accessors = derive.Accessors
		}
		if err := enc.Encode(out); err != nil {
			return err
		}
	}
	return nil
}

func cmdValidate(o *options) error {
	reg, err := loadRegistry(o)
	if err != nil {
		return err
	}
	problems := extract.Validate(reg)
	for _, p := range problems {
		fmt.Println("feature " + p)
	}
	fmt.Printf("%d features in %d packs from %s, %d problem(s)\n",
		reg.Len(), len(reg.Packs), o.rulesFrom, len(problems))

	cls, err := loadClassifiers(o)
	if err != nil {
		return err
	}
	// Expression syntax is checked against a resolver when a collection is
	// available; without one, only the references are linted.
	var res *derive.Resolver
	if c, cerr := openAttachment(o); cerr == nil {
		eng := extract.NewEngine(c, reg)
		res = derive.Install(eng)
		classify.NewEngine(res, cls)
	}
	cproblems := classify.Validate(cls, reg, res)
	for _, p := range cproblems {
		fmt.Println("classifier " + p)
	}
	fmt.Printf("%d classifiers in %d packs from %s, %d problem(s)\n",
		cls.Len(), len(cls.Packs), o.clsFrom, len(cproblems))

	clusters, err := loadClusters(o)
	if err != nil {
		return err
	}
	klproblems := cluster.Validate(clusters, cls)
	for _, p := range klproblems {
		fmt.Println("cluster " + p)
	}
	fmt.Printf("%d clusters in %d packs from %s, %d problem(s)\n",
		clusters.Len(), len(clusters.Packs), o.clusterFrom, len(klproblems))
	// Overlaps are not problems: a general shape and a specific one can both
	// be worth naming. They are what to look at when curating.
	notes := cluster.Overlaps(clusters)
	for _, n := range notes {
		fmt.Println("cluster note: " + n)
	}
	if len(notes) > 0 {
		fmt.Printf("%d cluster note(s): overlapping, nested or step-like clusters, worth a look when curating\n", len(notes))
	}

	actions, err := loadActions(o)
	if err != nil {
		return err
	}
	aproblems := action.Validate(actions, cls, reg, func(name string) bool {
		_, ok := clusters.Get(name)
		return ok
	})
	for _, p := range aproblems {
		fmt.Println("action " + p)
	}
	fmt.Printf("%d obvious actions in %d packs from %s, %d problem(s)\n",
		actions.Len(), len(actions.Packs), o.actionFrom, len(aproblems))

	// Coverage is not a problem count. The feature layer is meant to be wider
	// than the classifier layer, but a classifier no cluster names is dead
	// weight, so that number should be zero and is worth printing either way.
	used := classify.FeaturesUsed(cls, reg)
	inCluster := map[string]bool{}
	for _, c := range clusters.All() {
		for _, group := range [][]cluster.Member{c.Members, c.Excludes} {
			for _, m := range group {
				inCluster[m.Classifier] = true
			}
		}
	}
	// A classifier an obvious action reads is not computed for nothing either.
	for _, a := range actions.All() {
		for _, src := range []string{a.When, a.AppliesWhen} {
			for _, c := range cls.All() {
				if strings.Contains(src, "{@"+c.Name+".") || strings.Contains(src, "{@"+c.Name+"}") {
					inCluster[c.Name] = true
				}
			}
		}
	}
	orphans := 0
	for _, c := range cls.All() {
		if !inCluster[c.Name] {
			orphans++
		}
	}
	fmt.Printf("coverage: %d/%d features read by a classifier, %d/%d classifiers named by a cluster or an action\n",
		len(used), reg.Len(), cls.Len()-orphans, cls.Len())
	if orphans > 0 {
		fmt.Printf("  %d classifier(s) no cluster or action names: computed and stored for nothing\n", orphans)
	}

	if n := len(problems) + len(cproblems) + len(klproblems) + len(aproblems); n > 0 {
		return fmt.Errorf("validation failed")
	}
	return nil
}

func cmdInfo(o *options) error {
	c, err := openAttachment(o)
	if err != nil {
		return err
	}
	sp := c.Span()
	zone := "UTC"
	if !sp.Zoned {
		zone = "the host's clock, zone not stated"
	}
	fmt.Printf("attachment: %s\n", c.Dir)
	fmt.Printf("kind:       %s\n", c.Kind())
	if c.Service != "" {
		fmt.Printf("service:    %s\n", c.Service)
	}
	if sp.From.IsZero() {
		fmt.Printf("span:       undated (the attachment holds no dated line)\n")
	} else {
		fmt.Printf("span:       %s to %s (%s)\n", sp.From.Format("2006-01-02 15:04:05"), sp.To.Format("2006-01-02 15:04:05"), zone)
	}
	if evs := c.LogEvents(); evs != nil {
		fmt.Printf("entries:    %d\n", len(evs))
	}
	fmt.Printf("files:      %d\n", len(c.Files))
	fmt.Printf("iterations: %d %v\n", len(c.Prefixes), c.Prefixes)
	fmt.Printf("interval:   %gs\n", c.Interval())
	if t := c.Trigger(); t != "" {
		fmt.Printf("trigger:    %s\n", t)
	}
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "\nKIND\tCOPIES\tBYTES")
	seen := map[string]int{}
	size := map[string]int64{}
	var kinds []string
	for _, f := range c.Files {
		if _, ok := seen[f.Kind]; !ok {
			kinds = append(kinds, f.Kind)
		}
		seen[f.Kind]++
		size[f.Kind] += f.Size
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		fmt.Fprintf(w, "%s\t%d\t%d\n", k, seen[k], size[k])
	}
	return w.Flush()
}

func cmdExtract(o *options, args []string) error {
	reg, err := loadRegistry(o)
	if err != nil {
		return err
	}
	c, err := openAttachment(o)
	if err != nil {
		return err
	}
	eng := extract.NewEngine(c, reg)
	res := derive.Install(eng)

	rules, extraSel := pick(reg, o)
	if len(args) > 0 {
		o.sel = strings.Join(args, ",")
		more, extra := pick(reg, o)
		rules = append(rules, more...)
		extraSel = append(extraSel, extra...)
	}
	if len(rules) == 0 && len(extraSel) == 0 {
		return fmt.Errorf("nothing selected")
	}

	var vals []*feature.Value
	seen := map[string]bool{}
	add := func(v *feature.Value) {
		if v == nil {
			return
		}
		k := v.Key()
		if seen[k] {
			return
		}
		seen[k] = true
		if v.Missing && !o.missing {
			return
		}
		vals = append(vals, v)
	}
	for _, r := range rules {
		for _, v := range eng.Values(r) {
			// A counter's raw value is "how much since the server
			// started"; a reader wants its rate.
			if r.Counter {
				v = derive.AsRate(v, res.Interval)
			}
			add(v)
		}
		if o.limit > 0 && len(vals) >= o.limit {
			break
		}
	}
	// Selectors that name a reducer or a single instance are resolved directly.
	for _, s := range extraSel {
		got, err := res.Resolve(s)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ashx: %v\n", err)
			continue
		}
		for _, v := range res.Present(s, got) {
			add(v)
		}
	}
	sort.SliceStable(vals, func(i, j int) bool { return vals[i].Key() < vals[j].Key() })

	switch o.format {
	case "json":
		return emitJSON(o, c, res, vals)
	case "csv":
		return emitCSV(o, res, vals)
	default:
		return emitTable(o, res, vals)
	}
}

// statsOf computes the free accessors for one time-series: this is what makes
// "series A" also provide A.avg, A.min_value, A.max_value and friends without
// declaring them.
func statsOf(res *derive.Resolver, v *feature.Value) map[string]float64 {
	out := map[string]float64{}
	for _, acc := range []string{"avg", "min", "max", "last", "p95", "stddev", "slope", "delta", "range", "count"} {
		f, err := derive.Apply(v.Points, acc, res.Interval)
		if err != nil {
			continue
		}
		out[acc] = f
	}
	return out
}

// outValue is the JSON contract for one extracted feature. It is built
// explicitly rather than by embedding feature.Value, because feature.Value has
// its own MarshalJSON and embedding it would promote that method and drop
// everything added here.
type outValue struct {
	Name     string             `json:"name"`
	Type     feature.Type       `json:"type"`
	Instance string             `json:"instance,omitempty"`
	Unit     string             `json:"unit,omitempty"`
	Enum     *feature.EnumDef   `json:"enum,omitempty"`
	Value    any                `json:"value,omitempty"`
	N        int                `json:"n,omitempty"`
	Stats    map[string]float64 `json:"stats,omitempty"`
	Series   []feature.Point    `json:"series,omitempty"`
	Missing  bool               `json:"missing,omitempty"`
	Note     string             `json:"note,omitempty"`
	Source   string             `json:"source,omitempty"`
	// Shown is "rate" for a counter presented as its per-second rate.
	Shown string `json:"shown,omitempty"`
}

func toOut(o *options, res *derive.Resolver, v *feature.Value) outValue {
	ov := outValue{
		Name: v.Name, Type: v.Type, Instance: v.Instance, Unit: v.Unit,
		Enum: v.Enum, Missing: v.Missing, Note: v.Note, Source: v.Source, Shown: v.Shown,
	}
	if v.Missing {
		return ov
	}
	switch v.Type {
	case feature.TypeNumeric:
		ov.Value = jsonFloat(v.Num)
	case feature.TypeBool:
		ov.Value = v.Bool
	case feature.TypeString:
		ov.Value = v.Str
	case feature.TypeEnum:
		if v.Enum != nil && v.Enum.Multi {
			ov.Value = v.Set
		} else {
			ov.Value = v.Str
		}
	case feature.TypeSeries:
		ov.N = len(v.Points)
		if o.stats {
			ov.Stats = statsOf(res, v)
		}
		if o.series {
			ov.Series = v.Points
		}
	}
	return ov
}

// jsonFloat keeps NaN and Inf out of the document; encoding/json rejects them.
func jsonFloat(f float64) any {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	return f
}

func emitJSON(o *options, c *extract.Collection, res *derive.Resolver, vals []*feature.Value) error {
	doc := struct {
		Collection struct {
			Dir        string   `json:"dir"`
			Iterations []string `json:"iterations"`
			IntervalS  float64  `json:"interval_s"`
			Trigger    string   `json:"trigger,omitempty"`
		} `json:"collection"`
		Count    int        `json:"count"`
		Missing  int        `json:"missing"`
		Features []outValue `json:"features"`
	}{}
	doc.Collection.Dir = c.Dir
	doc.Collection.Iterations = c.Prefixes
	doc.Collection.IntervalS = c.Interval()
	doc.Collection.Trigger = c.Trigger()
	doc.Count = len(vals)
	for _, v := range vals {
		if v.Missing {
			doc.Missing++
		}
		doc.Features = append(doc.Features, toOut(o, res, v))
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(doc)
}

func emitCSV(o *options, res *derive.Resolver, vals []*feature.Value) error {
	w := csv.NewWriter(os.Stdout)
	defer w.Flush()
	if o.series {
		if err := w.Write([]string{"feature", "instance", "i", "t", "value"}); err != nil {
			return err
		}
		for _, v := range vals {
			if v.Type != feature.TypeSeries {
				continue
			}
			for _, p := range v.Points {
				ts := ""
				if !p.T.IsZero() {
					ts = p.T.Format("2006-01-02 15:04:05")
				}
				if err := w.Write([]string{v.Name, v.Instance, fmt.Sprint(p.I), ts, fmt.Sprint(p.V)}); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := w.Write([]string{"feature", "instance", "type", "unit", "value", "note"}); err != nil {
		return err
	}
	for _, v := range vals {
		val := v.String()
		if v.Type == feature.TypeSeries && !v.Missing {
			st := statsOf(res, v)
			val = fmt.Sprintf("n=%d avg=%g min=%g max=%g", len(v.Points), st["avg"], st["min"], st["max"])
		}
		if err := w.Write([]string{v.Name, v.Instance, string(v.Type), v.Unit, val, v.Note}); err != nil {
			return err
		}
	}
	return nil
}

func emitTable(o *options, res *derive.Resolver, vals []*feature.Value) error {
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "FEATURE\tTYPE\tVALUE\tUNIT\tNOTE")
	nMissing := 0
	for _, v := range vals {
		if v.Missing {
			nMissing++
		}
		val := v.String()
		if v.Type == feature.TypeSeries && !v.Missing && o.stats {
			st := statsOf(res, v)
			val = fmt.Sprintf("n=%d avg=%s min=%s max=%s p95=%s slope=%s/s",
				len(v.Points), num(st["avg"]), num(st["min"]), num(st["max"]), num(st["p95"]), num(st["slope"]))
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", v.Key(), v.Type, cell(val), v.Unit, cell(v.Note))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "\n%d values (%d extracted, %d missing)\n", len(vals), len(vals)-nMissing, nMissing)
	return nil
}

// cell keeps one long value (a mysqld command line, a 500-member enum) from
// padding every other row in the table output.
func cell(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 70 {
		return s[:67] + "..."
	}
	return s
}

func num(f float64) string {
	v := &feature.Value{Type: feature.TypeNumeric, Num: f}
	return v.String()
}

// ---------------------------------------------------------------------------
// stage #2: classifiers
// ---------------------------------------------------------------------------

func cmdClassifiers(o *options) error {
	reg, err := loadClassifiers(o)
	if err != nil {
		return err
	}
	cls := pickClassifiers(reg, o)
	if o.format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(cls)
	}
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "CLASSIFIER\tTITLE\tGROUPS\tMODIFIERS\tTAGS")
	for _, c := range cls {
		var groups []string
		for _, g := range c.Groups {
			kind := string(g.Type)
			if g.Algo != "" {
				kind = "algo:" + g.Algo
			} else if g.From != "" {
				kind = "match"
			} else if kind == "" {
				kind = "bands"
			}
			groups = append(groups, g.Name+"("+kind+")")
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", c.Name, c.Title,
			strings.Join(groups, " "), strings.Join(c.Modifiers(), "|"), strings.Join(c.Tags, ","))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "\n%d of %d classifiers from %s (packs: %s)\n",
		len(cls), reg.Len(), o.clsFrom, strings.Join(reg.Packs, ", "))
	return nil
}

func cmdClassify(o *options, args []string) error {
	feats, err := loadRegistry(o)
	if err != nil {
		return err
	}
	cls, err := loadClassifiers(o)
	if err != nil {
		return err
	}
	c, err := openAttachment(o)
	if err != nil {
		return err
	}
	eng := extract.NewEngine(c, feats)
	res := derive.Install(eng)
	ce := classify.NewEngine(res, cls)

	if len(args) > 0 {
		if o.sel != "" {
			o.sel += ","
		}
		o.sel += strings.Join(args, ",")
	}
	chosen := pickClassifiers(cls, o)
	if len(chosen) == 0 {
		return fmt.Errorf("nothing selected")
	}
	results := make([]*classify.Result, 0, len(chosen))
	for _, cl := range chosen {
		results = append(results, ce.Evaluate(cl))
	}
	classify.SortResults(results)

	switch o.format {
	case "json":
		return emitClassifyJSON(o, c, ce, results)
	case "csv":
		return emitClassifyCSV(results)
	default:
		return emitClassifyTable(o, ce, results)
	}
}

func emitClassifyJSON(o *options, c *extract.Collection, ce *classify.Engine, results []*classify.Result) error {
	doc := struct {
		Collection struct {
			Dir        string   `json:"dir"`
			Iterations []string `json:"iterations"`
		} `json:"collection"`
		Count       int                `json:"count"`
		Applicable  int                `json:"applicable"`
		Unknown     int                `json:"unknown"`
		Classifiers []*classify.Result `json:"classifiers"`
		Vector      map[string]float64 `json:"vector,omitempty"`
	}{}
	doc.Collection.Dir = c.Dir
	doc.Collection.Iterations = c.Prefixes
	doc.Count = len(results)
	for _, r := range results {
		if r.Applicable && !r.Unknown {
			doc.Applicable++
		}
		if r.Unknown {
			doc.Unknown++
		}
	}
	if !o.evidence {
		for _, r := range results {
			for i := range r.Groups {
				r.Groups[i].Evidence = nil
				r.Groups[i].Statistics = nil
			}
		}
	}
	doc.Classifiers = results
	if o.vector {
		doc.Vector = ce.Vector(results)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(doc)
}

func emitClassifyCSV(results []*classify.Result) error {
	w := csv.NewWriter(os.Stdout)
	defer w.Flush()
	if err := w.Write([]string{"classifier", "group", "modifier", "degree", "value", "unit", "state"}); err != nil {
		return err
	}
	for _, r := range results {
		state := "ok"
		switch {
		case !r.Applicable:
			state = "n/a"
		case r.Unknown:
			state = "unknown"
		}
		if !r.Applicable || r.Unknown {
			if err := w.Write([]string{r.Name, "", "", "", "", r.Unit, state}); err != nil {
				return err
			}
			continue
		}
		for _, g := range r.Groups {
			val := ""
			if g.Value != nil {
				val = num(*g.Value)
			}
			gstate := state
			if g.Unknown {
				gstate = "unknown"
			}
			for _, m := range g.Modifiers {
				if err := w.Write([]string{r.Name, g.Name, m.Name,
					fmt.Sprintf("%.4f", m.Degree), val, g.Unit, gstate}); err != nil {
					return err
				}
			}
			if len(g.Modifiers) == 0 {
				if err := w.Write([]string{r.Name, g.Name, "", "", val, g.Unit, gstate}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func emitClassifyTable(o *options, ce *classify.Engine, results []*classify.Result) error {
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "CLASSIFIER\tVERDICT\tVALUE\tDEGREES\tCONF")
	var na, unknown int
	for _, r := range results {
		switch {
		case !r.Applicable:
			na++
			fmt.Fprintf(w, "%s\t%s\t\t%s\t\n", r.Name, "n/a", cell(r.Reason))
			continue
		case r.Unknown:
			unknown++
			fmt.Fprintf(w, "%s\t%s\t\t%s\t\n", r.Name, "unknown", cell(r.Reason))
			continue
		}
		val := ""
		for _, g := range r.Groups {
			if g.Value != nil {
				val = num(*g.Value)
				break
			}
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%.1f\n", r.Name, r.Label(), val, cell(degrees(r)), r.Confidence)
		if o.evidence {
			for _, g := range r.Groups {
				for _, ev := range g.Evidence {
					fmt.Fprintf(w, "  · %s\t\t\t%s\t\n", g.Name, cell(ev))
				}
				if g.Unknown {
					fmt.Fprintf(w, "  · %s\tunknown\t\t%s\t\n", g.Name, cell(g.Reason))
				}
			}
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if o.vector {
		vec := ce.Vector(results)
		keys := make([]string, 0, len(vec))
		for k := range vec {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fmt.Println()
		for _, k := range keys {
			if vec[k] > 0 {
				fmt.Printf("%-56s %.3f\n", k, vec[k])
			}
		}
	}
	fmt.Fprintf(os.Stderr, "\n%d classifiers (%d decided, %d unknown, %d not applicable)\n",
		len(results), len(results)-unknown-na, unknown, na)
	return nil
}

// degrees renders the non-zero memberships, strongest first.
func degrees(r *classify.Result) string {
	type kv struct {
		n string
		d float64
	}
	var all []kv
	for _, g := range r.Groups {
		for _, m := range g.Modifiers {
			if m.Degree > 0.005 {
				all = append(all, kv{m.Name, m.Degree})
			}
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].d > all[j].d })
	var parts []string
	for _, x := range all {
		parts = append(parts, fmt.Sprintf("%s=%.2f", x.n, x.d))
	}
	return strings.Join(parts, " ")
}

// ---------------------------------------------------------------------------
// storage: keep what each ticket looked like, so stage #3 has a history
// ---------------------------------------------------------------------------

func cmdStore(o *options, args []string) error {
	// Every input may be an archive or a directory, and may hold several
	// captures. With -ticket they all belong to that ticket; without it each
	// takes the ticket its name starts with (CS0036004_node1.tar.gz), else its
	// directory name.
	caps, err := resolveInputs(o, args)
	if err != nil {
		return err
	}

	rules, err := loadStoreRules(o)
	if err != nil {
		return err
	}
	packID := rules.packID

	db, err := store.Open(o.db)
	if err != nil {
		return err
	}
	defer db.Close()

	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "TICKET\tRUN\tFEATURES\tMISSING\tCLASSIFIERS\tDECIDED\tACTIONS\tPOINTS\tSTATUS")
	var failures int
	for _, cp := range caps {
		ticket := captureTicket(o, cp)
		res, err := rules.store(db, o, cp, ticket)
		if err != nil {
			failures++
			fmt.Fprintf(w, "%s\t\t\t\t\t\t\t\t%s\n", ticket, cell("error: "+err.Error()))
			continue
		}
		status := "stored"
		switch {
		case res.Skipped:
			status = "already stored (use -replace)"
		case res.Replaced:
			status = "replaced"
		}
		acts := fmt.Sprint(res.Actions)
		if res.Skipped {
			acts = ""
		}
		fmt.Fprintf(w, "%s\t%d\t%d\t%d\t%d\t%d\t%s\t%d\t%s\n", ticket, res.RunID,
			res.Features, res.Missing, res.Classes, res.Decided, acts, res.Points, status)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "\ndatabase: %s (packs %s)\n", o.db, packID)
	if failures > 0 {
		return fmt.Errorf("%d of %d captures failed", failures, len(caps))
	}
	return nil
}

// defaultTicket derives a ticket from a directory path: its own name, or its
// parent's when the directory is a bare timestamp, which is how pt-stalk
// output is often filed.
func defaultTicket(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	base := filepath.Base(filepath.Clean(abs))
	if tsDirName.MatchString(base) {
		if parent := filepath.Base(filepath.Dir(abs)); parent != "" && parent != "." && parent != string(filepath.Separator) {
			return parent
		}
	}
	return base
}

var tsDirName = regexp.MustCompile(`^\d{4}[-_]?\d{2}[-_]?\d{2}`)

// captureTicket is the ticket a capture is stored under: -ticket, else the
// identifier its input's name carries, else its directory's name.
func captureTicket(o *options, cp archive.Capture) string {
	switch {
	case o.ticket != "":
		return o.ticket
	case cp.Ticket != "":
		return cp.Ticket
	}
	return defaultTicket(cp.Dir)
}

// captureRef is what a run records as its directory: the path a person gave,
// not the unpack cache, plus the path inside an archive that held several
// captures.
func captureRef(cp archive.Capture) string {
	if cp.Source == cp.Dir {
		return cp.Dir
	}
	if i := strings.Index(cp.Name, "/"); i >= 0 {
		return cp.Source + "#" + cp.Name[i+1:]
	}
	return cp.Source
}

// storeRules are the packs a batch of captures is stored with, loaded once:
// every capture in one invocation is analysed with the same rules, which is
// what makes the runs comparable.
type storeRules struct {
	feats    *feature.Registry
	cls      *classify.Registry
	clusters *cluster.Registry
	actions  *action.Registry
	packs    []store.Pack
	packID   string
}

func loadStoreRules(o *options) (*storeRules, error) {
	// A copy, so the pack list is this load's alone: analyse appends to
	// o.packs every time it runs, and the fingerprint must count each pack once.
	lo := *o
	lo.packs = nil
	r := &storeRules{}
	var err error
	if r.feats, err = loadRegistry(&lo); err != nil {
		return nil, err
	}
	if r.cls, err = loadClassifiers(&lo); err != nil {
		return nil, err
	}
	// Clusters are not part of the fingerprint -- they are recomputed from the
	// stored vector whenever a ticket is read -- but the obvious actions are
	// stored as evaluated, so their packs are.
	if r.clusters, err = loadClusters(&lo); err != nil {
		return nil, err
	}
	if r.actions, err = loadActions(&lo); err != nil {
		return nil, err
	}
	r.packs, r.packID = lo.packs, store.PackID(lo.packs)
	return r, nil
}

func (r *storeRules) store(db *store.Store, o *options, cp archive.Capture, ticket string) (*store.Result, error) {
	return storeOne(db, o, r.feats, r.cls, r.clusters, r.actions, r.packID, r.packs, cp, ticket)
}

func storeOne(db *store.Store, o *options, feats *feature.Registry, cls *classify.Registry,
	clusters *cluster.Registry, actions *action.Registry, packID string, packs []store.Pack,
	cp archive.Capture, ticket string) (*store.Result, error) {

	dir := cp.Dir
	collID, err := store.CaptureID(dir, cp.Service)
	if err != nil {
		return nil, err
	}
	if !o.replace {
		if id, ok, err := db.FindExisting(ticket, collID, packID); err != nil {
			return nil, err
		} else if ok {
			return &store.Result{RunID: id, Skipped: true}, nil
		}
	}
	c, err := extract.OpenCapture(dir, cp.Service)
	if err != nil {
		return nil, err
	}
	eng := extract.NewEngine(c, feats)
	res := derive.Install(eng)
	ce := classify.NewEngine(res, cls)

	// The same default as `extract`: everything except the bulk wildcards,
	// which would multiply the row count by five for little analytical gain.
	var values []*feature.Value
	for _, r := range feats.Rules() {
		if r.Bulk && !o.all {
			continue
		}
		for _, v := range eng.Values(r) {
			// Stored for people to read later (ashx show, the ticket page):
			// a counter is kept as its rate, not its count since start.
			if r.Counter {
				v = derive.AsRate(v, res.Interval)
			}
			values = append(values, v)
		}
	}
	results := ce.EvaluateAll()

	info := store.RunInfo{
		Ticket: ticket, Dir: captureRef(cp), CollectionID: collID, PackID: packID,
		Iterations: len(c.Prefixes), IntervalS: c.Interval(),
		Trigger: c.Trigger(), Notes: o.notes,
	}
	if !c.Day.IsZero() {
		info.CollectedAt = c.Day.Format(time.RFC3339)
	}
	info.Hostname = scalarString(res, "collection.hostname")
	info.MySQLVersion = scalarString(res, "mysql.var.version")

	// The actions are evaluated exactly as analyse does, cluster memberships
	// included, so a stored ticket reports what `ashx match` would have.
	byCluster := map[string]float64{}
	conf := map[string]float64{}
	for _, r := range results {
		if r.Applicable && !r.Unknown {
			conf[r.Name] = r.Confidence
		}
	}
	for _, m := range clusters.EvaluateAll(cluster.Vector{Degrees: ce.Vector(results), Confidence: conf}) {
		byCluster[m.Cluster] = m.Degree
	}
	evaluated := action.Evaluate(actions, ce, byCluster)

	saved, err := db.SaveRun(info, res, values, results, evaluated, packs, store.SaveOptions{
		Series:  o.series,
		Replace: o.replace,
	})
	if err != nil || saved.Skipped {
		return saved, err
	}
	// The evidence behind every decided verdict, so the stored ticket can
	// later say why its clusters matched.
	var evs []*classify.Evidence
	for _, r := range results {
		if !r.Applicable || r.Unknown {
			continue
		}
		if def, ok := cls.Get(r.Name); ok {
			evs = append(evs, ce.Explain(def))
		}
	}
	if err := db.SaveEvidence(saved.RunID, evs); err != nil {
		return saved, fmt.Errorf("storing evidence: %w", err)
	}
	sp := c.Span()
	if err := db.SaveAttachment(saved.RunID, store.Attachment{Kind: c.Kind(), Name: cp.Name,
		From: sp.From, To: sp.To, Zoned: sp.Zoned}); err != nil {
		return saved, fmt.Errorf("storing the attachment: %w", err)
	}
	return saved, nil
}

// scalarString reads one string feature for the run's metadata, tolerating
// its absence: a collection with no hostname file is still worth storing.
func scalarString(res *derive.Resolver, sel string) string {
	vals, err := res.Resolve(sel)
	if err != nil || len(vals) == 0 || vals[0].Missing {
		return ""
	}
	return vals[0].Str
}

func cmdRuns(o *options) error {
	db, err := store.Open(o.db)
	if err != nil {
		return err
	}
	defer db.Close()
	runs, err := db.Runs(o.ticket)
	if err != nil {
		return err
	}
	if o.format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(runs)
	}
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "RUN\tTICKET\tHOST\tCOLLECTED\tVERSION\tFEATURES\tMISSING\tDECIDED\tIMPORTED\tPACKS")
	for _, r := range runs {
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%d\t%d\t%d/%d\t%s\t%s\n", r.ID, r.Ticket, r.Hostname,
			short(r.CollectedAt), cell(r.MySQLVersion), r.Features, r.Missing, r.Decided,
			r.Classifiers, short(r.ImportedAt), shortID(r.PackID))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "\n%d run(s) in %s\n", len(runs), o.db)
	return nil
}

func short(ts string) string {
	if len(ts) >= 19 {
		return strings.Replace(ts[:19], "T", " ", 1)
	}
	return ts
}

func shortID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func cmdVector(o *options) error {
	db, err := store.Open(o.db)
	if err != nil {
		return err
	}
	defer db.Close()
	runID := o.run
	if runID == 0 {
		runs, err := db.Runs(o.ticket)
		if err != nil {
			return err
		}
		if len(runs) == 0 {
			if o.ticket != "" {
				return fmt.Errorf("no stored runs for ticket %q in %s", o.ticket, o.db)
			}
			return fmt.Errorf("no stored runs in %s", o.db)
		}
		runID = runs[0].ID // Runs() is newest first
	}
	vec, err := db.Vector(runID)
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(vec))
	for k := range vec {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if o.format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(struct {
			Run    int64              `json:"run"`
			Vector map[string]float64 `json:"vector"`
		}{runID, vec})
	}
	for _, k := range keys {
		fmt.Printf("%-60s %.3f\n", k, vec[k])
	}
	fmt.Fprintf(os.Stderr, "\n%d non-zero modifiers in run %d\n", len(vec), runID)
	return nil
}

func cmdSQL(o *options, args []string) error {
	if len(args) == 0 {
		fmt.Print(`ashx sql runs a statement against the ASH database.

Useful starting points -- the views do the joining for you:

  -- what is stored
  SELECT id, ticket, hostname, collected_at, n_decided FROM run ORDER BY id;

  -- which tickets showed IO saturation, and how strongly
  SELECT ticket, degree FROM vector
   WHERE key = 'saturation.storage.severe' AND degree > 0.4
   ORDER BY degree DESC;

  -- the readable verdicts for one ticket
  SELECT name, label, confidence FROM verdict WHERE ticket = 'notek';

  -- every ticket's value for one feature
  SELECT r.ticket, s.value FROM feature_stat s JOIN run r ON r.id = s.run_id
   WHERE s.name = 'mysql.status.Threads_running' AND s.stat = 'max';

  -- co-occurrence: which modifiers appear alongside a given one (stage #3)
  SELECT b.key, COUNT(*) AS n, AVG(b.degree) AS avg_degree
    FROM vector a JOIN vector b ON a.run_id = b.run_id
   WHERE a.key = 'saturation.locking.severe' AND a.degree > 0.5
     AND b.degree > 0.5 AND b.key <> a.key
   GROUP BY b.key ORDER BY n DESC, avg_degree DESC LIMIT 20;

  -- runs made with packs that are no longer the current ones
  SELECT ticket, pack_id, imported_at FROM run
   WHERE pack_id <> (SELECT pack_id FROM run ORDER BY id DESC LIMIT 1);
`)
		return nil
	}
	db, err := store.Open(o.db)
	if err != nil {
		return err
	}
	defer db.Close()
	q := strings.Join(args, " ")
	cols, rows, err := db.Query(q)
	if err != nil {
		// Statements that return no rows still have to run.
		n, eerr := db.Exec(q)
		if eerr != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "%d row(s) affected\n", n)
		return nil
	}
	if o.format == "csv" {
		cw := csv.NewWriter(os.Stdout)
		defer cw.Flush()
		if err := cw.Write(cols); err != nil {
			return err
		}
		for _, r := range rows {
			if err := cw.Write(r); err != nil {
				return err
			}
		}
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, strings.Join(upper(cols), "\t"))
	for _, r := range rows {
		cells := make([]string, len(r))
		for i, c := range r {
			cells[i] = cell(c)
		}
		fmt.Fprintln(w, strings.Join(cells, "\t"))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "\n%d row(s)\n", len(rows))
	return nil
}

func upper(cols []string) []string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = strings.ToUpper(c)
	}
	return out
}

// ---------------------------------------------------------------------------
// stage #3: clusters, and matching a new problem against them
// ---------------------------------------------------------------------------

// loadClusters reads the cluster packs, with the same precedence as the other
// two layers: -clusters, then ./clusters, then embedded.
func loadClusters(o *options) (*cluster.Registry, error) {
	reg := cluster.NewRegistry()
	var fsys fs.FS
	switch {
	case o.clusters != "":
		fsys = os.DirFS(o.clusters)
		o.clusterFrom = o.clusters
	case hasPacks("clusters"):
		fsys = os.DirFS("clusters")
		o.clusterFrom = "./clusters"
	default:
		fsys = ash.ClustersFS()
		o.clusterFrom = "embedded"
	}
	names, err := fs.Glob(fsys, "*.json")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	for _, n := range names {
		if strings.HasPrefix(filepath.Base(n), "_") {
			continue
		}
		data, err := fs.ReadFile(fsys, n)
		if err != nil {
			return nil, err
		}
		if err := reg.LoadPack(filepath.Base(n), data); err != nil {
			return nil, err
		}
	}
	gate, err := cluster.ParseGate(o.gate)
	if err != nil {
		return nil, err
	}
	reg.SetGate(gate)
	return reg, nil
}

func cmdClusters(o *options) error {
	reg, err := loadClusters(o)
	if err != nil {
		return err
	}
	sels, tags := splitList(o.sel), splitList(o.tags)
	var chosen []*cluster.Cluster
	for _, c := range reg.All() {
		if o.pack != "" {
			if ok, _ := filepath.Match(o.pack, c.Pack); !ok {
				continue
			}
		}
		if len(tags) > 0 {
			hit := false
			for _, t := range tags {
				if c.HasTag(t) {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		if len(sels) > 0 {
			hit := false
			for _, sl := range sels {
				if ok, _ := filepath.Match(sl, c.Name); ok || sl == c.Name {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		chosen = append(chosen, c)
	}
	if o.format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(chosen)
	}
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "CLUSTER\tKIND\tTITLE\tAGG\tMEMBERS\tTAGS")
	for _, c := range chosen {
		var members []string
		for i := range c.Members {
			m := &c.Members[i]
			s := m.Classifier + "." + m.Modifier
			if m.Required {
				s += "!"
			}
			members = append(members, s)
		}
		agg := string(c.Aggregate)
		if agg == "" {
			agg = "weighted_min"
		}
		kind := c.Kind
		if kind == "" {
			kind = "symptom"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", c.Name, kind, c.Title, agg,
			cell(strings.Join(members, " ")), strings.Join(c.Tags, ","))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "\n%d of %d clusters from %s ('!' marks a required member)\n",
		len(chosen), reg.Len(), o.clusterFrom)
	return nil
}

// cmdMatch is the stage #3 view: where a new collection sits in cluster
// space, with a short list of precedents. The ticket ranking is stage #4's,
// used here at its defaults so there is only one implementation of it.
func cmdMatch(o *options, args []string) error {
	p, err := analyseInputs(o, args)
	if err != nil {
		return err
	}
	corpus, err := corpusFor(o)
	if err != nil {
		return err
	}
	sel := selection.Select(p.clusters, p.selectionInput(), corpus, o.selectionOptions())
	dir := p.describe()
	sum := p.summary(sel.Options.ClusterCutoff)

	if o.format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(struct {
			Dir      string               `json:"dir"`
			Summary  *summary.Summary     `json:"summary"`
			Clusters []cluster.Membership `json:"clusters"`
			Actions  []*action.Result     `json:"obvious_actions"`
			*selection.Selection
		}{dir, sum, p.memberships, action.Fired(p.actions), sel})
	}
	fmt.Printf("in short (from the data alone):\n\n%s\n", indent(sum.Text(), "  "))
	return printMatch(o, dir, p.memberships, action.Fired(p.actions), sel)
}

// indent prefixes every line of s.
func indent(s, prefix string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n") + "\n"
}

// printContext prints the standing facts that held, after the symptoms. They
// are worth saying -- an unsupported version or a wide-open account belongs in
// any reply -- but they are not what went wrong today.
func printContext(context []cluster.Membership, s *selection.Selection) error {
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	n := 0
	for _, c := range context {
		if c.Degree < s.Options.ClusterCutoff {
			continue
		}
		if n == 0 {
			fmt.Print("\nstanding facts about this instance (not symptoms):\n\n")
			fmt.Fprintln(w, "CLUSTER\tMEMBERSHIP\tCONFIDENCE\tSUPPORT\tTITLE")
		}
		mark := "  "
		if _, in := s.Profile[c.Cluster]; in {
			mark = "->"
		}
		fmt.Fprintf(w, "%s %s\t%.0f%%\t%.0f%%\t%.0f%%\t%s\n", mark, c.Cluster,
			c.Degree*100, c.Confidence*100, c.Support*100, cell(c.Title))
		n++
	}
	return w.Flush()
}

func printMatch(o *options, dir string, all []cluster.Membership, fired []*action.Result, s *selection.Selection) error {
	fmt.Printf("new problem: %s\n", dir)
	fmt.Printf("corpus:      %d run(s), %d ticket(s), %d with a recorded resolution\n",
		s.Corpus.Runs, s.Corpus.Tickets, s.Corpus.Annotated)
	fmt.Printf("cut-off:     %.0f%% membership\n\n", s.Options.ClusterCutoff*100)

	// Symptoms and standing facts are ranked on the same 0..1 scale but they
	// do not mean the same thing, and a fact always scores 100% because a fact
	// is not a matter of degree. Printed in one table the facts sit on top and
	// bury the symptoms, so they get a table of their own.
	var symptoms, context []cluster.Membership
	for _, c := range all {
		if c.Context {
			context = append(context, c)
		} else {
			symptoms = append(symptoms, c)
		}
	}

	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "CLUSTER\tMEMBERSHIP\tCONFIDENCE\tSUPPORT\tTITLE")
	shown := 0
	for _, c := range symptoms {
		// Everything matched, plus a few near misses, so the cut-off can be
		// judged rather than trusted.
		if c.Degree <= 0 || (c.Degree < s.Options.ClusterCutoff && shown >= len(s.Profile)+3) {
			continue
		}
		mark := "  "
		if _, in := s.Profile[c.Cluster]; in {
			mark = "->"
		}
		fmt.Fprintf(w, "%s %s\t%.0f%%\t%.0f%%\t%.0f%%\t%s\n", mark, c.Cluster,
			c.Degree*100, c.Confidence*100, c.Support*100, cell(c.Title))
		shown++
	}
	if shown == 0 {
		fmt.Fprintln(w, "  (no cluster scored above zero)\t\t\t\t")
	}
	if err := w.Flush(); err != nil {
		return err
	}

	if err := printContext(context, s); err != nil {
		return err
	}
	printActions(fired)

	if len(s.Selected) == 0 {
		fmt.Printf("\nNo precedents proposed.\n")
		for _, r := range s.Reasons {
			fmt.Printf("  - %s\n", wrapIndent(r, 72, "    "))
		}
		fmt.Println("\nThis is a real answer, not a failure: acting on a weak match would be worse\n" +
			"than asking for a better collection. Run `ashx select` for the full decision.")
		return nil
	}

	fmt.Printf("\nprecedents (%d):\n\n", len(s.Selected))
	for i, t := range s.Selected {
		if t.Captures > 1 {
			fmt.Printf("%2d. %s (%d captures)  relevance %.0f%%  (similarity %.0f%%, coverage %.0f%%)\n",
				i+1, t.Ticket, t.Captures, t.Relevance*100, t.Similarity*100, t.Coverage*100)
		} else {
			fmt.Printf("%2d. %s  relevance %.0f%%  (similarity %.0f%%, coverage %.0f%%)\n",
				i+1, t.Ticket, t.Relevance*100, t.Similarity*100, t.Coverage*100)
		}
		if t.Hostname != "" {
			fmt.Printf("    host: %s\n", t.Hostname)
		}
		for _, sc := range t.Shared {
			fmt.Printf("    shares %s: %s\n", sc.Cluster, sharedLine(sc))
		}
		if len(t.Agreements) > 0 {
			fmt.Printf("    agrees on: %s\n", strings.Join(t.Agreements, ", "))
		}
		if len(t.Differences) > 0 {
			fmt.Printf("    differs on: %s\n", strings.Join(t.Differences, ", "))
		}
		if t.Summary != "" {
			fmt.Printf("    summary: %s\n", t.Summary)
		}
		if t.Resolution != "" {
			fmt.Printf("    resolution: %s\n", wrapIndent(t.Resolution, 72, "                "))
		} else {
			fmt.Printf("    resolution: (none recorded -- ashx annotate -ticket %s -resolution \"...\")\n", t.Ticket)
		}
		fmt.Println()
	}
	return nil
}

func wrap(s string, width int) string { return wrapIndent(s, width, "") }

func wrapIndent(s string, width int, indent string) string {
	words := strings.Fields(s)
	if len(words) == 0 {
		return ""
	}
	var lines []string
	line := words[0]
	for _, wd := range words[1:] {
		if len(line)+1+len(wd) > width {
			lines = append(lines, line)
			line = wd
			continue
		}
		line += " " + wd
	}
	lines = append(lines, line)
	return strings.Join(lines, "\n"+indent)
}

// cmdRules lists the association rules the stored history supports: the
// rules stage #4 checks a new problem against for what is expected but
// missing.
func cmdRules(o *options) error {
	corpus, err := corpusFor(o)
	if err != nil {
		return err
	}
	rules, err := expect.Mine(corpus, expect.Options{})
	if err != nil {
		return err
	}
	if o.limit > 0 && len(rules) > o.limit {
		rules = rules[:o.limit]
	}
	if o.format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rules)
	}
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "IF\tTHEN\tCONFIDENCE\tSUPPORT\tLIFT")
	for _, r := range rules {
		fmt.Fprintf(w, "%s\t%s\t%.0f%%\t%d\t%.1f\n", strings.Join(r.If, " & "), r.Then, r.Confidence*100, r.Support, r.Lift)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "\n%d rule(s) over %d stored run(s)\n", len(rules), len(corpus))
	return nil
}

// cmdCluster proposes clusters from the stored history.
func cmdCluster(o *options) error {
	clusters, err := loadClusters(o)
	if err != nil {
		return err
	}
	db, err := store.Open(o.db)
	if err != nil {
		return err
	}
	defer db.Close()
	corpus, err := db.Vectors(o.latest)
	if err != nil {
		return err
	}

	// First: how the curated clusters already cover the stored history. A
	// cluster nobody's tickets belong to cannot help match a new one.
	assigns := cluster.Assign(clusters, corpus, o.cutoff)
	counts := map[string]int{}
	for _, a := range assigns {
		for _, m := range a.Clusters {
			counts[m.Cluster]++
		}
	}
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "CLUSTER\tTICKETS\tTITLE")
	names := make([]string, 0, len(counts))
	for k := range counts {
		names = append(names, k)
	}
	sort.Slice(names, func(i, j int) bool {
		if counts[names[i]] != counts[names[j]] {
			return counts[names[i]] > counts[names[j]]
		}
		return names[i] < names[j]
	})
	for _, n := range names {
		title := ""
		if c, ok := clusters.Get(n); ok {
			title = c.Title
		}
		fmt.Fprintf(w, "%s\t%d\t%s\n", n, counts[n], cell(title))
	}
	if len(names) == 0 {
		fmt.Fprintln(w, "(no stored run matched a curated cluster above the cut-off)\t\t")
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "\n%d curated cluster(s) matched across %d stored run(s) at a %.0f%% cut-off\n",
		len(names), len(corpus), o.cutoff*100)

	// Then: what the data itself groups into.
	method, err := cluster.ParseMethod(o.method)
	if err != nil {
		return err
	}
	pack, derr := cluster.Discover(corpus, cluster.DiscoverOptions{
		Method: method, K: o.k, MinRuns: o.minRuns, MinSupport: o.minSupport,
		MinMembers: o.minMembers, Present: o.present, Tolerance: o.tolerance, Cutoff: o.cutoff,
	})
	if derr != nil {
		fmt.Fprintf(os.Stderr, "\ndiscovery: %v\n", derr)
		return nil
	}
	fmt.Printf("\ndiscovered %d candidate cluster(s) by %s:\n\n", len(pack.Clusters), method)
	for _, c := range pack.Clusters {
		fmt.Printf("%s -- %s\n", c.Name, c.Title)
		if c.Discovered != nil {
			fmt.Printf("  medoid: %s   tickets: %s\n", c.Discovered.Medoid,
				strings.Join(c.Discovered.Tickets, ", "))
			if c.Discovered.Note != "" {
				fmt.Printf("  %s\n", c.Discovered.Note)
			}
		}
		for i := range c.Members {
			m := &c.Members[i]
			req := ""
			if m.Required {
				req = " (required)"
			}
			fmt.Printf("  - %s.%s  weight %.2f%s  %s\n", m.Classifier, m.Modifier, m.Weight, req, m.Doc)
		}
		fmt.Println()
	}
	if o.saveTo != "" {
		body, merr := json.MarshalIndent(pack, "", "  ")
		if merr != nil {
			return merr
		}
		if werr := os.WriteFile(o.saveTo, append(body, '\n'), 0o644); werr != nil {
			return werr
		}
		fmt.Printf("written to %s -- read it, keep what is a real logical entity, delete the rest\n", o.saveTo)
	} else {
		fmt.Println("pass -save clusters/discovered.json to keep these as a pack")
	}
	return nil
}

func cmdAnnotate(o *options) error {
	if o.ticket == "" {
		return fmt.Errorf("annotate needs -ticket")
	}
	db, err := store.Open(o.db)
	if err != nil {
		return err
	}
	defer db.Close()
	if o.summary == "" && o.resolution == "" {
		n, err := db.Note(o.ticket)
		if err != nil {
			return err
		}
		fmt.Printf("ticket:     %s\nsummary:    %s\nresolution: %s\nupdated:    %s\n",
			n.Ticket, n.Summary, n.Resolution, n.UpdatedAt)
		return nil
	}
	if err := db.Annotate(store.TicketNote{
		Ticket: o.ticket, Summary: o.summary, Resolution: o.resolution,
	}); err != nil {
		return err
	}
	n, err := db.Note(o.ticket)
	if err != nil {
		return err
	}
	fmt.Printf("%s: summary %q, resolution %q\n", n.Ticket, n.Summary, n.Resolution)
	return nil
}

// ---------------------------------------------------------------------------
// stage #4: the tickets needed to form a reply
// ---------------------------------------------------------------------------

// problem is a new collection analysed in memory. It is never stored: a
// question, not a record.
type problem struct {
	dir string
	// notes say what was set aside while resolving the inputs: archives
	// that could not be read, attachments that were there twice.
	notes       []string
	memberships []cluster.Membership
	degrees     map[string]float64
	conf        map[string]float64 // per classifier
	caveats     []string
	clusters    *cluster.Registry
	// res is kept so stage #5 can read inventory features -- host, version,
	// buffer pool -- straight off the collection without re-extracting it.
	res *derive.Resolver
	// coll and results are kept for the web interface, which shows the
	// stage #1 and #2 detail behind the cluster memberships.
	coll    *extract.Collection
	results []*classify.Result
	// ce is kept so that a verdict can be explained after the fact: the
	// evidence behind a classifier is built on demand, from the same engine.
	ce *classify.Engine
	// actions are the obvious actions evaluated against the collection, fired
	// or not; action.Fired keeps the ones to report.
	actions []*action.Result

	// captures are the problem's captures, analysed one by one; the fields
	// above are their combination (see combine). label names the problem,
	// ticket is the ticket its inputs' names carry, and clusterFrom says which
	// capture each cluster membership came from when there are several.
	captures    []captureResult
	label       string
	ticket      string
	clusterFrom map[string]string
	// combined is how the captures were read together: which capture each
	// cluster is based on, and which capture supplied each classifier it
	// borrowed (see cluster.Combine). Nil for a single capture.
	combined *cluster.Combined
}

// analyse runs stages #1 to #3 over a directory.
// service picks the MySQL service of a pmm-dump; it is ignored for pt-stalk.
func analyse(o *options, dir, service string) (*problem, error) {
	feats, err := loadRegistry(o)
	if err != nil {
		return nil, err
	}
	cls, err := loadClassifiers(o)
	if err != nil {
		return nil, err
	}
	clusters, err := loadClusters(o)
	if err != nil {
		return nil, err
	}
	actions, err := loadActions(o)
	if err != nil {
		return nil, err
	}
	c, err := extract.OpenCapture(dir, service)
	if err != nil {
		return nil, err
	}
	eng := extract.NewEngine(c, feats)
	res := derive.Install(eng)
	ce := classify.NewEngine(res, cls)

	p := &problem{dir: dir, degrees: map[string]float64{}, clusters: clusters, res: res, coll: c, ce: ce}
	conf := map[string]float64{}
	p.results = ce.EvaluateAll()
	for _, r := range p.results {
		if !r.Applicable || r.Unknown {
			continue
		}
		conf[r.Name] = r.Confidence
		for _, g := range r.Groups {
			if g.Unknown {
				continue
			}
			for _, m := range g.Modifiers {
				p.degrees[r.Name+"."+m.Name] = m.Degree
			}
		}
		// What the collection itself cannot support has to travel with any
		// answer drawn from it.
		if r.Name == "incident.collection_quality" {
			for _, g := range r.Groups {
				for _, m := range g.Modifiers {
					if m.Degree < 0.5 || m.Name == "good" {
						continue
					}
					p.caveats = append(p.caveats, qualityCaveat(m.Name))
				}
			}
		}
	}
	p.conf = conf
	p.memberships = clusters.EvaluateAll(cluster.Vector{Degrees: p.degrees, Confidence: conf})
	byCluster := map[string]float64{}
	for _, m := range p.memberships {
		byCluster[m.Cluster] = m.Degree
	}
	p.actions = action.Evaluate(actions, ce, byCluster)
	return p, nil
}

// qualityCaveat words a collection-quality flag as something actionable.
// How pt-stalk was started is not among them: --no-stalk is the normal way to
// capture a problem someone is already watching.
func qualityCaveat(modifier string) string {
	switch modifier {
	case "server_just_restarted":
		return "the server had been up only minutes: every rate is unrepresentative and the " +
			"buffer pool is cold"
	case "short_window":
		return "the capture window was short, so a slow-moving problem may not appear in it"
	case "single_iteration":
		return "only one pt-stalk iteration: there is nothing to compare across time"
	case "collector_errors":
		return "pt-stalk logged collector errors: some captures in this directory are incomplete"
	case "instrumentation_missing":
		return "performance_schema or the slow log was off, so most of the MySQL-side detail " +
			"was never collected"
	case "host_view_incomplete":
		return "the host side of the collection is partly blind -- the database's storage is not " +
			"on a block device the host can measure, or sysstat and the kernel log are both " +
			"missing -- so an idle-looking host is not evidence that storage or the kernel is fine"
	default:
		return "collection quality: " + strings.ReplaceAll(modifier, "_", " ")
	}
}

// corpusFor loads the stored history, read-only. A missing database is not an
// error: cluster membership is still worth reporting without one.
func corpusFor(o *options) ([]*store.RunVector, error) {
	if _, err := os.Stat(o.db); err != nil {
		return nil, nil
	}
	db, err := store.Open(o.db)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return db.Vectors(o.latest)
}

func (o *options) selectionOptions() selection.Options {
	return selection.Options{
		ClusterCutoff:        o.cutoff,
		MinClusterConfidence: o.minConf,
		TicketCutoff:         o.ticketCutoff,
		MaxTickets:           o.top,
		MinTickets:           o.minTickets,
		RequireCoverage:      o.coverage,
		TNorm:                o.tnorm,
		TConorm:              o.tconorm,
	}
}

func cmdSelect(o *options, args []string) error {
	p, err := analyseInputs(o, args)
	if err != nil {
		return err
	}
	corpus, err := corpusFor(o)
	if err != nil {
		return err
	}
	sel := selection.Select(p.clusters, p.selectionInput(), corpus, o.selectionOptions())
	dir := p.describe()

	if o.format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(struct {
			Dir     string           `json:"dir"`
			DB      string           `json:"db"`
			Actions []*action.Result `json:"obvious_actions"`
			*selection.Selection
		}{dir, o.db, action.Fired(p.actions), sel})
	}
	if err := printSelection(o, dir, sel); err != nil {
		return err
	}
	// Stage #4's decision does not bear on these, so they follow it whatever
	// it was.
	printActions(action.Fired(p.actions))
	return nil
}

func printSelection(o *options, dir string, s *selection.Selection) error {
	fmt.Printf("new problem: %s\n", dir)
	fmt.Printf("corpus:      %d run(s), %d ticket(s), %d with a recorded resolution\n",
		s.Corpus.Runs, s.Corpus.Tickets, s.Corpus.Annotated)
	fmt.Printf("operators:   %s / %s   cut-offs: cluster %.0f%%, ticket %.0f%%, coverage %.0f%%\n\n",
		s.Options.TNorm, s.Options.TConorm, s.Options.ClusterCutoff*100,
		s.Options.TicketCutoff*100, s.Options.RequireCoverage*100)

	fmt.Printf("cluster profile (%s):\n  %s\n", s.Shape, wrapIndent(s.Profile.String(), 74, "  "))
	if len(s.Profile) < len(s.Full) {
		var below []string
		for _, k := range s.Full.Sorted() {
			if _, in := s.Profile[k]; !in {
				below = append(below, fmt.Sprintf("%.0f%% of %s", s.Full[k]*100, k))
			}
		}
		fmt.Printf("  below the cut-off: %s\n", wrapIndent(strings.Join(below, ", "), 70, "                     "))
	}

	if len(s.Coverage.ByCluster) > 0 {
		fmt.Printf("\ncoverage of the new problem by the selected tickets: %.0f%%\n", s.Coverage.Overall*100)
		w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
		fmt.Fprintln(w, "  CLUSTER\tNEW\tSELECTED\tACCOUNTED\tBY")
		for _, cc := range s.Coverage.ByCluster {
			by := strings.Join(cc.Tickets, ", ")
			if by == "" {
				by = "-"
			}
			fmt.Fprintf(w, "  %s\t%.0f%%\t%.0f%%\t%.0f%%\t%s\n",
				cc.Cluster, cc.New*100, cc.Union*100, cc.Covered*100, cell(by))
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}

	fmt.Printf("\nDECISION: %s\n", strings.ToUpper(strings.ReplaceAll(string(s.Decision), "_", " ")))
	if s.Decision == selection.Declined {
		fmt.Println("  I'm sorry Dave, I'm afraid I can't do that.")
	}
	for _, r := range s.Reasons {
		fmt.Printf("  - %s\n", wrapIndent(r, 72, "    "))
	}
	for _, c := range s.Caveats {
		fmt.Printf("  ! %s\n", wrapIndent(c, 72, "    "))
	}
	if len(s.Unexpected) > 0 {
		fmt.Printf("\nexpected but missing (rules the stored history supports, broken here):\n")
		for _, v := range s.Unexpected {
			fmt.Printf("  ? %s\n", wrapIndent(v.String(), 72, "    "))
		}
	}
	if s.Decision == selection.Declined {
		fmt.Println("\nThe analysis above is complete and worth attaching: what is missing is a\n" +
			"basis for a reply, not the data. This one needs Organic Intelligence.")
	}

	if len(s.Selected) > 0 {
		fmt.Printf("\nThe Selected Tickets (%d):\n", len(s.Selected))
		fmt.Print("  relevance = overlap of the two cluster profiles, both directions, weighted by\n" +
			"  how distinctive each shared cluster is. The two figures under it are the\n" +
			"  directional views: how much of the problem the ticket covers, and how much of\n" +
			"  the ticket is about this problem.\n\n")
		for i, c := range s.Selected {
			if c.Captures > 1 {
				fmt.Printf("%2d. %s (%d captures)  relevance %.0f%%\n", i+1, c.Ticket, c.Captures, c.Relevance*100)
			} else {
				fmt.Printf("%2d. %s  relevance %.0f%%\n", i+1, c.Ticket, c.Relevance*100)
			}
			fmt.Printf("    accounts for %.0f%% of the new problem; %.0f%% of this ticket is relevant here\n",
				c.Inclusion*100, c.Reverse*100)
			if c.Hostname != "" {
				fmt.Printf("    host: %s\n", c.Hostname)
			}
			for _, sc := range c.Shared {
				fmt.Printf("    shares %s: %s (joint %.0f%%, distinctiveness %.2f)\n",
					sc.Cluster, sharedLine(sc), sc.Joint*100, sc.Distinctiveness)
			}
			if len(c.Agreements) > 0 {
				fmt.Printf("    agrees on: %s\n", wrapIndent(strings.Join(c.Agreements, ", "), 68, "               "))
			}
			if len(c.Differences) > 0 {
				fmt.Printf("    differs on: %s\n", wrapIndent(strings.Join(c.Differences, ", "), 68, "                "))
			}
			if c.Summary != "" {
				fmt.Printf("    summary: %s\n", wrapIndent(c.Summary, 68, "             "))
			}
			if c.Resolution != "" {
				fmt.Printf("    resolution: %s\n", wrapIndent(c.Resolution, 66, "                "))
			} else {
				fmt.Printf("    resolution: (none recorded -- ashx annotate -ticket %s -resolution \"...\")\n", c.Ticket)
			}
			fmt.Println()
		}
	}

	if o.showRejected && len(s.Rejected) > 0 {
		fmt.Printf("considered and not selected (%d):\n", len(s.Rejected))
		w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
		fmt.Fprintln(w, "  TICKET\tRELEVANCE\tWHY NOT")
		for _, c := range s.Rejected {
			fmt.Fprintf(w, "  %s\t%.0f%%\t%s\n", c.Ticket, c.Relevance*100, cell(c.Rejected))
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// show: everything recorded about one ticket
// ---------------------------------------------------------------------------

// showDoc is the whole record of one stored run: what was measured, what it
// was classified as, and where it sits in cluster space.
type showDoc struct {
	Ticket      string                    `json:"ticket"`
	Run         *store.Run                `json:"run"`
	Note        store.TicketNote          `json:"note"`
	PackStale   bool                      `json:"packs_stale"`
	CurrentPack string                    `json:"current_pack_id,omitempty"`
	Clusters    []cluster.Membership      `json:"clusters,omitempty"`
	ClusterNote string                    `json:"cluster_note,omitempty"`
	Classifiers []*store.StoredClassifier `json:"classifiers,omitempty"`
	Features    []*store.StoredFeature    `json:"features,omitempty"`
	// Actions are the obvious actions that fired, as stored with the run.
	Actions         []*action.Result `json:"obvious_actions,omitempty"`
	ActionsRecorded bool             `json:"actions_recorded"`
	Counts          struct {
		Classifiers   int `json:"classifiers"`
		Decided       int `json:"decided"`
		NotApplicable int `json:"not_applicable"`
		Unknown       int `json:"unknown"`
		Features      int `json:"features_stored"`
		FeaturesShown int `json:"features_shown"`
		Missing       int `json:"features_missing"`
	} `json:"counts"`
}

func cmdShow(o *options, args []string) error {
	if len(args) > 0 && o.ticket == "" {
		o.ticket = args[0]
	}
	if o.ticket == "" && o.run == 0 {
		return fmt.Errorf("show needs -ticket ID (or -run N)")
	}
	db, err := store.Open(o.db)
	if err != nil {
		return err
	}
	defer db.Close()

	run, err := db.FindRun(o.ticket, o.run)
	if err != nil {
		return err
	}
	doc := &showDoc{Ticket: run.Ticket, Run: run}
	if doc.Note, err = db.Note(run.Ticket); err != nil {
		return err
	}
	if current, cerr := db.CurrentPackID(); cerr == nil && current != "" {
		doc.CurrentPack = current
		doc.PackStale = current != run.PackID
	}
	acts, recorded, err := db.Actions(run.ID)
	if err != nil {
		return err
	}
	doc.Actions, doc.ActionsRecorded = action.Fired(acts), recorded

	// Classifiers come back as they were recorded. Clusters are a rule layer
	// rather than data, so they are recomputed from the stored vector with
	// whatever cluster packs are loaded now -- which is worth saying, because
	// it means this section can change without the run changing.
	doc.Classifiers, err = db.Classifiers(run.ID)
	if err != nil {
		return err
	}
	for _, c := range doc.Classifiers {
		doc.Counts.Classifiers++
		switch {
		case !c.Applicable:
			doc.Counts.NotApplicable++
		case c.Unknown:
			doc.Counts.Unknown++
		default:
			doc.Counts.Decided++
		}
	}

	clusters, err := loadClusters(o)
	if err != nil {
		return err
	}
	vec, err := db.RunVectorFor(run.ID)
	if err != nil {
		return err
	}
	for _, m := range clusters.EvaluateAll(cluster.Vector{Degrees: vec.Degrees, Confidence: vec.Confidence}) {
		if m.Degree > 0 {
			doc.Clusters = append(doc.Clusters, m)
		}
	}
	doc.ClusterNote = fmt.Sprintf("recomputed from the stored classifier vector using the cluster packs in %s",
		o.clusterFrom)

	// Features are only listed on request: there are over a thousand.
	if o.features || o.sel != "" {
		sels := splitList(o.sel)
		// The store filters by one glob; with several selectors it is cheaper
		// to read the lot and filter here than to query per selector.
		glob := ""
		if len(sels) == 1 {
			glob = sels[0]
		}
		feats, ferr := db.Features(run.ID, glob)
		if ferr != nil {
			return ferr
		}
		for _, f := range feats {
			if len(sels) > 1 && !matchAny(sels, f.Name) {
				continue
			}
			doc.Features = append(doc.Features, f)
			if f.Missing {
				doc.Counts.Missing++
			}
		}
		doc.Counts.FeaturesShown = len(doc.Features)
	}
	doc.Counts.Features = run.Features

	// Filter the classifier and cluster sections by the same selector.
	if o.sel != "" {
		sels := splitList(o.sel)
		var cls []*store.StoredClassifier
		for _, c := range doc.Classifiers {
			if matchAny(sels, c.Name) {
				cls = append(cls, c)
			}
		}
		doc.Classifiers = cls
		var kl []cluster.Membership
		for _, m := range doc.Clusters {
			if matchAny(sels, m.Cluster) {
				kl = append(kl, m)
			}
		}
		doc.Clusters = kl
	}
	if !o.all {
		var cls []*store.StoredClassifier
		for _, c := range doc.Classifiers {
			if c.Applicable && !c.Unknown {
				cls = append(cls, c)
			}
		}
		doc.Classifiers = cls
	}

	switch o.format {
	case "json":
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(doc)
	case "csv":
		return showCSV(doc)
	default:
		return showTable(o, doc)
	}
}

func matchAny(sels []string, name string) bool {
	for _, s := range sels {
		if ok, _ := filepath.Match(s, name); ok || s == name {
			return true
		}
	}
	return false
}

func showTable(o *options, doc *showDoc) error {
	r := doc.Run
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintf(w, "ticket:\t%s\n", r.Ticket)
	fmt.Fprintf(w, "run:\t%d (imported %s)\n", r.ID, short(r.ImportedAt))
	fmt.Fprintf(w, "host:\t%s\n", r.Hostname)
	fmt.Fprintf(w, "collected:\t%s\n", short(r.CollectedAt))
	if r.Iterations > 0 {
		fmt.Fprintf(w, "iterations:\t%d at %gs\n", r.Iterations, r.IntervalS)
	}
	fmt.Fprintf(w, "mysql:\t%s\n", r.MySQLVersion)
	fmt.Fprintf(w, "directory:\t%s\n", r.Dir)
	fmt.Fprintf(w, "collection id:\t%s\n", r.CollectionID)
	packs := r.PackID
	switch {
	case doc.PackStale:
		packs += "  (STALE: the newest run used " + shortID(doc.CurrentPack) + " -- re-store to compare like with like)"
	case doc.CurrentPack != "":
		packs += "  (current)"
	}
	fmt.Fprintf(w, "packs:\t%s\n", packs)
	fmt.Fprintf(w, "stored:\t%d features (%d missing), %d classifiers (%d decided, %d n/a, %d unknown)\n",
		r.Features, r.Missing, doc.Counts.Classifiers, doc.Counts.Decided,
		doc.Counts.NotApplicable, doc.Counts.Unknown)
	if r.Notes != "" {
		fmt.Fprintf(w, "run notes:\t%s\n", cell(r.Notes))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if r.Trigger != "" {
		fmt.Printf("\ntrigger:\n  %s\n", wrapIndent(r.Trigger, 74, "  "))
	}
	if doc.Note.Summary != "" || doc.Note.Resolution != "" {
		fmt.Println()
		if doc.Note.Summary != "" {
			fmt.Printf("summary:    %s\n", wrapIndent(doc.Note.Summary, 66, "            "))
		}
		if doc.Note.Resolution != "" {
			fmt.Printf("resolution: %s\n", wrapIndent(doc.Note.Resolution, 66, "            "))
		}
	} else {
		fmt.Printf("\nno resolution recorded (ashx annotate -ticket %s -resolution \"...\")\n", r.Ticket)
	}

	if len(doc.Clusters) > 0 {
		fmt.Printf("\nclusters -- %s:\n", doc.ClusterNote)
		cw := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
		fmt.Fprintln(cw, "  CLUSTER\tMEMBERSHIP\tCONFIDENCE\tSUPPORT\tTITLE")
		for _, m := range doc.Clusters {
			fmt.Fprintf(cw, "  %s\t%.0f%%\t%.0f%%\t%.0f%%\t%s\n", m.Cluster,
				m.Degree*100, m.Confidence*100, m.Support*100, cell(m.Title))
		}
		if err := cw.Flush(); err != nil {
			return err
		}
	}

	switch {
	case !doc.ActionsRecorded:
		fmt.Printf("\nobvious actions: not recorded -- the run predates them; re-store it to see them\n")
	case len(doc.Actions) == 0:
		fmt.Printf("\nobvious actions: none fired when the run was stored\n")
	default:
		fmt.Printf("\nobvious actions, as stored with the run:\n")
		for _, a := range doc.Actions {
			fmt.Printf("  [%s %s] %s  (%s)\n", a.Severity, a.Kind, a.Title, a.Name)
		}
	}

	if len(doc.Classifiers) > 0 {
		fmt.Printf("\nclassifiers (%d shown):\n", len(doc.Classifiers))
		cw := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
		fmt.Fprintln(cw, "  CLASSIFIER\tVERDICT\tVALUE\tDEGREES\tCONF")
		for _, c := range doc.Classifiers {
			verdict := c.Label
			switch {
			case !c.Applicable:
				verdict = "n/a"
			case c.Unknown:
				verdict = "unknown"
			}
			val := ""
			for _, g := range c.Groups {
				if g.Value != nil {
					val = num(*g.Value)
					break
				}
			}
			reason := ""
			if !c.Applicable || c.Unknown {
				reason = c.Reason
			}
			fmt.Fprintf(cw, "  %s\t%s\t%s\t%s\t%.1f\n", c.Name, cell(verdict), val,
				cell(firstNonEmpty(storedDegrees(c), reason)), c.Confidence)
			if o.evidence {
				for _, g := range c.Groups {
					for _, ev := range g.Evidence {
						fmt.Fprintf(cw, "    · %s\t\t\t%s\t\n", g.Name, cell(ev))
					}
					if len(g.Statistics) > 0 {
						fmt.Fprintf(cw, "    · %s\t\t\t%s\t\n", g.Name, cell(statLine(g.Statistics)))
					}
				}
			}
		}
		if err := cw.Flush(); err != nil {
			return err
		}
	}

	if doc.Features != nil {
		fmt.Printf("\nfeatures (%d of %d stored):\n", doc.Counts.FeaturesShown, doc.Counts.Features)
		fw := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
		fmt.Fprintln(fw, "  FEATURE\tTYPE\tVALUE\tUNIT\tNOTE")
		for _, f := range doc.Features {
			fmt.Fprintf(fw, "  %s\t%s\t%s\t%s\t%s\n", featureKey(f), f.Type,
				cell(storedFeatureValue(f)), f.Unit, cell(f.Note))
		}
		if err := fw.Flush(); err != nil {
			return err
		}
	} else {
		fmt.Printf("\n%d features stored; add -features to list them, or -select 'os.cpu.*' to filter\n",
			doc.Counts.Features)
	}
	return nil
}

func featureKey(f *store.StoredFeature) string {
	if f.Instance == "" {
		return f.Name
	}
	return f.Name + "{" + f.Instance + "}"
}

// storedFeatureValue renders a stored feature the way its type reads: a
// series by its reducers, an enum set by its members.
func storedFeatureValue(f *store.StoredFeature) string {
	if f.Missing {
		return "-"
	}
	switch f.Type {
	case "timeseries":
		parts := []string{fmt.Sprintf("n=%d", f.Samples)}
		for _, k := range []string{"avg", "min", "max", "p95", "slope"} {
			if v, ok := f.Stats[k]; ok {
				parts = append(parts, fmt.Sprintf("%s=%s", k, num(v)))
			}
		}
		return strings.Join(parts, " ")
	case "bool":
		if f.Num != nil && *f.Num != 0 {
			return "true"
		}
		return "false"
	case "numeric":
		if f.Num != nil {
			return num(*f.Num)
		}
		return ""
	case "enum":
		if len(f.Members) > 0 {
			return "{" + strings.Join(f.Members, ",") + "}"
		}
		return f.Str
	default:
		return f.Str
	}
}

func storedDegrees(c *store.StoredClassifier) string {
	type kv struct {
		n string
		d float64
	}
	var all []kv
	for _, g := range c.Groups {
		for _, m := range g.Modifiers {
			if m.Degree > 0.005 {
				all = append(all, kv{m.Name, m.Degree})
			}
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].d > all[j].d })
	var parts []string
	for _, x := range all {
		parts = append(parts, fmt.Sprintf("%s=%.2f", x.n, x.d))
	}
	return strings.Join(parts, " ")
}

func statLine(m map[string]float64) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%s", k, num(m[k])))
	}
	return strings.Join(parts, " ")
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}

// showCSV emits one row per fact, which is the shape to pipe somewhere else.
func showCSV(doc *showDoc) error {
	w := csv.NewWriter(os.Stdout)
	defer w.Flush()
	if err := w.Write([]string{"ticket", "kind", "name", "group", "key", "value", "unit", "note"}); err != nil {
		return err
	}
	t := doc.Ticket
	for _, m := range doc.Clusters {
		if err := w.Write([]string{t, "cluster", m.Cluster, "", "membership",
			fmt.Sprintf("%.4f", m.Degree), "", m.Vetoed}); err != nil {
			return err
		}
	}
	for _, c := range doc.Classifiers {
		state := "decided"
		switch {
		case !c.Applicable:
			state = "not_applicable"
		case c.Unknown:
			state = "unknown"
		}
		if err := w.Write([]string{t, "classifier", c.Name, "", "label", c.Label, "",
			firstNonEmpty(c.Reason, state)}); err != nil {
			return err
		}
		for _, g := range c.Groups {
			for _, m := range g.Modifiers {
				if err := w.Write([]string{t, "modifier", c.Name, g.Name, m.Name,
					fmt.Sprintf("%.4f", m.Degree), g.Unit, ""}); err != nil {
					return err
				}
			}
		}
	}
	for _, f := range doc.Features {
		val := storedFeatureValue(f)
		if err := w.Write([]string{t, "feature", f.Name, f.Instance, f.Type, val, f.Unit, f.Note}); err != nil {
			return err
		}
		for k, v := range f.Stats {
			if err := w.Write([]string{t, "feature_stat", f.Name, f.Instance, k,
				fmt.Sprintf("%g", v), f.Unit, ""}); err != nil {
				return err
			}
		}
	}
	return nil
}

// sharedLine is one shared cluster's two memberships, each with the capture it
// came from when its side has several.
func sharedLine(sc selection.SharedCluster) string {
	line := fmt.Sprintf("new %.0f%%", sc.New*100)
	if sc.NewFrom != "" {
		line += " in " + sc.NewFrom
	}
	line += fmt.Sprintf(", stored %.0f%%", sc.Stored*100)
	if sc.StoredFrom != "" {
		line += " in " + sc.StoredFrom
	}
	return line
}

// openAttachment opens the one attachment extract, classify and info read:
// -dir may name any kind, or a folder or archive holding several, from which
// -attachment (and -service, for a pmm-dump) pick one.
func openAttachment(o *options) (*extract.Collection, error) {
	caps, err := archive.Resolve([]string{o.dir}, unpackDir(o), archive.DefaultLimits)
	if err != nil {
		return nil, err
	}
	var pick []archive.Capture
	for _, c := range caps {
		if o.attach != "" && !strings.Contains(c.Name, o.attach) {
			continue
		}
		if o.service != "" && c.Service != "" && c.Service != o.service {
			continue
		}
		pick = append(pick, c)
	}
	switch len(pick) {
	case 1:
		return extract.OpenCapture(pick[0].Dir, pick[0].Service)
	case 0:
		return nil, fmt.Errorf("%s: no attachment matches -attachment %q -service %q", o.dir, o.attach, o.service)
	}
	var names []string
	for _, c := range pick {
		names = append(names, fmt.Sprintf("%s (%s)", c.Name, c.Kind))
	}
	return nil, fmt.Errorf("%s holds %d attachments; this command reads one, so pick it with -attachment:\n  %s",
		o.dir, len(pick), strings.Join(names, "\n  "))
}
