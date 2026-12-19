package api_gateway

import (
	"net"
	"strings"
)

// clientIPAllowed reports whether ip may use a route restricted to allowed
// (IPs and CIDRs). An empty list means the route is open to everyone. A list
// that has entries but none of them parse allows nobody: a typo in an
// allowlist must close the route, not open it.
func clientIPAllowed(allowed []string, ip string) bool {
	if len(allowed) == 0 {
		return true
	}
	parsed := net.ParseIP(strings.TrimSpace(ip))
	if parsed == nil {
		return false
	}
	nets, _ := parseCIDRs(allowed)
	return inNets(parsed, nets)
}

// remoteIP returns the IP part of a connection's remote address.
func remoteIP(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	switch a := addr.(type) {
	case *net.TCPAddr:
		return a.IP.String()
	case *net.UDPAddr:
		return a.IP.String()
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return addr.String()
	}
	return host
}
