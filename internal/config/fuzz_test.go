package config

import (
	"os"
	"path/filepath"
	"testing"
)

func FuzzConfigLoad(f *testing.F) {
	if raw, err := os.ReadFile(sample); err == nil {
		f.Add(raw)
	}
	f.Add([]byte("valkey_addr: v:6379\nroutes:\n" + validRoute))
	f.Add([]byte(authRoutes))
	f.Fuzz(func(t *testing.T, raw []byte) {
		p := filepath.Join(t.TempDir(), "gateway.yaml")
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(p)
		if err == nil && len(c.Routes) == 0 {
			t.Fatal("loaded a config with no routes")
		}
	})
}
