package middleware

import (
	"bytes"
	"net"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/logger"
	"github.com/valyala/fasthttp"
)

// logLine sends one request from peer and returns the fields of its log line.
func logLine(t *testing.T, peer, forwardedFor string) []string {
	t.Helper()
	var out bytes.Buffer
	cfg := loggerConfig()
	cfg.Output = &out
	app := fiber.New()
	app.Use(logger.New(cfg))
	app.Get("/x", func(c *fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) })

	var req fasthttp.Request
	req.Header.SetMethod(fiber.MethodGet)
	req.SetRequestURI("/x")
	if forwardedFor != "" {
		req.Header.Set(fiber.HeaderXForwardedFor, forwardedFor)
	}
	var ctx fasthttp.RequestCtx
	ctx.Init(&req, &net.TCPAddr{IP: net.ParseIP(peer), Port: 40000}, nil)
	app.Handler()(&ctx)

	fields := strings.Split(strings.TrimRight(out.String(), "\n"), "|")
	for i := range fields {
		fields[i] = strings.TrimSpace(fields[i])
	}
	return fields
}

func TestRequestLogNamesTheClient(t *testing.T) {
	for _, tc := range []struct{ name, peer, xff, want string }{
		{"through the gateway", "127.0.0.1", "198.51.100.9, 203.0.113.1", "198.51.100.9"},
		{"through the gateway over ipv6", "::1", "2001:db8::7, ::1", "2001:db8::7"},
		{"local call without the header", "127.0.0.1", "", "127.0.0.1"},
		{"direct public peer cannot forge", "203.0.113.7", "1.2.3.4", "203.0.113.7"},
		{"direct private peer cannot forge", "10.0.0.5", "1.2.3.4", "10.0.0.5"},
		{"not an address", "127.0.0.1", "x | 200 | 1ms | 1.2.3.4 | GET | /fake", "127.0.0.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := logLine(t, tc.peer, tc.xff)
			// time | status | latency | ip | method | path | error
			if len(f) != 7 {
				t.Fatalf("log line has %d fields, want 7: %q", len(f), f)
			}
			if f[1] != "204" || f[3] != tc.want || f[4] != "GET" || f[5] != "/x" {
				t.Errorf("log line = %q, want ip %s in field 4", f, tc.want)
			}
		})
	}
}
