package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"ash/internal/brief"
	"ash/internal/casework"
	"ash/internal/config"
	"ash/internal/guard"
	"ash/internal/llm"
	"ash/internal/mcpx"
	"ash/internal/skills"
)

// ---------------------------------------------------------------------------
// Settings: models, MCP servers, agents and skills, edited in the browser
// ---------------------------------------------------------------------------
//
// Every change is written back to ash.json (kept as ash.json.bak first) and
// takes effect on the next run, as every request reads the file afresh.
//
// Secrets never reach the page. LLM keys are not in the file at all (a
// provider names the environment variable); MCP header values, env values
// and client secrets are sent masked, and a masked value coming back means
// "keep what is there". Editing is refused when the interface listens
// beyond loopback: it has no login, and the file decides what agents may do.

// secretMask stands for a value the page is not shown.
const secretMask = "••••••"

func (s *server) settingsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/settings", s.handleSettings)
	mux.HandleFunc("POST /api/settings/provider", s.local(s.handleSetProvider))
	mux.HandleFunc("POST /api/settings/mcp", s.local(s.handleSetMCP))
	mux.HandleFunc("POST /api/settings/general", s.local(s.handleSetGeneral))
	mux.HandleFunc("GET /api/settings/mcp/test", s.handleTestMCP)
	mux.HandleFunc("POST /api/settings/secret", s.local(s.handleSetSecret))
	mux.HandleFunc("GET /api/settings/prompt", s.handlePrompt)
	mux.HandleFunc("POST /api/settings/prompt", s.local(s.handleSetPrompt))
	mux.HandleFunc("GET /api/skills", s.handleSkills)
	mux.HandleFunc("GET /api/skills/show", s.handleSkillShow)
	mux.HandleFunc("POST /api/skills/install", s.local(s.handleSkillInstall))
	mux.HandleFunc("POST /api/skills/toggle", s.local(s.handleSkillToggle))
	mux.HandleFunc("POST /api/skills/remove", s.local(s.handleSkillRemove))
	mux.HandleFunc("POST /api/skills/create", s.local(s.handleSkillCreate))
	mux.HandleFunc("GET /api/skills/file", s.handleSkillFile)
	mux.HandleFunc("POST /api/skills/file", s.local(s.handleSkillFileWrite))
	mux.HandleFunc("POST /api/settings/provider/test", s.handleTestProvider)
	mux.HandleFunc("POST /api/settings/notify/test", s.local(s.handleTestNotify))
}

// local refuses a change when the interface is reachable from elsewhere.
func (s *server) local(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.public {
			writeError(w, http.StatusForbidden, errors.New("settings can be changed only when ASH listens on loopback"))
			return
		}
		h(w, r)
	}
}

func mask(m map[string]string) map[string]string {
	if len(m) == 0 {
		return m
	}
	out := map[string]string{}
	for k, v := range m {
		if v == "" {
			out[k] = ""
		} else {
			out[k] = secretMask
		}
	}
	return out
}

// unmask restores the values the page sent back masked.
func unmask(in, old map[string]string) map[string]string {
	for k, v := range in {
		if v == secretMask {
			if ov, ok := old[k]; ok {
				in[k] = ov
			} else {
				delete(in, k)
			}
		}
	}
	return in
}

type mcpOut struct {
	Name string            `json:"name"`
	Spec *config.MCPServer `json:"spec"`
}

func (s *server) handleSettings(w http.ResponseWriter, r *http.Request) {
	o := s.base
	cfg, err := loadConfig(&o)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"error": err.Error(), "editable": false})
		return
	}
	providers := map[string]any{}
	for name, p := range cfg.Providers {
		cp := *p
		cp.Headers = mask(cp.Headers)
		_, has := p.APIKey()
		providers[name] = map[string]any{"spec": cp, "credentials": has || p.BaseURL != "", "key_env": p.KeyEnv(),
			"key_source": config.SecretSource(p.KeyEnv())}
	}
	var servers []mcpOut
	for _, name := range cfg.ServerNames() {
		cp := *cfg.MCPServers[name]
		cp.Headers, cp.Env = mask(cp.Headers), mask(cp.Env)
		if cp.Auth != nil {
			a := *cp.Auth
			if a.ClientSecret != "" {
				a.ClientSecret = secretMask
			}
			cp.Auth = &a
		}
		servers = append(servers, mcpOut{Name: name, Spec: &cp})
	}
	if servers == nil {
		servers = []mcpOut{}
	}
	path := cfg.Path
	if path == "" {
		path = config.Filename + " (not yet written)"
	}
	// Every name the config reads a value from, and where it would come
	// from, so the page can say what is missing.
	type ref struct {
		Name   string `json:"name"`
		Use    string `json:"use"`
		Source string `json:"source"`
	}
	var refs []ref
	for _, name := range cfg.ProviderNames() {
		p := cfg.Providers[name]
		if p.BaseURL == "" || p.APIKeyEnv != "" {
			refs = append(refs, ref{p.KeyEnv(), "API key of model " + name, config.SecretSource(p.KeyEnv())})
		}
	}
	for _, name := range cfg.ServerNames() {
		m := cfg.MCPServers[name]
		for h, env := range m.HeadersEnv {
			refs = append(refs, ref{env, "header " + h + " of MCP server " + name, config.SecretSource(env)})
		}
		if m.Auth != nil && m.Auth.ClientSecretEnv != "" {
			refs = append(refs, ref{m.Auth.ClientSecretEnv, "OAuth client secret of MCP server " + name, config.SecretSource(m.Auth.ClientSecretEnv)})
		}
	}
	if refs == nil {
		refs = []ref{}
	}
	stored, err := config.StoredSecrets()
	if err != nil {
		stored = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path":       path,
		"editable":   !s.public,
		"default":    cfg.Default,
		"providers":  providers,
		"mcp":        servers,
		"ticket":     cfg.Ticket,
		"solve":      cfg.Solve,
		"agents":     cfg.Agents,
		"skill_dirs": cfg.Skills.SkillDirs(),
		"skills":     cfg.Skills,
		"cases_db":   s.cases.Store.Path,
		"language":   cfg.Language,
		"proxy":      cfg.Proxy,
		"notify":     maskedNotify(cfg.Notify),
		"events":     notifyEvents,
		"roles":      config.Roles,
		"prompts":    casework.DefaultPrompts(),
		"ash_tools":  ashToolNames(s),
		"secrets":    map[string]any{"path": config.SecretsPath(), "stored": stored, "refs": refs},
	})
}

// editConfig loads the config, applies a change, validates and saves it.
func (s *server) editConfig(change func(*config.Config) error) error {
	o := s.base
	cfg, err := loadConfig(&o)
	if err != nil {
		return err
	}
	if cfg.Path == "" && o.configPath != "" {
		cfg.Path = o.configPath
	}
	if err := change(cfg); err != nil {
		return err
	}
	for name, p := range cfg.Providers {
		p.Name = name
	}
	for name, m := range cfg.MCPServers {
		m.Name = name
	}
	return cfg.Save()
}

func (s *server) handleSetProvider(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        string           `json:"name"`
		Provider    *config.Provider `json:"provider"`
		Delete      bool             `json:"delete"`
		MakeDefault bool             `json:"make_default"`
		APIKey      string           `json:"api_key"`
		ForgetKey   bool             `json:"forget_key"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	err := s.editConfig(func(cfg *config.Config) error {
		if req.Name == "" {
			return errors.New("a provider needs a name")
		}
		if req.Delete {
			delete(cfg.Providers, req.Name)
			if cfg.Default == req.Name {
				cfg.Default = ""
			}
			return nil
		}
		if req.Provider == nil {
			return errors.New("no provider given")
		}
		if cfg.Providers == nil {
			cfg.Providers = map[string]*config.Provider{}
		}
		var old map[string]string
		if p := cfg.Providers[req.Name]; p != nil {
			old = p.Headers
		}
		req.Provider.Headers = unmask(req.Provider.Headers, old)
		cfg.Providers[req.Name] = req.Provider
		if req.MakeDefault || len(cfg.Providers) == 1 {
			cfg.Default = req.Name
		}
		if err := cfg.Check(); err != nil {
			return err
		}
		switch {
		case strings.TrimSpace(req.APIKey) != "":
			return config.SetSecret(req.Provider.KeyEnv(), strings.TrimSpace(req.APIKey))
		case req.ForgetKey:
			return config.SetSecret(req.Provider.KeyEnv(), "")
		}
		return nil
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleSetMCP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name   string            `json:"name"`
		Server *config.MCPServer `json:"server"`
		Delete bool              `json:"delete"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	err := s.editConfig(func(cfg *config.Config) error {
		if req.Name == "" {
			return errors.New("an MCP server needs a name")
		}
		if req.Delete {
			delete(cfg.MCPServers, req.Name)
			return nil
		}
		if req.Server == nil {
			return errors.New("no server given")
		}
		if cfg.MCPServers == nil {
			cfg.MCPServers = map[string]*config.MCPServer{}
		}
		in := req.Server
		if old := cfg.MCPServers[req.Name]; old != nil {
			in.Headers = unmask(in.Headers, old.Headers)
			in.Env = unmask(in.Env, old.Env)
			if in.Auth != nil && in.Auth.ClientSecret == secretMask {
				in.Auth.ClientSecret = ""
				if old.Auth != nil {
					in.Auth.ClientSecret = old.Auth.ClientSecret
				}
			}
		} else {
			in.Headers, in.Env = unmask(in.Headers, nil), unmask(in.Env, nil)
		}
		if in.Auth != nil && in.Auth.Type == "" {
			in.Auth = nil
		}
		cfg.MCPServers[req.Name] = in
		return nil
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleSetGeneral(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Default  *string              `json:"default"`
		Ticket   *config.TicketSource `json:"ticket"`
		Agents   *config.Agents       `json:"agents"`
		Solve    *config.Solve        `json:"solve"`
		Skills   *config.Skills       `json:"skills"`
		Language *string              `json:"language"`
		Proxy    *string              `json:"proxy"`
		Notify   *config.Notify       `json:"notify"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	err := s.editConfig(func(cfg *config.Config) error {
		if req.Default != nil {
			cfg.Default = *req.Default
		}
		if req.Ticket != nil {
			cfg.Ticket = *req.Ticket
		}
		if req.Agents != nil {
			cfg.Agents = *req.Agents
		}
		if req.Solve != nil {
			cfg.Solve = *req.Solve
		}
		if req.Language != nil {
			cfg.Language = strings.TrimSpace(*req.Language)
		}
		if req.Proxy != nil {
			cfg.Proxy = strings.TrimSpace(*req.Proxy)
			if _, err := cfg.HTTPClient("", 0, false); err != nil {
				return err
			}
		}
		if req.Notify != nil {
			old := map[string]string{}
			for _, ch := range cfg.Notify.Channels {
				old[ch.Name] = ch.URL
			}
			for i := range req.Notify.Channels {
				if req.Notify.Channels[i].URL == secretMask {
					req.Notify.Channels[i].URL = old[req.Notify.Channels[i].Name]
				}
			}
			cfg.Notify = *req.Notify
		}
		if req.Skills != nil {
			var dirs []string
			for _, d := range req.Skills.Dirs {
				if d = strings.TrimSpace(d); d != "" {
					dirs = append(dirs, d)
				}
			}
			cfg.Skills.Dirs = dirs
		}
		return nil
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleTestMCP connects to one server and lists its tools with the policy
// each would get from the gate.
func (s *server) handleTestMCP(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	o := s.base
	cfg, err := loadConfig(&o)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	spec, ok := cfg.MCPServers[name]
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Errorf("no MCP server %q", name))
		return
	}
	// Connect ignores disabled servers and hides tools off the allowlist;
	// a test lists everything, so tools can be switched on and off.
	allow := map[string]bool{}
	for _, t := range spec.Tools {
		allow[t] = true
	}
	cp := *spec
	cp.Disabled, cp.Tools = false, nil
	cfg.MCPServers[name] = &cp
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	start := time.Now()
	pool, err := mcpx.Connect(ctx, cfg, []string{name})
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	defer pool.Close()
	var srv *mcpx.Server
	for _, sv := range pool.Servers() {
		if sv.Name == name {
			srv = sv
		}
	}
	if srv == nil || srv.Err != nil {
		msg := "did not connect"
		if srv != nil {
			msg = srv.Err.Error()
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": msg})
		return
	}
	trusted := map[string]bool{}
	if cfg.Ticket.Tool != "" {
		if sv, tool, err := pool.Resolve(cfg.Ticket.Tool); err == nil {
			trusted[mcpx.QualifiedName(sv.Name, tool)] = true
		}
	}
	rules := guard.Rules{Ordered: cfg.Agents.Rules, Config: cfg.Agents.Approval, Trusted: trusted}
	type toolOut struct {
		Name        string       `json:"name"`
		Tool        string       `json:"tool"`
		Description string       `json:"description"`
		Policy      guard.Policy `json:"policy"`
		Why         string       `json:"why"`
		ByInput     bool         `json:"by_input,omitempty"`
		Enabled     bool         `json:"enabled"`
	}
	var tools []toolOut
	for _, t := range pool.Tools() {
		pol, why := rules.Decide(t.Name)
		_, bare, _ := strings.Cut(t.Name, "__")
		tools = append(tools, toolOut{t.Name, bare, firstLine(t.Description), pol, why, rules.InputDependent(t.Name), len(allow) == 0 || allow[bare]})
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tools": tools, "ms": time.Since(start).Milliseconds()})
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

// ---------------------------------------------------------------------------
// /api/skills
// ---------------------------------------------------------------------------

func (s *server) skillSet() (*config.Config, *skills.Set, error) {
	o := s.base
	cfg, err := loadConfig(&o)
	if err != nil {
		return nil, nil, err
	}
	set, err := skills.Load(cfg.Skills.SkillDirs(), cfg.Skills.Disabled)
	return cfg, set, err
}

func (s *server) handleSkills(w http.ResponseWriter, r *http.Request) {
	cfg, set, err := s.skillSet()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	list := set.Skills
	if list == nil {
		list = []*skills.Skill{}
	}
	dirs := cfg.Skills.SkillDirs()
	usage, err := s.cases.Store.SkillUsage()
	if err != nil {
		usage = map[string]casework.SkillUse{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"skills": list, "dirs": dirs, "install_dir": installDir(dirs), "editable": !s.public, "usage": usage})
}

func installDir(dirs []string) string {
	d := dirs[0]
	if abs, err := filepath.Abs(d); err == nil {
		return abs
	}
	return d
}

func (s *server) handleSkillShow(w http.ResponseWriter, r *http.Request) {
	_, set, err := s.skillSet()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	sk, ok := set.Get(r.URL.Query().Get("name"))
	if !ok {
		writeError(w, http.StatusNotFound, errors.New("no such skill"))
		return
	}
	body, err := sk.Body()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"skill": sk, "body": body})
}

func (s *server) handleSkillInstall(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Spec    string `json:"spec"`
		Replace bool   `json:"replace"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	g, err := skills.ParseGitHub(req.Spec)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	cfg, _, err := s.skillSet()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	dir := cfg.Skills.SkillDirs()[0]
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	hc, err := cfg.HTTPClient("", 2*time.Minute, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	got, err := skills.Install(r.Context(), dir, g, skills.InstallOptions{Replace: req.Replace, Token: githubToken(), Client: hc})
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"installed": got})
}

func (s *server) handleSkillToggle(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name    string `json:"name"`
		Enabled bool   `json:"enabled"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	err := s.editConfig(func(cfg *config.Config) error {
		var keep []string
		for _, d := range cfg.Skills.Disabled {
			if d != req.Name {
				keep = append(keep, d)
			}
		}
		if !req.Enabled {
			keep = append(keep, req.Name)
		}
		sort.Strings(keep)
		cfg.Skills.Disabled = keep
		return nil
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleSkillRemove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	_, set, err := s.skillSet()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	sk, ok := set.Get(req.Name)
	if !ok {
		writeError(w, http.StatusNotFound, errors.New("no such skill"))
		return
	}
	if err := skills.Remove(sk); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleSkillCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Body        string `json:"body"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	cfg, _, err := s.skillSet()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	sk, err := skills.Create(cfg.Skills.SkillDirs()[0], req.Name, req.Description, req.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"skill": sk})
}

func (s *server) handleSetSecret(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := config.SetSecret(strings.TrimSpace(req.Name), req.Value); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// defaultPromptFile is where reply instructions edited in the browser are
// written, beside ash.json, when solve.system_prompt_file names none.
const defaultPromptFile = "reply-instructions.md"

// handlePrompt returns the reply instructions in force: the configured
// file's, else the built-in ones.
func (s *server) handlePrompt(w http.ResponseWriter, r *http.Request) {
	o := s.base
	cfg, err := loadConfig(&o)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	out := map[string]any{"builtin": brief.SystemPrompt, "file": cfg.Solve.SystemPromptFile, "custom": false, "text": brief.SystemPrompt}
	if f := cfg.Solve.SystemPromptFile; f != "" {
		b, err := os.ReadFile(promptPath(cfg, f))
		if err != nil {
			out["error"] = err.Error()
		} else {
			out["text"], out["custom"] = string(b), true
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// promptPath resolves a prompt file relative to ash.json.
func promptPath(cfg *config.Config, f string) string {
	if filepath.IsAbs(f) || cfg.Path == "" {
		return f
	}
	return filepath.Join(filepath.Dir(cfg.Path), f)
}

// handleSetPrompt writes custom reply instructions, or with reset goes back
// to the built-in ones (the file is left on disk).
func (s *server) handleSetPrompt(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text  string `json:"text"`
		Reset bool   `json:"reset"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	err := s.editConfig(func(cfg *config.Config) error {
		if req.Reset || strings.TrimSpace(req.Text) == "" {
			cfg.Solve.SystemPromptFile = ""
			return nil
		}
		f := cfg.Solve.SystemPromptFile
		if f == "" {
			f = defaultPromptFile
		}
		if cfg.Path == "" {
			cfg.Path = config.Filename
		}
		if err := os.WriteFile(promptPath(cfg, f), []byte(strings.TrimRight(req.Text, "\n")+"\n"), 0o644); err != nil {
			return err
		}
		cfg.Solve.SystemPromptFile = f
		return nil
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// githubToken is the token for private skill repositories, from the
// environment or the stored secrets.
func githubToken() string {
	for _, name := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
		if v, ok := config.Lookup(name); ok {
			return v
		}
	}
	return ""
}

func maskedNotify(n config.Notify) config.Notify {
	out := n
	out.Channels = make([]config.Channel, len(n.Channels))
	for i, ch := range n.Channels {
		if ch.URL != "" {
			ch.URL = secretMask
		}
		out.Channels[i] = ch
	}
	return out
}

// ashToolNames lists ASH's own analysis tools, for the per-role switches.
func ashToolNames(s *server) []map[string]string {
	var out []map[string]string
	for _, t := range ashTools(s, &problem{}, nil) {
		out = append(out, map[string]string{"name": t.Name, "description": firstLine(t.Description)})
	}
	return out
}

// handleTestProvider asks one model for a one-word answer.
func (s *server) handleTestProvider(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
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
	p, ok := cfg.Providers[req.Name]
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Errorf("no model %q", req.Name))
		return
	}
	c, err := oneClient(&o, cfg, p)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	text, took, err := llm.Ping(ctx, c)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error(), "ms": took.Milliseconds()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "text": truncateTo(text, 200), "ms": took.Milliseconds()})
}

func (s *server) handleTestNotify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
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
	for i := range cfg.Notify.Channels {
		ch := &cfg.Notify.Channels[i]
		if ch.Name != req.Name {
			continue
		}
		n := notice{Event: "test", Text: "A test notification from ASH. Channels are set up in Settings → Notifications."}
		if err := send(cfg, ch, n); err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	writeError(w, http.StatusNotFound, fmt.Errorf("no channel %q", req.Name))
}

// maxSkillFile bounds a skill file edited in the browser.
const maxSkillFile = 512 << 10

// skillFilePath resolves a path inside a skill's folder, refusing anything
// that would leave it.
func skillFilePath(sk *skills.Skill, rel string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(strings.TrimSpace(rel)))
	if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q is outside the skill", rel)
	}
	for _, part := range strings.Split(clean, string(filepath.Separator)) {
		if strings.HasPrefix(part, ".") {
			return "", fmt.Errorf("path %q names a hidden file", rel)
		}
	}
	full := filepath.Join(sk.Dir, clean)
	// A link inside the skill could point anywhere.
	if fi, err := os.Lstat(full); err == nil && !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%q is not a regular file", rel)
	}
	return full, nil
}

func (s *server) handleSkillFile(w http.ResponseWriter, r *http.Request) {
	_, set, err := s.skillSet()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	sk, ok := set.Get(r.URL.Query().Get("name"))
	if !ok {
		writeError(w, http.StatusNotFound, errors.New("no such skill"))
		return
	}
	full, err := skillFilePath(sk, r.URL.Query().Get("path"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	fi, err := os.Stat(full)
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	if fi.Size() > maxSkillFile {
		writeError(w, http.StatusBadRequest, fmt.Errorf("%s is %d bytes, too large to edit here", r.URL.Query().Get("path"), fi.Size()))
		return
	}
	b, err := os.ReadFile(full)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"content": string(b)})
}

func (s *server) handleSkillFileWrite(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name    string `json:"name"`
		Path    string `json:"path"`
		Content string `json:"content"`
		Delete  bool   `json:"delete"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	_, set, err := s.skillSet()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	sk, ok := set.Get(req.Name)
	if !ok {
		writeError(w, http.StatusNotFound, errors.New("no such skill"))
		return
	}
	full, err := skillFilePath(sk, req.Path)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	isMain := filepath.Clean(full) == filepath.Join(sk.Dir, skills.Filename)
	switch {
	case req.Delete && isMain:
		err = errors.New("SKILL.md is the skill; remove the skill instead")
	case req.Delete:
		err = os.Remove(full)
	case len(req.Content) > maxSkillFile:
		err = fmt.Errorf("the file is larger than %d bytes", maxSkillFile)
	default:
		if err = os.MkdirAll(filepath.Dir(full), 0o755); err == nil {
			err = os.WriteFile(full, []byte(req.Content), 0o644)
		}
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	// Re-read so a SKILL.md edit that broke the front matter is reported.
	_, set, _ = s.skillSet()
	sk, _ = set.Get(req.Name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "skill": sk})
}
