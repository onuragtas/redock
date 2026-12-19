package api_gateway

import (
	"net"
	"net/http"
	"strconv"
	"strings"
)

// hstsValue tells browsers to use HTTPS for the host for a year. No
// includeSubDomains: other hosts under the domain may still be plain HTTP.
const hstsValue = "max-age=31536000"

// httpsRedirectURL returns the HTTPS URL of a plain HTTP request when the
// gateway serves HTTPS and its certificate is valid for the request's host,
// so a redirect never lands on a certificate error.
func (g *Gateway) httpsRedirectURL(r *http.Request) (string, bool) {
	if !g.httpsUp.Load() {
		return "", false
	}
	// Behind a trusted proxy (Cloudflare, a local reverse proxy) the proxy
	// decides the scheme: the request may have reached it over HTTPS, and
	// redirecting would loop. Follow its X-Forwarded-Proto only when it says
	// "http"; with no header (a LAN client, say) leave the request alone.
	if peer, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && trustedProxy(net.ParseIP(peer)) {
		if !strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "http") {
			return "", false
		}
	}
	g.mu.RLock()
	certFile, keyFile, port := g.config.TLSCertFile, g.config.TLSKeyFile, g.config.HTTPSPort
	g.mu.RUnlock()
	if certFile == "" || keyFile == "" {
		return "", false
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "" || net.ParseIP(host) != nil {
		return "", false
	}
	cert, err := g.certs.get(certFile, keyFile)
	if err != nil || cert == nil || cert.Leaf == nil || cert.Leaf.VerifyHostname(host) != nil {
		return "", false
	}
	authority := host
	if port != 0 && port != 443 {
		authority = net.JoinHostPort(host, strconv.Itoa(port))
	}
	return "https://" + authority + r.URL.RequestURI(), true
}
