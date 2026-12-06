// Package realip finds the address a request really came from when the
// service runs behind a reverse proxy, without letting the client choose it.
//
// Rate limiting keys anonymous requests on that address, so whoever can set it
// can give each request a fresh budget. A forwarding header is just a request
// header: anyone can send one. So the header counts only when the connection
// itself comes from a proxy the operator listed as trusted, and even then only
// the part of it those proxies wrote.
package realip

import (
	"fmt"
	"net/http"
	"net/netip"
	"strings"
)

// ParseTrusted reads a list of trusted proxies: IP addresses and CIDR
// prefixes, separated by commas, e.g. "10.42.0.0/16, 192.0.2.7". Empty
// entries are dropped, and an empty list trusts nobody.
//
// A prefix of length zero is refused: trusting every address would let every
// client pick the address it is rate limited under.
func ParseTrusted(raw string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		var prefix netip.Prefix
		if strings.Contains(entry, "/") {
			p, err := netip.ParsePrefix(entry)
			if err != nil {
				return nil, fmt.Errorf("%q is not an IP address or CIDR prefix", entry)
			}
			prefix = p.Masked()
		} else {
			addr, err := netip.ParseAddr(entry)
			if err != nil {
				return nil, fmt.Errorf("%q is not an IP address or CIDR prefix", entry)
			}
			addr = addr.Unmap().WithZone("")
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
		if prefix.Bits() == 0 {
			return nil, fmt.Errorf("%q trusts every address; list the proxies' own addresses instead", entry)
		}
		out = append(out, prefix)
	}
	return out, nil
}

// Middleware sets r.RemoteAddr to the client's address, as the bare IP, when
// the request arrived through one or more trusted proxies, so that everything
// after it - the rate limiter, the request log - sees the client rather than
// the proxy. Otherwise r.RemoteAddr is left as the connection's address.
//
// Only X-Forwarded-For is read, and from the right: each proxy appends the
// address it received the request from, so the entries a trusted proxy wrote
// are at the end, and anything before them is whatever the client sent. The
// client is the rightmost address that is not itself a trusted proxy.
// X-Real-IP and True-Client-IP are ignored. A proxy that does not strip them
// passes a client's own values straight through; Traefik, which K3s ships,
// does that with True-Client-IP.
//
// With no trusted proxies every forwarding header is ignored, which is right
// for a service that clients reach directly.
func Middleware(trusted []netip.Prefix) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if client, ok := clientAddr(r, trusted); ok {
				r.RemoteAddr = client.String()
			}
			next.ServeHTTP(w, r)
		})
	}
}

// clientAddr is the address Middleware puts in r.RemoteAddr, and false when it
// leaves r.RemoteAddr as it is.
func clientAddr(r *http.Request, trusted []netip.Prefix) (netip.Addr, bool) {
	if len(trusted) == 0 {
		return netip.Addr{}, false
	}
	peer, ok := parseAddr(r.RemoteAddr)
	if !ok || !isTrusted(peer, trusted) {
		return netip.Addr{}, false
	}

	var hops []string
	for _, header := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(header, ",")...)
	}
	// Walk back from the proxy that connected to us. Each address a trusted
	// proxy reports is believed; the first one that is not a trusted proxy is
	// the client. An entry that is not an address at all was not written by a
	// trusted proxy, so the walk stops at the last address one vouched for:
	// a proxy's own address, shared by everyone behind it, which errs towards
	// limiting too much rather than letting a client pick its own key.
	client := peer
	for i := len(hops) - 1; i >= 0; i-- {
		hop, ok := parseAddr(hops[i])
		if !ok {
			break
		}
		client = hop
		if !isTrusted(hop, trusted) {
			break
		}
	}
	return client, true
}

// parseAddr reads an address as a request carries it: "host:port" in
// RemoteAddr, and in X-Forwarded-For usually a bare IP, sometimes with a port.
func parseAddr(s string) (netip.Addr, bool) {
	s = strings.TrimSpace(s)
	addr, err := netip.ParseAddr(s)
	if err != nil {
		addrPort, err := netip.ParseAddrPort(s)
		if err != nil {
			return netip.Addr{}, false
		}
		addr = addrPort.Addr()
	}
	// An IPv4 client of a dual-stack listener can appear as ::ffff:a.b.c.d,
	// which an IPv4 prefix would not otherwise contain; and a zone names a
	// local interface, not a different host.
	return addr.Unmap().WithZone(""), true
}

func isTrusted(addr netip.Addr, trusted []netip.Prefix) bool {
	for _, prefix := range trusted {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}
