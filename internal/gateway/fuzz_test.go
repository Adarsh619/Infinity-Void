package gateway

import (
	"net"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func FuzzClientIP(f *testing.F) {
	f.Add("10.0.0.2:1", "6.6.6.6, 1.2.3.4")
	f.Add("203.0.113.9:1234", "1.2.3.4")
	f.Add("[fe80::1%eth0]:443", "1.2.3.4:5678")
	f.Add("unix", "")
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fe80::/10")}
	f.Fuzz(func(t *testing.T, remote, xff string) {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		r.Header.Set("X-Forwarded-For", xff)
		got := ClientIP(r, trusted)
		// Independent oracle: normalise the peer and every XFF entry here
		// rather than through parseRemote.
		peer, ok := normalise(remote)
		hops := map[string]bool{}
		for _, e := range strings.Split(xff, ",") {
			if a, ok := normalise(strings.TrimSpace(e)); ok {
				hops[a.String()] = true
			}
		}
		trustedPeer := false
		for _, p := range trusted {
			trustedPeer = trustedPeer || (ok && p.Contains(peer))
		}
		switch {
		case !ok:
			if got != remote {
				t.Fatalf("non-IP peer %q: got %q, want it unchanged", remote, got)
			}
		case !trustedPeer:
			if got != peer.String() {
				t.Fatalf("untrusted peer %q, XFF %q: got %q, want %q (XFF ignored)", remote, xff, got, peer)
			}
		default:
			if got != peer.String() && !hops[got] {
				t.Fatalf("trusted peer %q, XFF %q: got %q, neither the peer nor an XFF entry", remote, xff, got)
			}
		}
	})
}

func normalise(s string) (netip.Addr, bool) {
	if h, _, err := net.SplitHostPort(s); err == nil {
		s = h
	}
	a, err := netip.ParseAddr(s)
	return a.WithZone("").Unmap(), err == nil
}

func FuzzCanonical(f *testing.F) {
	for _, s := range []string{"/", "/api", "/api/", "/api/./x", "/a//b", "/../x", ""} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		if !canonical(p) {
			return
		}
		// Independent of path.Clean: no ".", ".." or empty segment, except an
		// empty last one (a trailing slash).
		segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
		for i, s := range segs {
			if s == "." || s == ".." || (s == "" && i != len(segs)-1) {
				t.Fatalf("canonical(%q) but segment %d is %q", p, i, s)
			}
		}
	})
}
