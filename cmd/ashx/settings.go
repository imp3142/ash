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
	"ash/internal/config"
	"ash/internal/guard"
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
		Default *string              `json:"default"`
		Ticket  *config.TicketSource `json:"ticket"`
		Agents  *config.Agents       `json:"agents"`
		Solve   *config.Solve        `json:"solve"`
		Skills  *config.Skills       `json:"skills"`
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
	if spec.Disabled {
		// Connect ignores disabled servers; a test is an explicit ask.
		cp := *spec
		cp.Disabled = false
		cfg.MCPServers[name] = &cp
	}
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
	rules := guard.Rules{Config: cfg.Agents.Approval, Trusted: trusted}
	type toolOut struct {
		Name        string       `json:"name"`
		Description string       `json:"description"`
		Policy      guard.Policy `json:"policy"`
		Why         string       `json:"why"`
	}
	var tools []toolOut
	for _, t := range pool.Tools() {
		pol, why := rules.Decide(t.Name)
		tools = append(tools, toolOut{t.Name, firstLine(t.Description), pol, why})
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
	writeJSON(w, http.StatusOK, map[string]any{"skills": list, "dirs": dirs, "install_dir": installDir(dirs), "editable": !s.public})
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
	got, err := skills.Install(r.Context(), dir, g, skills.InstallOptions{Replace: req.Replace, Token: githubToken()})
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
