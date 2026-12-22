package keystore

import (
	"os"
	"path/filepath"
	"testing"
)

func FuzzKeystoreLoad(f *testing.F) {
	if raw, err := os.ReadFile("../../deploy/compose/keys.dev.yaml"); err == nil {
		f.Add(raw)
	}
	f.Add([]byte("keys:\n  - {id: k1, tenant: t, hash: " + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef}\n"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		p := filepath.Join(t.TempDir(), "keys.yaml")
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := Load(p)
		if err != nil {
			return
		}
		for _, k := range s.byHash {
			if !ValidName(k.ID) || !ValidName(k.Tenant) {
				t.Fatalf("loaded invalid id/tenant %q/%q", k.ID, k.Tenant)
			}
		}
	})
}
