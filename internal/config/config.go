// Package config reads ash.json: the LLM providers ASH may talk to, the MCP
// servers it may call, and the bindings that tell it which MCP tool fetches a
// ticket.
//
// Credentials are deliberately not part of this file. A provider names the
// environment variable its key lives in, so the config can be committed to a
// repository and shared across a team without anyone's key travelling with it.
package config

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Config is the whole file.
type Config struct {
	// Providers are the LLMs ASH may talk to, keyed by the name used on the
	// command line: "claude", "chatgpt", "local", whatever the user calls them.
	Providers map[string]*Provider `json:"providers,omitempty"`
	// Default names the provider used when -provider is not given.
	Default string `json:"default,omitempty"`

	// MCPServers follows the shape Claude Desktop and the other MCP hosts
	// use, so an existing server definition can be pasted in unchanged.
	MCPServers map[string]*MCPServer `json:"mcpServers,omitempty"`

	// Ticket binds a ticket identifier to the MCP tool that fetches it.
	Ticket TicketSource `json:"ticket,omitempty"`

	// Solve holds defaults for the solve command.
	Solve Solve `json:"solve,omitempty"`

	// Skills says where skills live and which are switched off.
	Skills Skills `json:"skills,omitempty"`

	// Agents configures case work: the planner, its workers, the reporter
	// and the gate their tool calls pass through.
	Agents Agents `json:"agents,omitempty"`

	// Language is the language of everything a person reads -- replies,
	// summaries, chat answers. Empty: the customer's language when the
	// ticket shows it, else English.
	Language string `json:"language,omitempty"`

	// Proxy is an HTTP(S) proxy for every outgoing connection ASH makes:
	// models, MCP servers over HTTP, GitHub. A provider's own proxy wins.
	Proxy string `json:"proxy,omitempty"`

	// Notify sends case events -- a draft ready, a call waiting for
	// approval, a failure -- to chat or webhooks.
	Notify Notify `json:"notify,omitempty"`

	// Path records where this config was read from, for error messages.
	Path string `json:"-"`
}

// Provider is one LLM endpoint.
type Provider struct {
	// Kind selects the wire protocol: "anthropic" or "openai". The openai
	// kind speaks the Chat Completions API, which is what OpenAI, Azure
	// OpenAI, OpenRouter, Groq, Together, vLLM, llama.cpp and Ollama all
	// serve, so one kind plus a base URL covers "and so on".
	Kind  string `json:"kind"`
	Model string `json:"model"`
	// BaseURL overrides the provider's default endpoint.
	BaseURL string `json:"base_url,omitempty"`
	// APIKeyEnv names the environment variable holding the key. Keys are
	// never read from this file.
	APIKeyEnv string `json:"api_key_env,omitempty"`
	// MaxTokens caps the reply. Zero takes the package default.
	MaxTokens int `json:"max_tokens,omitempty"`
	// Effort is the Anthropic output_config effort: low, medium, high,
	// xhigh or max. Ignored by other kinds.
	Effort string `json:"effort,omitempty"`
	// Thinking controls extended thinking on the kinds that have it:
	// "adaptive" (default), "summarized" to also show the reasoning, or
	// "off".
	Thinking string `json:"thinking,omitempty"`
	// Temperature is sent only when set; the current Anthropic models reject
	// it, so it exists for the openai kind.
	Temperature *float64 `json:"temperature,omitempty"`
	// Headers are added to every request, for gateways that want their own.
	Headers map[string]string `json:"headers,omitempty"`
	// Proxy overrides the global proxy for this provider; "direct" uses
	// none.
	Proxy string `json:"proxy,omitempty"`
	// Retries is how many times a failed request (network error, 429, 5xx)
	// is retried with backoff before the provider is given up on. Zero
	// takes the default of 2; -1 retries never.
	Retries int `json:"retries,omitempty"`
	// Fallback names providers tried in order when this one fails before
	// the model has called any tool.
	Fallback []string `json:"fallback,omitempty"`

	Name string `json:"-"`
}

// MCPServer is one MCP endpoint, either a command to run over stdio or a URL
// to talk to over streamable HTTP.
type MCPServer struct {
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	// URL selects the streamable HTTP transport instead of stdio.
	URL string `json:"url,omitempty"`
	// Transport is "sse" for a server that speaks the older HTTP+SSE
	// transport; empty is streamable HTTP.
	Transport string `json:"transport,omitempty"`
	// Insecure skips TLS certificate verification, for an internal server
	// with a self-signed certificate.
	Insecure bool `json:"insecure,omitempty"`
	// Headers are sent with every request to a URL server: an API key
	// ("x-sn-apikey"), or whatever a gateway asks for.
	Headers map[string]string `json:"headers,omitempty"`
	// HeadersEnv are headers whose values are read from environment
	// variables, header name -> variable name, so a key need not be written
	// into the file.
	HeadersEnv map[string]string `json:"headers_env,omitempty"`
	// Auth logs in to a URL server that wants an OAuth token (see
	// `ashx mcp login`).
	Auth *MCPAuth `json:"auth,omitempty"`
	// Disabled keeps a definition in the file without connecting to it.
	Disabled bool `json:"disabled,omitempty"`
	// Tools, when set, is the allowlist of tool names exposed to the model.
	// An MCP server is someone else's code deciding what ASH can do; naming
	// the tools keeps that decision here.
	Tools []string `json:"tools,omitempty"`
	// TimeoutSeconds bounds a single tool call. Zero takes the default.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`

	Name string `json:"-"`
}

// MCPAuth is OAuth for an MCP server over HTTP, the way ServiceNow's MCP
// servers want it: an OAuth client registered by the server's administrator
// (a client ID, and a secret only for a confidential client), a person
// logging in once in the browser (authorisation code with PKCE S256, via
// `ashx mcp login`), and a refresh token kept on this machine that ASH
// renews access tokens with from then on.
type MCPAuth struct {
	// Type is "oauth".
	Type     string `json:"type"`
	ClientID string `json:"client_id"`
	// ClientSecret is for a confidential client only; a public client (a
	// tool on a laptop) has none and relies on PKCE. ClientSecretEnv names
	// an environment variable holding it instead, which keeps the secret
	// out of the file.
	ClientSecret    string `json:"client_secret,omitempty"`
	ClientSecretEnv string `json:"client_secret_env,omitempty"`
	// TokenAuthMethod is how the client authenticates at the token
	// endpoint: "client_secret_basic" (HTTP Basic), "client_secret_post"
	// (in the form) or "none" (a public client). Empty: none without a
	// secret, otherwise whichever the server accepts.
	TokenAuthMethod string `json:"token_auth_method,omitempty"`
	// RedirectURI is where the server sends the browser back after the
	// login. It must match the URI registered for the client exactly --
	// localhost and 127.0.0.1 are different URIs. A loopback URI
	// (localhost, 127.0.0.1, [::1]) is listened on by ASH; any other is a
	// hosted callback, and the address the browser lands on is pasted back.
	// Empty: http://localhost:<redirect_port>/callback.
	RedirectURI string `json:"redirect_uri,omitempty"`
	// RedirectPort is the port of the default redirect URI. Default 8765.
	RedirectPort int `json:"redirect_port,omitempty"`
	// Scopes are sent only when set; ServiceNow's MCP servers advertise
	// none, so leave them empty unless the administrator says otherwise.
	Scopes []string `json:"scopes,omitempty"`
	// AuthURL, TokenURL and RevocationURL are the authorisation, token and
	// revocation endpoints; empty ones are discovered from the server (RFC
	// 9728 and RFC 8414). The revocation endpoint is used at logout.
	AuthURL       string `json:"auth_url,omitempty"`
	TokenURL      string `json:"token_url,omitempty"`
	RevocationURL string `json:"revocation_url,omitempty"`
	// Resource is sent as the RFC 8707 resource parameter, which the MCP
	// authorisation spec asks for. Empty sends the server URL; "-" sends
	// none, for authorisation servers that reject it.
	Resource string `json:"resource,omitempty"`
}

// Port is the redirect port, defaulted.
func (a *MCPAuth) Port() int {
	if a.RedirectPort > 0 {
		return a.RedirectPort
	}
	return 8765
}

// Redirect is the redirect URI, defaulted.
func (a *MCPAuth) Redirect() string {
	if a.RedirectURI != "" {
		return a.RedirectURI
	}
	return fmt.Sprintf("http://localhost:%d/callback", a.Port())
}

// Secret is the client secret, from the file or from its environment
// variable; empty for a public client.
func (a *MCPAuth) Secret() string {
	if a.ClientSecret != "" {
		return a.ClientSecret
	}
	if a.ClientSecretEnv != "" {
		v, _ := Lookup(a.ClientSecretEnv)
		return v
	}
	return ""
}

// HeaderValues are a server's headers with the environment ones filled in.
func (s *MCPServer) HeaderValues() map[string]string {
	if len(s.HeadersEnv) == 0 {
		return s.Headers
	}
	out := map[string]string{}
	for k, v := range s.Headers {
		out[k] = v
	}
	for k, env := range s.HeadersEnv {
		if v, ok := Lookup(env); ok {
			out[k] = v
		}
	}
	return out
}

// TicketSource says how to turn a ticket identifier into ticket text.
type TicketSource struct {
	// Tool is "<server>.<tool>" or just "<tool>" when it is unambiguous.
	Tool string `json:"tool,omitempty"`
	// Arg is the tool argument that takes the identifier.
	Arg string `json:"arg,omitempty"`
	// Args are extra fixed arguments sent with every fetch.
	Args map[string]any `json:"args,omitempty"`
}

// Solve holds the defaults for the solve command.
type Solve struct {
	// Provider overrides Config.Default for solve only.
	Provider string `json:"provider,omitempty"`
	// AllowTools lets the model call MCP tools while answering, rather than
	// only reading the brief ASH prepared.
	AllowTools bool `json:"allow_tools,omitempty"`
	// MaxSteps bounds the tool-calling loop.
	MaxSteps int `json:"max_steps,omitempty"`
	// AskWithoutPrecedents sends the question even when stage #4 declined.
	// Off by default: a declined analysis is an answer, and asking anyway is
	// how a system that can say "I can't" stops saying it.
	AskWithoutPrecedents bool `json:"ask_without_precedents,omitempty"`
	// SystemPromptFile replaces the built-in instructions.
	SystemPromptFile string `json:"system_prompt_file,omitempty"`
	// Brevity is how long the reply may be: normal, brief (about 250
	// words) or terse (about 120).
	Brevity string `json:"brevity,omitempty"`
}

// Skills locates skills on disk.
type Skills struct {
	// Dirs are searched in order; the first holds installed skills. Empty:
	// ./skills, then ~/.config/ash/skills.
	Dirs []string `json:"dirs,omitempty"`
	// Disabled names skills that exist but are not offered to agents.
	Disabled []string `json:"disabled,omitempty"`
}

// SkillDirs are the skill directories, defaulted.
func (s Skills) SkillDirs() []string {
	if len(s.Dirs) > 0 {
		return s.Dirs
	}
	out := []string{"skills"}
	if home, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(home, ".config", "ash", "skills"))
	}
	return out
}

// Agents configures a case's agents.
type Agents struct {
	// Workers is how many workers run a case's intents at once. Default 3.
	Workers int `json:"workers,omitempty"`
	// Planner, Worker, Reporter and Chat name the provider each role uses;
	// empty falls back to solve.provider, then the default.
	Planner  string `json:"planner,omitempty"`
	Worker   string `json:"worker,omitempty"`
	Reporter string `json:"reporter,omitempty"`
	Chat     string `json:"chat,omitempty"`
	// PlannerSteps and WorkerSteps bound each role's tool loop.
	PlannerSteps int `json:"planner_steps,omitempty"`
	WorkerSteps  int `json:"worker_steps,omitempty"`
	// MaxIntents bounds how many intents one case may run in all, so a
	// planner that keeps finding directions cannot spend without end.
	// Default 24.
	MaxIntents int `json:"max_intents,omitempty"`
	// RequirePrecedent keeps stage #4's decline in front of the agents: a
	// case with no stored ticket like it is not investigated. Off by
	// default -- a case is worked from its own evidence, the shapes ASH
	// matched become hypotheses the workers check against the raw data,
	// and the draft declines when none is confirmed.
	RequirePrecedent bool `json:"require_precedent,omitempty"`
	// SeedHypotheses is how many of the strongest matched shapes become
	// hypotheses when the investigation starts. Default 6; -1 seeds none.
	SeedHypotheses int `json:"seed_hypotheses,omitempty"`
	// Approval maps tool-name patterns (globs on "<server>__<tool>") to
	// allow, ask or deny. The first match by specificity wins; see the
	// guard package for the defaults, which deny anything that looks like
	// a write to a ticket.
	Approval map[string]string `json:"approval,omitempty"`
	// ApprovalTimeoutSeconds is how long a call waits for a person before
	// it is denied. Default 900.
	ApprovalTimeoutSeconds int `json:"approval_timeout_seconds,omitempty"`
	// CasesDB is the SQLite file cases are kept in. Default ash-cases.db.
	CasesDB string `json:"cases_db,omitempty"`

	// Prompts replace a role's built-in instructions: planner, worker,
	// reporter (what the reporter adds to the reply instructions) and chat.
	Prompts map[string]string `json:"prompts,omitempty"`
	// Instructions are added to a role's instructions, built-in or not:
	// standing constraints such as "never suggest restarting production".
	// The key "all" applies to every role.
	Instructions map[string]string `json:"instructions,omitempty"`
	// Tools limits what each role may call: globs on tool names
	// (ash__correlate, skill__*, tickets__*) that role does not get.
	Tools map[string]RoleTools `json:"tools,omitempty"`
	// Rules are approval rules checked in order before Approval: the first
	// enabled rule that matches decides.
	Rules []ApprovalRule `json:"rules,omitempty"`
	// ApprovalTimeoutAction is what happens to a call nobody answered:
	// deny (default) or allow.
	ApprovalTimeoutAction string `json:"approval_timeout_action,omitempty"`
}

// Roles are the agent roles, in the order the page shows them.
var Roles = []string{"planner", "worker", "reporter", "chat"}

// RoleTools is one role's tool access.
type RoleTools struct {
	Disabled []string `json:"disabled,omitempty"`
}

// ApprovalRule decides calls that match it.
type ApprovalRule struct {
	Name string `json:"name,omitempty"`
	// Disabled keeps the rule without applying it.
	Disabled bool `json:"disabled,omitempty"`
	// Target is what the pattern is matched against: "tool" (the qualified
	// name, default) or "input" (the call's JSON arguments).
	Target string `json:"target,omitempty"`
	// Match is "glob" (default for tool), "contains" (default for input)
	// or "regex".
	Match   string `json:"match,omitempty"`
	Pattern string `json:"pattern"`
	// Action is allow, ask or deny.
	Action string `json:"action"`
	// Message is told to the model when the rule denies a call.
	Message string `json:"message,omitempty"`
	// TimeoutSeconds and TimeoutAction override the approval timeout for
	// calls this rule asks about.
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
	TimeoutAction  string `json:"timeout_action,omitempty"`
}

// Notify configures notifications.
type Notify struct {
	// BaseURL is this interface's address as people reach it, for links in
	// messages, e.g. http://ash.internal:8347.
	BaseURL  string    `json:"base_url,omitempty"`
	Channels []Channel `json:"channels,omitempty"`
}

// Channel is one destination.
type Channel struct {
	Name string `json:"name"`
	// Kind is "slack" (an incoming webhook), "webhook" (JSON POST) or
	// "teams" (an incoming webhook).
	Kind string `json:"kind"`
	// URL is where to send; URLEnv names a variable or stored secret
	// holding it instead, since webhook URLs are credentials.
	URL    string `json:"url,omitempty"`
	URLEnv string `json:"url_env,omitempty"`
	// Events are the case events sent: drafted, approval, declined,
	// failed, concluded. Empty sends drafted, approval and failed.
	Events   []string `json:"events,omitempty"`
	Disabled bool     `json:"disabled,omitempty"`
}

// Endpoint is the channel's URL, from the file or the secret it names.
func (c *Channel) Endpoint() string {
	if c.URL != "" {
		return c.URL
	}
	v, _ := Lookup(c.URLEnv)
	return v
}

// Role resolves the provider for an agent role.
func (c *Config) Role(role string) string {
	var p string
	switch role {
	case "planner":
		p = c.Agents.Planner
	case "worker":
		p = c.Agents.Worker
	case "reporter":
		p = c.Agents.Reporter
	case "chat":
		p = c.Agents.Chat
	}
	if p == "" {
		p = c.Solve.Provider
	}
	return p
}

// Save writes the config back to its file, atomically and readable only by
// its owner: the file can hold MCP headers and client secrets. The previous
// version is kept beside it as <file>.bak.
func (c *Config) Save() error {
	if c.Path == "" {
		c.Path = Filename
	}
	if err := c.check(); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if old, err := os.ReadFile(c.Path); err == nil {
		if err := os.WriteFile(c.Path+".bak", old, 0o600); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(c.Path), ".ash-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), c.Path)
}

// Check validates a config built in memory, as Load validates a file.
func (c *Config) Check() error { return c.check() }

// Filename is the name looked for in the working directory.
const Filename = "ash.json"

// Load reads the config from path, or finds it if path is empty: ./ash.json,
// then $ASH_CONFIG, then ~/.config/ash/ash.json. A missing file is not an
// error -- it yields an empty config, so the commands that do not need one
// keep working.
func Load(path string) (*Config, error) {
	if path == "" {
		for _, cand := range searchPath() {
			if _, err := os.Stat(cand); err == nil {
				path = cand
				break
			}
		}
	}
	if path == "" {
		return &Config{}, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		// A typo in a key name would otherwise be silently ignored, and the
		// user would be left wondering why their setting did nothing.
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.Path = path
	for name, p := range c.Providers {
		p.Name = name
	}
	for name, s := range c.MCPServers {
		s.Name = name
	}
	if err := c.check(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

func searchPath() []string {
	var out []string
	out = append(out, Filename)
	if p := os.Getenv("ASH_CONFIG"); p != "" {
		out = append(out, p)
	}
	if home, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(home, ".config", "ash", Filename))
	}
	return out
}

func (c *Config) check() error {
	for name, p := range c.Providers {
		switch p.Kind {
		case "anthropic", "openai":
		case "":
			return fmt.Errorf("provider %q has no kind (want anthropic or openai)", name)
		default:
			return fmt.Errorf("provider %q: unknown kind %q (want anthropic or openai)", name, p.Kind)
		}
		if p.Model == "" {
			return fmt.Errorf("provider %q has no model", name)
		}
		switch p.Effort {
		case "", "low", "medium", "high", "xhigh", "max":
		default:
			return fmt.Errorf("provider %q: unknown effort %q", name, p.Effort)
		}
		switch p.Thinking {
		case "", "adaptive", "summarized", "off":
		default:
			return fmt.Errorf("provider %q: unknown thinking %q (want adaptive, summarized or off)", name, p.Thinking)
		}
	}
	if c.Default != "" {
		if _, ok := c.Providers[c.Default]; !ok {
			return fmt.Errorf("default provider %q is not defined", c.Default)
		}
	}
	switch c.Solve.Brevity {
	case "", "normal", "brief", "terse":
	default:
		return fmt.Errorf("solve.brevity %q: want normal, brief or terse", c.Solve.Brevity)
	}
	if c.Solve.Provider != "" {
		if _, ok := c.Providers[c.Solve.Provider]; !ok {
			return fmt.Errorf("solve.provider %q is not defined", c.Solve.Provider)
		}
	}
	for _, r := range []struct{ k, v string }{{"planner", c.Agents.Planner}, {"worker", c.Agents.Worker},
		{"reporter", c.Agents.Reporter}, {"chat", c.Agents.Chat}} {
		if r.v != "" {
			if _, ok := c.Providers[r.v]; !ok {
				return fmt.Errorf("agents.%s %q is not a defined provider", r.k, r.v)
			}
		}
	}
	for pat, pol := range c.Agents.Approval {
		switch pol {
		case "allow", "ask", "deny":
		default:
			return fmt.Errorf("agents.approval %q: %q is not allow, ask or deny", pat, pol)
		}
	}
	for name, p := range c.Providers {
		for _, f := range p.Fallback {
			if _, ok := c.Providers[f]; !ok || f == name {
				return fmt.Errorf("provider %q: fallback %q is not another defined provider", name, f)
			}
		}
	}
	for i, r := range c.Agents.Rules {
		if r.Pattern == "" {
			return fmt.Errorf("agents.rules[%d]: no pattern", i)
		}
		switch r.Action {
		case "allow", "ask", "deny":
		default:
			return fmt.Errorf("agents.rules[%d] %q: action %q is not allow, ask or deny", i, r.Name, r.Action)
		}
		switch r.Target {
		case "", "tool", "input":
		default:
			return fmt.Errorf("agents.rules[%d] %q: target %q is not tool or input", i, r.Name, r.Target)
		}
		switch r.Match {
		case "", "glob", "contains":
		case "regex":
			if _, err := regexp.Compile(r.Pattern); err != nil {
				return fmt.Errorf("agents.rules[%d] %q: %w", i, r.Name, err)
			}
		default:
			return fmt.Errorf("agents.rules[%d] %q: match %q is not glob, contains or regex", i, r.Name, r.Match)
		}
		switch r.TimeoutAction {
		case "", "allow", "deny":
		default:
			return fmt.Errorf("agents.rules[%d] %q: timeout_action %q is not allow or deny", i, r.Name, r.TimeoutAction)
		}
	}
	switch c.Agents.ApprovalTimeoutAction {
	case "", "allow", "deny":
	default:
		return fmt.Errorf("agents.approval_timeout_action %q is not allow or deny", c.Agents.ApprovalTimeoutAction)
	}
	for i, ch := range c.Notify.Channels {
		switch ch.Kind {
		case "slack", "webhook", "teams":
		default:
			return fmt.Errorf("notify.channels[%d] %q: kind %q is not slack, webhook or teams", i, ch.Name, ch.Kind)
		}
		if ch.URL == "" && ch.URLEnv == "" {
			return fmt.Errorf("notify.channels[%d] %q: needs url or url_env", i, ch.Name)
		}
	}
	if c.Agents.Workers < 0 || c.Agents.Workers > 16 {
		return fmt.Errorf("agents.workers %d: want 1 to 16", c.Agents.Workers)
	}
	for name, s := range c.MCPServers {
		switch name {
		case "ash", "skill", "case":
			return fmt.Errorf("mcp server name %q is reserved for ASH's own tools", name)
		}
		if strings.Contains(name, "__") {
			return fmt.Errorf("mcp server name %q may not contain __", name)
		}
		switch s.Transport {
		case "", "streamable", "sse":
		default:
			return fmt.Errorf("mcp server %q: transport %q is not streamable or sse", name, s.Transport)
		}
		if (s.Command == "") == (s.URL == "") {
			return fmt.Errorf("mcp server %q needs exactly one of command or url", name)
		}
		if (len(s.Headers) > 0 || len(s.HeadersEnv) > 0) && s.URL == "" {
			return fmt.Errorf("mcp server %q: headers apply to a url server only (a command server takes env)", name)
		}
		if a := s.Auth; a != nil {
			switch {
			case s.URL == "":
				return fmt.Errorf("mcp server %q: auth applies to a url server only", name)
			case a.Type != "oauth":
				return fmt.Errorf("mcp server %q: auth type %q is not supported (want oauth)", name, a.Type)
			case a.ClientID == "":
				return fmt.Errorf("mcp server %q: oauth needs client_id (from the OAuth app registered for ASH)", name)
			case a.RedirectPort < 0 || a.RedirectPort > 65535:
				return fmt.Errorf("mcp server %q: redirect_port %d is not a port", name, a.RedirectPort)
			case a.ClientSecret != "" && a.ClientSecretEnv != "":
				return fmt.Errorf("mcp server %q: give client_secret or client_secret_env, not both", name)
			}
			if err := checkRedirect(a); err != nil {
				return fmt.Errorf("mcp server %q: %w", name, err)
			}
			switch a.TokenAuthMethod {
			case "", "none":
				if a.TokenAuthMethod == "none" && a.ClientSecret != "" {
					return fmt.Errorf("mcp server %q: token_auth_method none is a public client, which has no client_secret", name)
				}
			case "client_secret_basic", "client_secret_post":
				if a.ClientSecret == "" && a.ClientSecretEnv == "" {
					return fmt.Errorf("mcp server %q: token_auth_method %s needs client_secret or client_secret_env", name, a.TokenAuthMethod)
				}
			default:
				return fmt.Errorf("mcp server %q: token_auth_method %q: want client_secret_basic, client_secret_post or none", name, a.TokenAuthMethod)
			}
			for _, u := range []struct{ k, v string }{{"auth_url", a.AuthURL}, {"token_url", a.TokenURL}, {"revocation_url", a.RevocationURL}} {
				if u.v != "" && !strings.HasPrefix(u.v, "https://") && !strings.HasPrefix(u.v, "http://") {
					return fmt.Errorf("mcp server %q: %s %q is not a URL", name, u.k, u.v)
				}
			}
		}
	}
	return nil
}

// Provider resolves a provider by name, falling back to the configured
// default and then to a single defined provider.
func (c *Config) Provider(name string) (*Provider, error) {
	if len(c.Providers) == 0 {
		return nil, fmt.Errorf("no LLM providers configured; write %s (see `ashx config -example`)", Filename)
	}
	if name == "" {
		name = c.Default
	}
	if name == "" && len(c.Providers) == 1 {
		for _, p := range c.Providers {
			return p, nil
		}
	}
	if name == "" {
		return nil, fmt.Errorf("no provider chosen and no default set; try -provider %s",
			strings.Join(c.ProviderNames(), "|"))
	}
	p, ok := c.Providers[name]
	if !ok {
		return nil, fmt.Errorf("unknown provider %q (have: %s)", name, strings.Join(c.ProviderNames(), ", "))
	}
	return p, nil
}

// ProviderNames lists the configured providers in a stable order.
func (c *Config) ProviderNames() []string {
	out := make([]string, 0, len(c.Providers))
	for name := range c.Providers {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// ServerNames lists the configured MCP servers in a stable order.
func (c *Config) ServerNames() []string {
	out := make([]string, 0, len(c.MCPServers))
	for name := range c.MCPServers {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// APIKey reads the provider's key from the environment. The second result is
// false when no key was found, which is not always fatal: a local model
// server usually wants none.
func (p *Provider) APIKey() (string, bool) {
	for _, name := range p.keyEnvNames() {
		if v, ok := Lookup(name); ok {
			return v, true
		}
	}
	return "", false
}

// KeyEnv reports the environment variable the key is read from.
func (p *Provider) KeyEnv() string { return p.keyEnvNames()[0] }

func (p *Provider) keyEnvNames() []string {
	if p.APIKeyEnv != "" {
		return []string{p.APIKeyEnv}
	}
	switch p.Kind {
	case "anthropic":
		return []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"}
	default:
		return []string{"OPENAI_API_KEY"}
	}
}

// Example is a filled-in config to start from.
const Example = `{
  "default": "claude",
  "providers": {
    "claude": {
      "kind": "anthropic",
      "model": "claude-opus-5",
      "effort": "high",
      "thinking": "summarized"
    },
    "chatgpt": {
      "kind": "openai",
      "model": "gpt-5",
      "api_key_env": "OPENAI_API_KEY"
    },
    "local": {
      "kind": "openai",
      "model": "qwen2.5-coder",
      "base_url": "http://localhost:11434/v1"
    }
  },
  "mcpServers": {
    "tickets": {
      "url": "https://example.service-now.com/sncapps/mcp-server/mcp/<server>",
      "auth": {
        "type": "oauth",
        "client_id": "<client ID registered by the ServiceNow admin>",
        "token_auth_method": "none",
        "redirect_uri": "http://localhost:8765/callback",
        "auth_url": "https://example.service-now.com/oauth_auth.do",
        "token_url": "https://example.service-now.com/oauth_token.do",
        "revocation_url": "https://example.service-now.com/oauth_revoke.do"
      }
    },
    "tickets-confidential": {
      "url": "https://example.service-now.com/sncapps/mcp-server/mcp/<server>",
      "auth": {
        "type": "oauth",
        "client_id": "<client ID>",
        "client_secret_env": "SN_MCP_CLIENT_SECRET",
        "token_auth_method": "client_secret_basic"
      },
      "disabled": true
    },
    "tickets-by-key": {
      "url": "https://tickets.example.com/mcp",
      "headers": {"x-sn-apikey": "<api key>"},
      "disabled": true
    },
    "tickets-local": {
      "command": "/usr/local/bin/percona-tickets-mcp",
      "args": ["--read-only"],
      "env": {"PERCONA_TOKEN_FILE": "/home/me/.percona-token"},
      "disabled": true
    }
  },
  "ticket": {
    "tool": "tickets.get_ticket",
    "arg": "ticket_id"
  },
  "solve": {
    "provider": "claude",
    "allow_tools": true,
    "max_steps": 20,
    "brevity": "brief"
  }
}
`

// checkRedirect checks a redirect URI: absolute, with a path, and when it is
// a loopback one, plain http on an explicit port ASH can listen on.
func checkRedirect(a *MCPAuth) error {
	u, err := url.Parse(a.Redirect())
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("redirect_uri %q is not an absolute URL", a.Redirect())
	}
	if a.RedirectURI != "" && a.RedirectPort != 0 {
		return fmt.Errorf("give redirect_uri or redirect_port, not both")
	}
	if IsLoopback(u.Hostname()) && (u.Scheme != "http" || u.Port() == "") {
		return fmt.Errorf("redirect_uri %q: a local redirect is plain http with a port, e.g. http://localhost:8765/callback", a.Redirect())
	}
	return nil
}

// IsLoopback reports whether a redirect host is this machine.
func IsLoopback(host string) bool {
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// HTTPClient is a client through the proxy that applies -- the provider's,
// else the global one, else the environment's (HTTPS_PROXY) -- with an
// optional timeout and certificate check switched off.
func (c *Config) HTTPClient(proxy string, timeout time.Duration, insecure bool) (*http.Client, error) {
	if proxy == "" {
		proxy = c.Proxy
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	switch proxy {
	case "":
	case "direct":
		tr.Proxy = nil
	default:
		u, err := url.Parse(proxy)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("proxy %q is not a URL", proxy)
		}
		tr.Proxy = http.ProxyURL(u)
	}
	if insecure {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return &http.Client{Transport: tr, Timeout: timeout}, nil
}
