package keystore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var (
	hashA = strings.Repeat("a", 64)
	hashR = strings.Repeat("b", 64)
)

func write(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "keys.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const valid = `
keys:
  - id: a
    tenant: t
    hash: ` + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + `
  - id: r
    tenant: t
    hash: ` + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" + `
    revoked: true
`

func TestLoadAndLookup(t *testing.T) {
	s, err := Load(write(t, valid))
	if err != nil {
		t.Fatal(err)
	}
	if k, ok := s.Lookup(hashA); !ok || k != (Key{ID: "a", Tenant: "t"}) {
		t.Fatalf("Lookup(active) = %+v, %v", k, ok)
	}
	if _, ok := s.Lookup(hashR); ok {
		t.Fatal("revoked key must not be found")
	}
	if _, ok := s.Lookup(strings.Repeat("0", 64)); ok {
		t.Fatal("unknown hash found")
	}
}

func TestLoadRejects(t *testing.T) {
	entry := func(id, tenant, hash string) string {
		return "  - id: " + id + "\n    tenant: " + tenant + "\n    hash: " + hash + "\n"
	}
	cases := map[string]string{
		"empty keys":       "keys: []\n",
		"duplicate id":     "keys:\n" + entry("a", "t", hashA) + entry("a", "t", hashR),
		"duplicate hash":   "keys:\n" + entry("a", "t", hashA) + entry("b", "t", hashA),
		"uppercase hex":    "keys:\n" + entry("a", "t", strings.Repeat("A", 64)),
		"63-char hash":     "keys:\n" + entry("a", "t", strings.Repeat("a", 63)),
		"id with space":    "keys:\n" + entry(`"a b"`, "t", hashA),
		"tenant too long":  "keys:\n" + entry("a", strings.Repeat("t", 65), hashA),
		"empty tenant":     "keys:\n" + entry("a", `""`, hashA),
		"unknown field":    "keys:\n" + entry("a", "t", hashA) + "    owner: bob\n",
		"second document":  "keys:\n" + entry("a", "t", hashA) + "---\nkeys: []\n",
		"not yaml mapping": "- just a list\n",
	}
	for name, yml := range cases {
		if _, err := Load(write(t, yml)); err == nil {
			t.Errorf("%s: Load() = nil error, want error", name)
		}
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("missing file: want error")
	}
}

func TestValidName(t *testing.T) {
	for _, ok := range []string{"a", "partner-acme_1", strings.Repeat("x", 64)} {
		if !ValidName(ok) {
			t.Errorf("ValidName(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "a b", "a:b", "a}", strings.Repeat("x", 65), "é"} {
		if ValidName(bad) {
			t.Errorf("ValidName(%q) = true", bad)
		}
	}
}

func TestLoadEmptyFile(t *testing.T) {
	_, err := Load(write(t, ""))
	if err == nil || !strings.Contains(err.Error(), "no keys") {
		t.Fatalf("empty file: err = %v, want \"no keys\"", err)
	}
}
