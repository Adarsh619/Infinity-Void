package gateway

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func req(remote string, xff ...string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = remote
	for _, v := range xff {
		r.Header.Add("X-Forwarded-For", v)
	}
	return r
}

func TestClientIPIgnoresSpoofedXFF(t *testing.T) {
	if got := ClientIP(req("203.0.113.9:1234", "1.2.3.4"), nil); got != "203.0.113.9" {
		t.Fatalf("got %q, want 203.0.113.9 (XFF from untrusted peer ignored)", got)
	}
}

func TestClientIPTrustedXFF(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	if got := ClientIP(req("10.0.0.2:5000", "1.2.3.4, 10.0.0.5"), trusted); got != "1.2.3.4" {
		t.Fatalf("got %q, want 1.2.3.4 (rightmost untrusted)", got)
	}
}

func TestClientIPCases(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	cases := []struct {
		name   string
		remote string
		xff    []string
		want   string
	}{
		// A client prepends a fake entry; the rightmost untrusted hop wins.
		{"spoof behind trusted proxy", "10.0.0.2:1", []string{"6.6.6.6, 1.2.3.4"}, "1.2.3.4"},
		{"multiple XFF header lines", "10.0.0.2:1", []string{"1.2.3.4", "10.0.0.7"}, "1.2.3.4"},
		{"trusted peer, no XFF", "10.0.0.2:1", nil, "10.0.0.2"},
		{"all hops trusted", "10.0.0.2:1", []string{"10.0.0.9"}, "10.0.0.9"},
		{"garbage XFF entry", "10.0.0.2:1", []string{"not-an-ip"}, "10.0.0.2"},
		{"IPv6 peer", "[2001:db8::1]:443", nil, "2001:db8::1"},
		{"IPv4-mapped IPv6 normalised", "[::ffff:203.0.113.9]:1", nil, "203.0.113.9"},
		{"RemoteAddr without port", "203.0.113.9", nil, "203.0.113.9"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClientIP(req(tc.remote, tc.xff...), trusted); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
