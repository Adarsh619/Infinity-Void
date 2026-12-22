package rls

import "testing"

// FuzzMatch checks every match against the config path of the limit it
// returned: same depth, and each entry fits its node.
func FuzzMatch(f *testing.F) {
	f.Add(uint8(1), "remote_address", "10.0.0.1", "", "", "", "")
	f.Add(uint8(1), "generic_key", "partner", "", "", "", "")
	f.Add(uint8(2), "generic_key", "partner", "path", "/x", "", "")
	f.Add(uint8(3), "generic_key", "partner", "path", "/x", "extra", "1")
	c, err := Load(example)
	if err != nil {
		f.Fatal(err)
	}
	paths := map[*Limit][]*Node{}
	var walk func(nodes, above []*Node)
	walk = func(nodes, above []*Node) {
		for _, n := range nodes {
			p := append(above[:len(above):len(above)], n)
			if n.Limit != nil {
				paths[n.Limit] = p
			}
			walk(n.Children, p)
		}
	}
	walk(c.Domains["edge"], nil)

	f.Fuzz(func(t *testing.T, count uint8, k1, v1, k2, v2, k3, v3 string) {
		entries := []Entry{{k1, v1}, {k2, v2}, {k3, v3}}[:count%4]
		l := c.Match("edge", entries)
		if l == nil {
			return
		}
		path := paths[l]
		if len(path) != len(entries) {
			t.Fatalf("%v matched a limit at depth %d", entries, len(path))
		}
		for i, n := range path {
			if n.Key != entries[i].Key || (n.Value != "" && n.Value != entries[i].Value) {
				t.Fatalf("entry %v matched node %s=%s", entries[i], n.Key, n.Value)
			}
		}
	})
}
