package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ash/internal/config"
)

func write(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ash.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExampleParses(t *testing.T) {
	c, err := config.Load(write(t, config.Example))
	if err != nil {
		t.Fatalf("the example config must load: %v", err)
	}
	if got := len(c.Providers); got != 3 {
		t.Errorf("providers = %d, want 3", got)
	}
	if c.Default != "claude" {
		t.Errorf("default = %q", c.Default)
	}
	p, err := c.Provider("")
	if err != nil || p.Name != "claude" {
		t.Errorf("Provider(\"\") = %v, %v; want the default", p, err)
	}
	if _, err := c.Provider("nope"); err == nil {
		t.Error("an unknown provider must be an error")
	}
}

func TestMissingFileIsNotAnError(t *testing.T) {
	// Every command that does not talk to a model has to keep working on a
	// machine that has never configured one.
	c, err := config.Load(filepath.Join(t.TempDir(), "absent.json"))
	if err == nil {
		t.Fatal("an explicitly named missing file should be reported")
	}
	c, err = config.Load(filepath.Join(t.TempDir(), "nowhere", "ash.json"))
	if err == nil {
		t.Fatal("want an error for a named path that does not exist")
	}
	t.Setenv("ASH_CONFIG", filepath.Join(t.TempDir(), "absent.json"))
	if c, err = config.Load(""); err != nil {
		t.Fatalf("an absent config must be empty, not fatal: %v", err)
	}
	if len(c.Providers) != 0 || c.Path != "" {
		t.Errorf("want an empty config, got %+v", c)
	}
	if _, err := c.Provider(""); err == nil {
		t.Error("asking for a provider with none configured must explain itself")
	}
}

func TestRejectsMistakes(t *testing.T) {
	for name, body := range map[string]string{
		"unknown kind":      `{"providers":{"x":{"kind":"gemini","model":"m"}}}`,
		"no model":          `{"providers":{"x":{"kind":"openai"}}}`,
		"bad effort":        `{"providers":{"x":{"kind":"anthropic","model":"m","effort":"turbo"}}}`,
		"bad thinking":      `{"providers":{"x":{"kind":"anthropic","model":"m","thinking":"hard"}}}`,
		"default undefined": `{"default":"y","providers":{"x":{"kind":"openai","model":"m"}}}`,
		"solve undefined":   `{"providers":{"x":{"kind":"openai","model":"m"}},"solve":{"provider":"y"}}`,
		"server neither":    `{"mcpServers":{"s":{}}}`,
		"server both":       `{"mcpServers":{"s":{"command":"c","url":"http://x"}}}`,
		// A misspelled key silently doing nothing is the worst outcome for a
		// config file, so unknown fields are rejected outright.
		"typo": `{"provider":{"x":{"kind":"openai","model":"m"}}}`,
	} {
		if _, err := config.Load(write(t, body)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestKeyComesFromTheEnvironmentNotTheFile(t *testing.T) {
	c, err := config.Load(write(t, `{"providers":{
		"a":{"kind":"anthropic","model":"m"},
		"o":{"kind":"openai","model":"m","api_key_env":"MY_KEY"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("MY_KEY", "")
	if _, ok := c.Providers["a"].APIKey(); ok {
		t.Error("no key set, but one was reported")
	}
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "tok")
	if k, ok := c.Providers["a"].APIKey(); !ok || k != "tok" {
		t.Errorf("the anthropic fallback env var should be read: %q %v", k, ok)
	}
	if got := c.Providers["o"].KeyEnv(); got != "MY_KEY" {
		t.Errorf("KeyEnv = %q, want the configured name", got)
	}
	t.Setenv("MY_KEY", "sk-test")
	if k, _ := c.Providers["o"].APIKey(); k != "sk-test" {
		t.Errorf("key = %q", k)
	}
}

func TestSearchOrderPrefersTheWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, config.Filename)
	if err := os.WriteFile(local, []byte(`{"providers":{"local":{"kind":"openai","model":"m"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	other := write(t, `{"providers":{"env":{"kind":"openai","model":"m"}}}`)
	t.Setenv("ASH_CONFIG", other)
	t.Chdir(dir)

	c, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Providers["local"]; !ok {
		t.Errorf("./%s should win over $ASH_CONFIG; got %v", config.Filename, c.ProviderNames())
	}
	if !strings.HasSuffix(c.Path, config.Filename) {
		t.Errorf("path = %q", c.Path)
	}
}

func TestHeadersNeedAURLServer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ash.json")
	os.WriteFile(path, []byte(`{"mcpServers": {"tickets": {"command": "x", "headers": {"x-sn-apikey": "k"}}}}`), 0o600)
	if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), "url server only") {
		t.Errorf("headers on a command server: %v", err)
	}
}

func TestOAuthIsChecked(t *testing.T) {
	for _, tc := range []struct{ server, want string }{
		{`{"command": "x", "auth": {"type": "oauth", "client_id": "a"}}`, "url server only"},
		{`{"url": "https://x", "auth": {"type": "oauth"}}`, "client_id"},
		{`{"url": "https://x", "auth": {"type": "magic", "client_id": "a"}}`, "not supported"},
		{`{"url": "https://x", "auth": {"type": "oauth", "client_id": "a", "redirect_port": 70000}}`, "not a port"},
	} {
		path := filepath.Join(t.TempDir(), "ash.json")
		os.WriteFile(path, []byte(`{"mcpServers": {"tickets": `+tc.server+`}}`), 0o600)
		if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.server, err, tc.want)
		}
	}
}

func TestBrevityIsChecked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ash.json")
	os.WriteFile(path, []byte(`{"solve": {"brevity": "short"}}`), 0o600)
	if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), "brevity") {
		t.Errorf("unknown brevity: %v", err)
	}
}

// The OAuth settings are checked as the file loads, so a mistake shows up
// before a login is attempted.
func TestOAuthSettingsAreChecked(t *testing.T) {
	load := func(auth string) error {
		path := filepath.Join(t.TempDir(), "ash.json")
		os.WriteFile(path, []byte(`{"mcpServers": {"tickets": {"url": "https://sn.example.com/mcp", "auth": {"type": "oauth", "client_id": "ash"`+auth+`}}}}`), 0o600)
		_, err := config.Load(path)
		return err
	}
	for _, ok := range []string{
		``,
		`, "token_auth_method": "none", "redirect_uri": "http://localhost:8765/callback"`,
		`, "client_secret_env": "X", "token_auth_method": "client_secret_basic"`,
		`, "client_secret": "s", "token_auth_method": "client_secret_post"`,
		`, "redirect_uri": "https://callback.example.com/ash"`,
		`, "auth_url": "https://sn/oauth_auth.do", "token_url": "https://sn/oauth_token.do", "revocation_url": "https://sn/oauth_revoke.do"`,
	} {
		if err := load(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for bad, want := range map[string]string{
		`, "token_auth_method": "client_secret_jwt"`:                   "token_auth_method",
		`, "token_auth_method": "client_secret_basic"`:                 "needs client_secret",
		`, "token_auth_method": "none", "client_secret": "s"`:          "public client",
		`, "client_secret": "s", "client_secret_env": "X"`:             "not both",
		`, "redirect_uri": "http://localhost/callback"`:                "with a port",
		`, "redirect_uri": "/callback"`:                                "absolute",
		`, "redirect_uri": "http://localhost:1/c", "redirect_port": 2`: "not both",
		`, "revocation_url": "oauth_revoke.do"`:                        "revocation_url",
	} {
		if err := load(bad); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error about %q", bad, err, want)
		}
	}
}

func TestSecretsFromTheEnvironment(t *testing.T) {
	t.Setenv("ASH_TEST_SECRET", "from-env")
	t.Setenv("ASH_TEST_KEY", "key-from-env")
	a := &config.MCPAuth{ClientSecretEnv: "ASH_TEST_SECRET"}
	if a.Secret() != "from-env" {
		t.Errorf("secret %q", a.Secret())
	}
	if a.Redirect() != "http://localhost:8765/callback" {
		t.Errorf("default redirect %q", a.Redirect())
	}
	s := &config.MCPServer{Headers: map[string]string{"a": "1"}, HeadersEnv: map[string]string{"x-sn-apikey": "ASH_TEST_KEY"}}
	if h := s.HeaderValues(); h["a"] != "1" || h["x-sn-apikey"] != "key-from-env" {
		t.Errorf("headers %v", h)
	}
}
