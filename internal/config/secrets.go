package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
)

// Secrets are values ash.json refers to by environment-variable name -- an
// LLM key (api_key_env), an MCP header (headers_env), an OAuth client secret
// (client_secret_env) -- stored by ASH for people who set things up in the
// browser rather than in their shell.
//
// They live apart from ash.json, in ~/.config/ash/secrets.json (or
// $ASH_SECRETS), readable only by their owner, so ash.json can still be
// committed and shared. The environment always wins: a variable set in the
// shell is used before a stored value of the same name.

var secretsMu sync.Mutex

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidSecretName reports whether name can name a secret: the name of an
// environment variable.
func ValidSecretName(name string) bool { return envName.MatchString(name) }

// SecretsPath is where stored secrets are kept.
func SecretsPath() string {
	if p := os.Getenv("ASH_SECRETS"); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".ash-secrets.json"
	}
	return filepath.Join(home, ".config", "ash", "secrets.json")
}

func readSecrets() (map[string]string, error) {
	b, err := os.ReadFile(SecretsPath())
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", SecretsPath(), err)
	}
	return m, nil
}

// Lookup reads a value by environment-variable name: the environment first,
// then the stored secrets.
func Lookup(name string) (string, bool) {
	if name == "" {
		return "", false
	}
	if v := os.Getenv(name); v != "" {
		return v, true
	}
	secretsMu.Lock()
	defer secretsMu.Unlock()
	m, err := readSecrets()
	if err != nil {
		return "", false
	}
	v, ok := m[name]
	return v, ok && v != ""
}

// SecretSource says where a name's value would come from: "env", "stored"
// or "" when it has none.
func SecretSource(name string) string {
	if name == "" {
		return ""
	}
	if os.Getenv(name) != "" {
		return "env"
	}
	secretsMu.Lock()
	defer secretsMu.Unlock()
	if m, err := readSecrets(); err == nil && m[name] != "" {
		return "stored"
	}
	return ""
}

// StoredSecrets lists the names of the stored secrets, never their values.
func StoredSecrets() ([]string, error) {
	secretsMu.Lock()
	defer secretsMu.Unlock()
	m, err := readSecrets()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

// SetSecret stores a value under a name; an empty value removes it.
func SetSecret(name, value string) error {
	if !ValidSecretName(name) {
		return fmt.Errorf("%q is not an environment-variable name", name)
	}
	secretsMu.Lock()
	defer secretsMu.Unlock()
	m, err := readSecrets()
	if err != nil {
		return err
	}
	if value == "" {
		delete(m, name)
	} else {
		m[name] = value
	}
	path := SecretsPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".secrets-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
