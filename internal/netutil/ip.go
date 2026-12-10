// Package netutil enforces Scrape-parity SSRF checks, numeric IPv4 canonicalization,
// bounded cancel-safe DNS caching, RFC 8305 Happy Eyeballs dialing, and per-host pinning.
package netutil

import (
	"net"
	"net/netip"
	"strings"
)

// blockedPrefixes lists every non-public IPv4 and IPv6 CIDR range rejected by IsBlockedIP
// (100% parity with webtile-scrape/internal/netutil).
var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
}

// BlockedCIDRs returns a copy of the normative non-public CIDR prefixes enforced by IsBlockedIP.
func BlockedCIDRs() []netip.Prefix {
	out := make([]netip.Prefix, len(blockedPrefixes))
	copy(out, blockedPrefixes)
	return out
}

// IsBlockedHostname reports whether host is rejected before any DNS lookup.
//
// Empty hosts, "localhost", "*.localhost", "local", "*.local", "internal", "*.internal",
// "localdomain", "*.localdomain", "home.arpa", and "*.home.arpa" are blocked.
// Matching is case-insensitive and ignores one trailing dot.
func IsBlockedHostname(host string) bool {
	h := normalizeHost(host)
	if h == "" {
		return true
	}
	for _, suffix := range []string{"localhost", "local", "internal", "localdomain", "home.arpa"} {
		if h == suffix || strings.HasSuffix(h, "."+suffix) {
			return true
		}
	}
	return false
}

// IsBlockedIP reports whether a is outside the public internet.
//
// IPv4-mapped IPv6 addresses are unmapped before checking, and invalid addresses are blocked.
func IsBlockedIP(a netip.Addr) bool {
	if !a.IsValid() {
		return true
	}
	a = a.Unmap().WithZone("")
	for _, p := range blockedPrefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// HostAllowed reports whether host matches at least one entry in allowed.
//
// Matching is case-insensitive, strips any optional :port or trailing dot, and supports
// exact hostnames as well as single-label or multi-label wildcard prefixes ("*.example.com").
// An empty allowed slice always returns false (fail-closed).
func HostAllowed(host string, allowed []string) bool {
	if len(allowed) == 0 {
		return false
	}
	h := stripHostPort(host)
	if h == "" {
		return false
	}
	for _, entry := range allowed {
		pat := stripHostPort(entry)
		if pat == "" {
			continue
		}
		if strings.HasPrefix(pat, "*.") {
			suffix := pat[1:] // ".example.com"
			if strings.HasSuffix(h, suffix) && len(h) > len(suffix) {
				return true
			}
			continue
		}
		if h == pat {
			return true
		}
	}
	return false
}

func normalizeHost(host string) string {
	h := strings.TrimSpace(host)
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	h = strings.TrimSuffix(h, ".")
	return strings.ToLower(h)
}

func stripHostPort(host string) string {
	h := strings.TrimSpace(host)
	if parsedHost, _, err := net.SplitHostPort(h); err == nil {
		h = parsedHost
	}
	return normalizeHost(h)
}
