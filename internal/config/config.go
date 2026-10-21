// Package config reads ash.json: the LLM providers ASH may talk to, the MCP
// servers it may call, and the bindings that tell it which MCP tool fetches a
// ticket.
//
// Credentials are deliberately not part of this file. A provider names the
// environment variable its key lives in, so the config can be committed to a
// repository and shared across a team without anyone's key travelling with it.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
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
	// Headers are sent with every request to a URL server: an API key
	// ("x-sn-apikey"), or whatever a gateway asks for.
	Headers map[string]string `json:"headers,omitempty"`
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
// servers want it: an OAuth app registered on the server's side (client ID
// and secret), a person logging in once in the browser (authorisation code
// with PKCE, via `ashx mcp login`), and a refresh token kept on this machine
// that ASH renews access tokens with from then on.
type MCPAuth struct {
	// Type is "oauth".
	Type         string `json:"type"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret,omitempty"`
	// RedirectPort is the local port the login waits on for the browser to
	// come back, http://127.0.0.1:<port>/callback. The OAuth app must allow
	// exactly that redirect URI. Default 8765.
	RedirectPort int      `json:"redirect_port,omitempty"`
	Scopes       []string `json:"scopes,omitempty"`
	// AuthURL and TokenURL are the authorisation and token endpoints; empty
	// discovers them from the server (RFC 9728 and RFC 8414).
	AuthURL  string `json:"auth_url,omitempty"`
	TokenURL string `json:"token_url,omitempty"`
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
	for name, s := range c.MCPServers {
		if (s.Command == "") == (s.URL == "") {
			return fmt.Errorf("mcp server %q needs exactly one of command or url", name)
		}
		if len(s.Headers) > 0 && s.URL == "" {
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
		if v := os.Getenv(name); v != "" {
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
        "client_id": "<OAuth app client ID>",
        "client_secret": "<OAuth app client secret>"
      }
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
