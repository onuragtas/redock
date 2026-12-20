package middleware

import (
	"errors"
	"io"
	"net"
	"strings"

	"redock/pkg/repository"
	"redock/pkg/utils"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/cors"
	"github.com/gofiber/fiber/v2/middleware/logger"
	"github.com/gofiber/fiber/v2/middleware/recover"
)

// FiberMiddleware provide Fiber's built-in middlewares.
// See: https://docs.gofiber.io/api/middleware
func FiberMiddleware(a *fiber.App) {
	a.Use(
		// A panic in one handler must not take the whole process down: every
		// service (gateway, DNS, mail, tunnel) runs in it.
		recover.New(),
		// Large bodies only where an upload is expected (see BodySizeGuard).
		BodySizeGuard,
		// Add CORS to each route.
		cors.New(),
		// Add simple logger.
		logger.New(loggerConfig()),
		securityHeaders,
	)
}

// securityHeaders keeps other sites from framing the panel (clickjacking) and
// browsers from guessing content types or leaking panel URLs as referrers.
// HSTS is set by the gateway, which knows whether the request came over HTTPS.
func securityHeaders(c *fiber.Ctx) error {
	c.Set("X-Frame-Options", "SAMEORIGIN")
	c.Set("X-Content-Type-Options", "nosniff")
	c.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	c.Set("Content-Security-Policy", panelCSP)
	return c.Next()
}

// panelCSP limits what can run in the panel. The panel keeps its tokens in
// localStorage, so markup that slips in (a mail body, a value shown with
// v-html) must not be able to run script: only the panel's own bundle runs
// ('wasm-unsafe-eval' is for the brotli decoder, not JavaScript eval).
// Images, media and PDFs from the traffic inspector come as data:/blob:
// URLs; the web SSH UI is framed from another port.
const panelCSP = "default-src 'self'; " +
	"script-src 'self' 'wasm-unsafe-eval'; " +
	"style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data: blob: https:; " +
	"media-src 'self' data: blob:; " +
	"object-src 'self' data: blob:; " +
	"font-src 'self' data:; " +
	"connect-src 'self' ws: wss:; " +
	"frame-src 'self' http: https:; " +
	"frame-ancestors 'self'; " +
	"base-uri 'self'; " +
	"form-action 'self'"

// loggerConfig keeps the default log line (monitoring parses it) and only
// changes what ${ip} stands for.
//
// This is done here rather than with Fiber's ProxyHeader and TrustedProxies:
// turning the trusted proxy check on also changes c.Protocol() and
// c.Hostname(), which build the tunnel OAuth callback URL, for everyone who
// runs the panel behind a proxy that is not on loopback.
func loggerConfig() logger.Config {
	return logger.Config{
		CustomTags: map[string]logger.LogFunc{
			logger.TagIP: func(output logger.Buffer, c *fiber.Ctx, _ *logger.Data, _ string) (int, error) {
				return output.WriteString(logClientIP(c))
			},
		},
	}
}

// logClientIP is the address written to the request log. Requests through the
// built-in API gateway arrive from loopback, so the peer address alone would
// log every one of them as 127.0.0.1.
//
// The header is only read when the peer is loopback: anyone else could write
// whatever they like into it. The gateway replaces X-Forwarded-For with the
// client it verified, and ReverseProxy then appends its own peer, so the first
// entry is the client. If that entry is not an address, the peer is logged;
// the raw header never reaches the log.
//
// For logging only, not for access decisions: local processes, and anything that
// forwards raw TCP to the panel over loopback (an onion service pointed straight
// at its port), can set the header themselves.
func logClientIP(c *fiber.Ctx) string {
	peer := c.Context().RemoteIP()
	if !peer.IsLoopback() {
		return peer.String()
	}
	first, _, _ := strings.Cut(c.Get(fiber.HeaderXForwardedFor), ",")
	if ip := net.ParseIP(strings.TrimSpace(first)); ip != nil {
		return ip.String()
	}
	return peer.String()
}

// ClientIP is the address of the client behind a request: the peer, or, for a
// request the built-in gateway forwarded over loopback, the client the gateway
// verified (it replaces X-Forwarded-For rather than appending to it).
func ClientIP(c *fiber.Ctx) string { return logClientIP(c) }

// IsPanelAdmin reports whether the request carries a panel token of an
// existing admin user. For handlers that accept either a tunnel token or an
// admin's panel token and so cannot sit behind JWTProtected + AdminOnly.
func IsPanelAdmin(c *fiber.Ctx) bool {
	meta, err := utils.ExtractTokenMetadata(c)
	if err != nil || meta == nil {
		return false
	}
	user, _, _ := panelUser(meta.UserID, meta.TokenVersion)
	return user != nil && user.UserRole == repository.AdminRoleName
}

// MaxBodySize is the request body limit for every route but the uploads.
const MaxBodySize = 16 << 20 // 16 MiB

// uploadPaths may carry bodies up to the app's BodyLimit (backups, stack
// repository archives).
var uploadPaths = map[string]bool{
	"/api/v1/backups/upload":             true,
	"/api/v1/stacks/repositories/upload": true,
}

// BodySizeGuard refuses large request bodies before they are read. The app
// streams request bodies (StreamRequestBody), so nothing is buffered until a
// handler reads it; this runs first and turns away anything over
// MaxBodySize, so an anonymous client cannot make the server hold a
// gigabyte per connection. Bodies of unknown length (chunked) are capped the
// same way while they are read.
func BodySizeGuard(c *fiber.Ctx) error {
	if uploadPaths[c.Path()] {
		return c.Next()
	}
	n := c.Request().Header.ContentLength()
	if n > MaxBodySize {
		return c.Status(fiber.StatusRequestEntityTooLarge).JSON(fiber.Map{"error": true, "msg": "request body too large"})
	}
	if n == -1 { // chunked: length unknown until read
		if stream := c.Request().BodyStream(); stream != nil {
			c.Request().SetBodyStream(&cappedReader{r: stream, left: MaxBodySize}, -1)
		}
	}
	return c.Next()
}

// cappedReader stops a chunked body after the limit.
type cappedReader struct {
	r    io.Reader
	left int64
}

func (r *cappedReader) Read(p []byte) (int, error) {
	if r.left <= 0 {
		return 0, errBodyTooLarge
	}
	if int64(len(p)) > r.left {
		p = p[:r.left]
	}
	n, err := r.r.Read(p)
	r.left -= int64(n)
	return n, err
}

var errBodyTooLarge = errors.New("request body too large")
