package rls

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	rlsv3 "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/mem"
	"google.golang.org/protobuf/proto"
)

// FuzzLenientCodec: any bytes either fail to decode or give valid UTF-8, and
// whatever Go's own decoder accepts comes out the same.
func FuzzLenientCodec(f *testing.F) {
	for _, v := range []string{"v", "", "a\xff\xfeb", "a\x00b"} {
		raw, err := envoyCodec{}.Marshal(request(desc("k", v), desc("k", "x", "k2", v)))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(raw)
	}
	codec := lenientCodec{encoding.GetCodecV2("proto")}
	f.Fuzz(func(t *testing.T, raw []byte) {
		var strict, lenient rlsv3.RateLimitRequest
		strictErr := proto.Unmarshal(raw, &strict)
		err := codec.Unmarshal(mem.BufferSlice{mem.SliceBuffer(raw)}, &lenient)
		if strictErr == nil && (err != nil || !proto.Equal(&strict, &lenient)) {
			t.Fatalf("valid message changed: %v", err)
		}
		if err != nil {
			return
		}
		if _, err := proto.Marshal(&lenient); err != nil { // refuses invalid UTF-8
			t.Fatal(err)
		}
	})
}

// FuzzRLSConfigLoad: whatever loads has a domain, and every limit is either
// unlimited or a valid policy in the "rls." namespace that is used only once.
func FuzzRLSConfigLoad(f *testing.F) {
	for _, p := range []string{example, "../../deploy/compose/ratelimitd.yaml"} {
		raw, err := os.ReadFile(p)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		p := filepath.Join(t.TempDir(), "ratelimitd.yaml")
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(p)
		if err != nil {
			return
		}
		if len(c.Domains) == 0 {
			t.Fatal("loaded a config with no domains")
		}
		seen := map[string]bool{}
		var walk func([]*Node)
		walk = func(nodes []*Node) {
			for _, n := range nodes {
				if l := n.Limit; l != nil && !l.Unlimited {
					if err := l.Policy.Validate(); err != nil || !strings.HasPrefix(l.Policy.Name, "rls.") || seen[l.Policy.Name] {
						t.Fatalf("bad or repeated policy %+v: %v", l.Policy, err)
					}
					seen[l.Policy.Name] = true
				}
				walk(n.Children)
			}
		}
		for _, nodes := range c.Domains {
			walk(nodes)
		}
	})
}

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
