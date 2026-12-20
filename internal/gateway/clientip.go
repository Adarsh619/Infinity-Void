package gateway

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// ClientIP returns the address the rate limiter keys "ip" routes on.
//
// X-Forwarded-For is only believed when the direct peer is a trusted proxy;
// then the chain is walked right to left and the first untrusted hop wins
// (entries further left are client-controlled and may be forged). If every
// hop is trusted, the leftmost one is used; an unparsable entry stops the walk
// and the last trusted address is used.
func ClientIP(r *http.Request, trusted []netip.Prefix) string {
	peer, ok := parseRemote(r.RemoteAddr)
	if !ok {
		return r.RemoteAddr // not an IP (e.g. unix socket); still a stable key
	}
	if !isTrusted(peer, trusted) {
		return peer.String()
	}

	var hops []string
	for _, line := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(line, ",")...)
	}
	last := peer
	for i := len(hops) - 1; i >= 0; i-- {
		addr, ok := parseRemote(strings.TrimSpace(hops[i]))
		if !ok {
			break
		}
		if !isTrusted(addr, trusted) {
			return addr.String()
		}
		last = addr
	}
	return last.String()
}

func parseRemote(remote string) (netip.Addr, bool) {
	host := remote
	if h, _, err := net.SplitHostPort(remote); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	// Zones (fe80::1%eth0) would never match a prefix; host:port XFF entries
	// are split above.
	return addr.WithZone("").Unmap(), true
}

func isTrusted(addr netip.Addr, trusted []netip.Prefix) bool {
	for _, p := range trusted {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}
