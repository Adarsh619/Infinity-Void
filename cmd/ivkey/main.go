// Command ivkey mints API keys for the Infinity Void gateway.
//
//	IV_KEY_PEPPER=... ivkey new -id partner-acme-1 -tenant acme
//
// It prints the key once and the keys.yaml entry (hash only) to paste.
package main

import (
	"crypto/rand"
	"flag"
	"fmt"
	"os"

	"github.com/Adarsh619/infinity-void/internal/keyhash"
	"github.com/Adarsh619/infinity-void/internal/keystore"
)

func main() {
	if len(os.Args) < 2 || os.Args[1] != "new" {
		fmt.Fprintln(os.Stderr, "usage: ivkey new -id <id> -tenant <tenant>   (needs IV_KEY_PEPPER)")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("new", flag.ExitOnError)
	id := fs.String("id", "", "key id, [A-Za-z0-9_-]{1,64}")
	tenant := fs.String("tenant", "", "tenant, [A-Za-z0-9_-]{1,64}")
	_ = fs.Parse(os.Args[2:]) // ExitOnError: never returns an error

	h, err := keyhash.FromEnv()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ivkey:", err)
		os.Exit(1)
	}
	key, entry, err := newEntry(h, *id, *tenant)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ivkey:", err)
		os.Exit(1)
	}
	fmt.Printf("API key (shown once): %s\n\nAdd to keys.yaml:\n%s", key, entry)
}

// newEntry mints a random 128-bit key and returns it with its keys.yaml entry.
func newEntry(h *keyhash.Hasher, id, tenant string) (key, yamlEntry string, err error) {
	if !keystore.ValidName(id) || !keystore.ValidName(tenant) {
		return "", "", fmt.Errorf("id and tenant must match [A-Za-z0-9_-]{1,64}")
	}
	key = rand.Text() // 26 base32 chars = 128 bits from crypto/rand
	// Quoted: names like "null" or "-" are valid but mean something else in YAML.
	return key, fmt.Sprintf("  - id: %q\n    tenant: %q\n    hash: %s\n", id, tenant, h.Sum(key)), nil
}
