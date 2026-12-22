package rls

import (
	"strings"
	"testing"

	"github.com/Adarsh619/infinity-void/internal/keyhash"
)

// matched names the policy Match picked, or "" for no match.
func matched(c *Config, domain string, entries ...Entry) string {
	if l := c.Match(domain, entries); l != nil {
		return l.Policy.Name
	}
	return ""
}

func TestMatchExactBeatsKeyOnly(t *testing.T) {
	const anyIP, oneIP = "{key: ip, " + limit + "}", "{key: ip, value: 10.0.0.1, " + limit + "}"
	for _, list := range []string{anyIP + ", " + oneIP, oneIP + ", " + anyIP} { // config order must not matter
		c := mustLoad(t, write(t, descriptors(list)))
		if got := matched(c, "d", Entry{"ip", "10.0.0.1"}); got != "rls.d.ip_10.0.0.1" {
			t.Errorf("exact value: got %q", got)
		}
		for _, v := range []string{"10.0.0.2", ""} {
			if got := matched(c, "d", Entry{"ip", v}); got != "rls.d.ip" {
				t.Errorf("value %q: got %q, want the key-only limit", v, got)
			}
		}
	}
}

func TestMatchNested(t *testing.T) {
	c := mustLoad(t, example)
	if got := matched(c, "edge", Entry{"generic_key", "partner"}); got != "rls.partner" {
		t.Errorf("parent: got %q", got)
	}
	l := c.Match("edge", []Entry{{"generic_key", "partner"}, {"path", "/x"}})
	if l == nil || l.Policy.Name != "rls.edge.generic_key_partner.path" || !l.Policy.Shadow {
		t.Errorf("nested: got %+v", l)
	}
}

func TestMatchDepthMustEqual(t *testing.T) {
	c := mustLoad(t, example)
	for name, entries := range map[string][]Entry{
		"no entries":             nil,
		"deeper than the config": {{"generic_key", "partner"}, {"path", "/x"}, {"extra", "1"}},
		"wrong value":            {{"generic_key", "other"}},
		"child without parent":   {{"path", "/x"}},
		"wrong order":            {{"path", "/x"}, {"generic_key", "partner"}},
		"unmatched second entry": {{"generic_key", "partner"}, {"other", "1"}},
	} {
		if got := matched(c, "edge", entries...); got != "" {
			t.Errorf("%s: got %q, want no match", name, got)
		}
	}
}

// The most specific child is final: no backtracking into its key-only sibling.
func TestMatchDoesNotBacktrack(t *testing.T) {
	c := mustLoad(t, write(t, descriptors(
		"{key: a, value: x, "+limit+"}, {key: a, descriptors: [{key: b, "+limit+"}]}")))
	if got := matched(c, "d", Entry{"a", "x"}, Entry{"b", "1"}); got != "" {
		t.Errorf("got %q, want no match", got)
	}
	if got := matched(c, "d", Entry{"a", "y"}, Entry{"b", "1"}); got != "rls.d.a.b" {
		t.Errorf("key-only path: got %q", got)
	}
}

func TestMatchUnknownDomain(t *testing.T) {
	if got := matched(mustLoad(t, example), "nope", Entry{"remote_address", "10.0.0.1"}); got != "" {
		t.Errorf("got %q, want no match", got)
	}
}

func TestMatchNoLimitNode(t *testing.T) {
	c := mustLoad(t, write(t, descriptors("{key: a, descriptors: [{key: b, "+limit+"}]}")))
	if got := matched(c, "d", Entry{"a", "1"}); got != "" {
		t.Errorf("got %q, want no match", got)
	}
}

// A limited parent's limit must not leak to a child that has none.
func TestMatchParentLimitNotInherited(t *testing.T) {
	c := mustLoad(t, write(t, descriptors("{key: a, "+limit+", descriptors: [{key: b, descriptors: [{key: c, "+limit+"}]}]}")))
	if got := matched(c, "d", Entry{"a", "1"}, Entry{"b", "1"}); got != "" {
		t.Errorf("got %q, want no match", got)
	}
}

func TestMatchUnlimited(t *testing.T) {
	c := mustLoad(t, write(t, descriptors("{key: a, rate_limit: {unlimited: true}}")))
	if l := c.Match("d", []Entry{{"a", "1"}}); l == nil || !l.Unlimited {
		t.Errorf("got %+v, want the unlimited limit", l)
	}
}

func TestBucketKey(t *testing.T) {
	h, err := keyhash.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	base := []Entry{{"ip", "10.0.0.1"}, {"path", "/x"}}
	key := BucketKey(h, "d", base)
	// Pinned: changing the format would reset every live bucket.
	if key != h.Sum("1:d2:ip8:10.0.0.14:path2:/x") {
		t.Fatal("bucket key format changed")
	}
	if len(key) != 64 || strings.Contains(key, "10.0.0.1") {
		t.Fatalf("key = %q, want a bare 64-char hash", key)
	}
	seen := map[string]string{key: "base"}
	for name, k := range map[string]string{
		"domain":         BucketKey(h, "e", base),
		"first key":      BucketKey(h, "d", []Entry{{"ip2", "10.0.0.1"}, {"path", "/x"}}),
		"first value":    BucketKey(h, "d", []Entry{{"ip", "10.0.0.2"}, {"path", "/x"}}),
		"second value":   BucketKey(h, "d", []Entry{{"ip", "10.0.0.1"}, {"path", "/y"}}),
		"order":          BucketKey(h, "d", []Entry{{"path", "/x"}, {"ip", "10.0.0.1"}}),
		"fewer entries":  BucketKey(h, "d", base[:1]),
		"shifted split":  BucketKey(h, "d", []Entry{{"i", "p10.0.0.1"}, {"path", "/x"}}),
		"split by NUL":   BucketKey(h, "d", []Entry{{"ip", "10.0.0.1\x00path\x00/x"}}),
		"split by count": BucketKey(h, "d", []Entry{{"ip", "10.0.0.14:path2:/x"}}),
		"empty last val": BucketKey(h, "d", []Entry{{"ip", "10.0.0.1"}, {"path", ""}}),
	} {
		if other, dup := seen[k]; dup {
			t.Errorf("%s has the same key as %s", name, other)
		}
		seen[k] = name
	}
}
