package middleware

import (
	"net"
	"strings"

	"redock/pkg/repository"
	"redock/pkg/utils"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/cors"
	"github.com/gofiber/fiber/v2/middleware/logger"
)

// FiberMiddleware provide Fiber's built-in middlewares.
// See: https://docs.gofiber.io/api/middleware
func FiberMiddleware(a *fiber.App) {
	a.Use(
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
	return c.Next()
}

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
	user, _, _ := panelUser(meta.UserID)
	return user != nil && user.UserRole == repository.AdminRoleName
}
