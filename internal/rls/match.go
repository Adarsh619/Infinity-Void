package rls

import (
	"strings"

	"github.com/Adarsh619/infinity-void/internal/keyhash"
)

// Entry is one key/value pair of a request descriptor.
type Entry struct{ Key, Value string }

// Match returns the limit for a request descriptor, or nil if none applies.
// Every entry must match one level of the tree, and the last one must land on
// a node with a limit: a parent's limit never applies to a deeper request.
// Check Unlimited before using the limit's Policy, which is then zero.
func (c *Config) Match(domain string, entries []Entry) *Limit {
	nodes := c.Domains[domain]
	var l *Limit
	for _, e := range entries {
		n := pick(nodes, e)
		if n == nil {
			return nil
		}
		l, nodes = n.Limit, n.Children
	}
	return l
}

// pick prefers the node with e's exact value over the key-only one.
func pick(nodes []*Node, e Entry) *Node {
	var anyValue *Node
	for _, n := range nodes {
		if n.Key != e.Key {
			continue
		}
		switch n.Value {
		case "":
			anyValue = n
		case e.Value:
			return n
		}
	}
	return anyValue
}

// BucketKey hashes a request descriptor into its bucket key; values are often
// IPs or user ids. Callers must reject NUL in keys and values, or two descriptors
// could join to the same string (config domains cannot contain NUL).
func BucketKey(h *keyhash.Hasher, domain string, entries []Entry) string {
	parts := []string{domain}
	for _, e := range entries {
		parts = append(parts, e.Key, e.Value)
	}
	return h.Sum(strings.Join(parts, "\x00"))
}
