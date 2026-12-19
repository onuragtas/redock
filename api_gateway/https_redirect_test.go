package api_gateway

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeRedirectTestCert(t *testing.T, dir string, hosts ...string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: hosts[0]},
		DNSNames:     hosts,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	_ = os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	_ = os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600)
	return certFile, keyFile
}

func TestHTTPSRedirectURL(t *testing.T) {
	certFile, keyFile := writeRedirectTestCert(t, t.TempDir(), "panel.example.com", "*.tunnel.example.com")
	g := &Gateway{config: &GatewayConfig{TLSCertFile: certFile, TLSKeyFile: keyFile, HTTPSPort: 443}}

	req := func(host, path, remote string, hdr map[string]string) (string, bool) {
		r := httptest.NewRequest("POST", "http://"+host+path, nil)
		r.RemoteAddr = remote
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		return g.httpsRedirectURL(r)
	}
	const public = "203.0.113.9:5555"

	if _, ok := req("panel.example.com", "/", public, nil); ok {
		t.Fatal("redirected while HTTPS is not serving")
	}
	g.httpsUp.Store(true)

	if u, ok := req("panel.example.com", "/api/v1/user/sign/in?x=1", public, nil); !ok || u != "https://panel.example.com/api/v1/user/sign/in?x=1" {
		t.Fatalf("covered host: %q %v", u, ok)
	}
	if u, ok := req("a.tunnel.example.com:80", "/", public, nil); !ok || u != "https://a.tunnel.example.com/" {
		t.Fatalf("wildcard host: %q %v", u, ok)
	}
	if _, ok := req("other.example.com", "/", public, nil); ok {
		t.Fatal("host the certificate does not cover was redirected")
	}
	if _, ok := req("203.0.113.1", "/", public, nil); ok {
		t.Fatal("IP host was redirected")
	}
	// Behind Cloudflare / a local proxy: follow X-Forwarded-Proto only.
	if _, ok := req("panel.example.com", "/", "127.0.0.1:1234", map[string]string{"X-Forwarded-Proto": "https"}); ok {
		t.Fatal("redirected a request a trusted proxy received over HTTPS (loop)")
	}
	if _, ok := req("panel.example.com", "/", "127.0.0.1:1234", nil); ok {
		t.Fatal("redirected a trusted-proxy request with no X-Forwarded-Proto")
	}
	if _, ok := req("panel.example.com", "/", "127.0.0.1:1234", map[string]string{"X-Forwarded-Proto": "http"}); !ok {
		t.Fatal("trusted proxy said http but no redirect")
	}

	g.config.HTTPSPort = 8443
	if u, _ := req("panel.example.com", "/", public, nil); u != "https://panel.example.com:8443/" {
		t.Fatalf("non-default port: %q", u)
	}
}
