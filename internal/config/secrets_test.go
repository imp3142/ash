package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "secrets.json")
	t.Setenv("ASH_SECRETS", path)
	t.Setenv("ASH_TEST_KEY", "")
	if _, ok := Lookup("ASH_TEST_KEY"); ok {
		t.Fatal("found a secret never stored")
	}
	if err := SetSecret("ASH_TEST_KEY", "stored-value"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("secrets file: %v %v", fi, err)
	}
	p := &Provider{Kind: "anthropic", APIKeyEnv: "ASH_TEST_KEY"}
	if v, ok := p.APIKey(); !ok || v != "stored-value" || SecretSource("ASH_TEST_KEY") != "stored" {
		t.Fatalf("stored key: %q %v", v, ok)
	}
	t.Setenv("ASH_TEST_KEY", "from-env")
	if v, _ := p.APIKey(); v != "from-env" || SecretSource("ASH_TEST_KEY") != "env" {
		t.Fatalf("the environment did not win: %q", v)
	}
	names, _ := StoredSecrets()
	if len(names) != 1 || names[0] != "ASH_TEST_KEY" {
		t.Fatalf("names %v", names)
	}
	if err := SetSecret("ASH_TEST_KEY", ""); err != nil {
		t.Fatal(err)
	}
	if names, _ := StoredSecrets(); len(names) != 0 {
		t.Fatalf("not removed: %v", names)
	}
	if SetSecret("bad name", "x") == nil {
		t.Fatal("accepted a bad name")
	}
}
