package api_gateway

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// The panel's request log takes the first X-Forwarded-For entry as the client
// (pkg/middleware). That holds only while the gateway replaces whatever the
// client sent instead of appending to it.
func TestUpstreamGetsVerifiedClientFirst(t *testing.T) {
	var got string
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Forwarded-For")
	}))
	defer up.Close()
	host, portStr, _ := net.SplitHostPort(up.Listener.Addr().String())
	port, _ := strconv.Atoi(portStr)

	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "203.0.113.7:5000"
	r.Header.Set("X-Forwarded-For", "1.2.3.4")

	g := &Gateway{}
	svc := &Service{Protocol: "http", Host: host, Port: port}
	if err := g.proxyRequest(httptest.NewRecorder(), r, &Route{}, svc, false, getClientIP(r)); err != nil {
		t.Fatal(err)
	}
	first, _, _ := strings.Cut(got, ",")
	if first != "203.0.113.7" || strings.Contains(got, "1.2.3.4") {
		t.Errorf("upstream X-Forwarded-For = %q, want the verified client first and nothing forged", got)
	}
}
