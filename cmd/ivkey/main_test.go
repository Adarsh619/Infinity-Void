package main

import (
	"strings"
	"testing"

	"github.com/Adarsh619/infinity-void/internal/keyhash"
)

func TestNewEntry(t *testing.T) {
	h, err := keyhash.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	key, entry, err := newEntry(h, "partner-1", "acme")
	if err != nil {
		t.Fatal(err)
	}
	if len(key) < 26 {
		t.Fatalf("key %q too short (want >= 26 chars, 128 bits)", key)
	}
	for _, want := range []string{"id: partner-1", "tenant: acme", "hash: " + h.Sum(key)} {
		if !strings.Contains(entry, want) {
			t.Errorf("entry missing %q:\n%s", want, entry)
		}
	}
	if strings.Contains(entry, key) {
		t.Fatal("YAML entry must not contain the plaintext key")
	}

	key2, _, _ := newEntry(h, "partner-2", "acme")
	if key2 == key {
		t.Fatal("two calls gave the same key")
	}
	if _, _, err := newEntry(h, "bad id", "acme"); err == nil {
		t.Fatal(`id "bad id": want error`)
	}
	if _, _, err := newEntry(h, "ok", "bad:tenant"); err == nil {
		t.Fatal(`tenant "bad:tenant": want error`)
	}
}
