package controllers

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"redock/email_server"
	"redock/pkg/middleware"
	"redock/pkg/utils"
	"redock/tunnel_server"
	"redock/tunnel_server/client"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v2"
)

// activeTunnels holds running tunnel sessions by domain (key = body.Domain). Value is *tunnelRunner for stop signal.
var activeTunnels sync.Map

// tunnelRunner allows stopping the reconnect loop (close stop channel once).
type tunnelRunner struct {
	stop   chan struct{}
	once   sync.Once
	domain string // bound domain; used to enforce one runner per domain
}

func (r *tunnelRunner) Stop() {
	r.once.Do(func() { close(r.stop) })
}

// stopRunnersForDomainExcept stops and removes every tracked runner bound to
// domain whose key differs from exceptKey. A domain can only be bound by one
// client at a time on the server (a second BIND kicks the first), so two local
// runners for the same domain — e.g. a persisted auto-tunnel and an agent
// assignment — would otherwise fight forever, each kicking the other's bind in a
// per-second reconnect loop. This guarantees a single live runner per domain.
func stopRunnersForDomainExcept(domain, exceptKey string) {
	if domain == "" {
		return
	}
	activeTunnels.Range(func(k, v interface{}) bool {
		key, _ := k.(string)
		if key == exceptKey {
			return true
		}
		runner, _ := v.(*tunnelRunner)
		if runner != nil && runner.domain == domain {
			log.Printf("tunnel: stopping duplicate runner %q for domain %s", key, domain)
			runner.Stop()
			activeTunnels.Delete(key)
		}
		return true
	})
}

// tunnelBearer returns the bearer token of the request, or "".
func tunnelBearer(c *fiber.Ctx) string {
	auth := c.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(auth, prefix) {
		return ""
	}
	return strings.TrimSpace(auth[len(prefix):])
}

// getTunnelServerAuth says who is calling a tunnel server endpoint:
//   - a tunnel user token (approved, active user) → (userID, false, true)
//   - a panel token of an existing admin          → (0, true, true)
//
// Agent tokens are for the daemon only and are refused here, and so is a panel
// token of a non-admin user.
func getTunnelServerAuth(c *fiber.Ctx) (userID uint, isAdmin bool, ok bool) {
	token := tunnelBearer(c)
	if token == "" {
		return 0, false, false
	}
	if p, err := tunnel_server.ValidateTunnelToken(token); err == nil {
		if p.IsUser() {
			return p.UserID, false, true
		}
		return 0, false, false
	}
	if middleware.IsPanelAdmin(c) {
		return 0, true, true
	}
	return 0, false, false
}

// CheckUser validates the Bearer token and returns login status.
func CheckUser(c *fiber.Ctx) error {
	_, _, ok := getTunnelServerAuth(c)
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  fiber.Map{"login": ok},
	})
}

// TunnelLogin (public) returns a token for an approved tunnel user.
func TunnelLogin(c *fiber.Ctx) error {
	var model struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := c.BodyParser(&model); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "invalid request", "data": nil})
	}
	if !tunnel_server.GetConfig().Enabled {
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": true, "msg": "Tunnel server is not enabled", "data": nil})
	}
	if !tunnel_server.AllowLogin(middleware.ClientIP(c), model.Email) {
		return c.Status(fiber.StatusTooManyRequests).JSON(fiber.Map{"error": true, "msg": "Too many attempts, try again later.", "data": nil})
	}
	token, err := tunnel_server.LoginTunnelUser(model.Email, model.Password)
	if err != nil {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   "Invalid email or password, or the account is not approved yet.",
			"data":  nil,
		})
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{"error": false, "msg": nil, "data": fiber.Map{"token": token}})
}

// TunnelRegister (public) records a registration that waits for an admin's
// approval. It never returns a token.
func TunnelRegister(c *fiber.Ctx) error {
	var model struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := c.BodyParser(&model); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "invalid request"})
	}
	if !tunnel_server.GetConfig().Enabled {
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": true, "msg": "Tunnel server is not enabled", "data": nil})
	}
	if !tunnel_server.AllowRegister(middleware.ClientIP(c)) {
		return c.Status(fiber.StatusTooManyRequests).JSON(fiber.Map{"error": true, "msg": "Too many registrations from this address, try again later.", "data": nil})
	}
	if err := tunnel_server.RegisterTunnelUser(model.Email, model.Password); err != nil {
		status := fiber.StatusBadRequest
		if err == tunnel_server.ErrRegistrationFull {
			status = fiber.StatusServiceUnavailable
		}
		return c.Status(status).JSON(fiber.Map{"error": true, "msg": err.Error(), "data": nil})
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   "Registration received. You can log in once an administrator approves it.",
		"data":  fiber.Map{"pending": true},
	})
}

// TunnelLogout is a no-op kept for the client UI (tokens are stateless).
func TunnelLogout(c *fiber.Ctx) error {
	return c.Status(fiber.StatusOK).JSON(fiber.Map{"error": false, "msg": nil, "data": fiber.Map{}})
}

// TunnelUserInfo returns tunnel user info for the Bearer token.
func TunnelUserInfo(c *fiber.Ctx) error {
	userID, isAdmin, ok := getTunnelServerAuth(c)
	if !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": true, "msg": "Authorization: Bearer <token> required"})
	}
	if isAdmin {
		return c.Status(fiber.StatusOK).JSON(fiber.Map{"error": false, "data": fiber.Map{"user": fiber.Map{"id": 0, "email": "admin"}}})
	}
	u, err := tunnel_server.FindTunnelUserByID(userID)
	if err != nil || u == nil {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": true, "msg": "user not found"})
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{"error": false, "data": fiber.Map{"user": fiber.Map{"id": u.ID, "email": u.Email}}})
}

// daemonAddrForBaseURL parses tunnel server base URL (e.g. https://tunnel.example.com) and returns host:8443 for the daemon connection.
func daemonAddrForBaseURL(baseURL string) string {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return ""
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	host := u.Hostname()
	if host == "" {
		return ""
	}
	return net.JoinHostPort(host, "8443")
}

// --- Tunnel users (admin; routes sit behind JWTProtected + AdminOnly) ---

func tunnelUserToMap(u *tunnel_server.TunnelUser) fiber.Map {
	return fiber.Map{
		"id":           u.ID,
		"email":        u.Email,
		"status":       u.EffectiveStatus(),
		"approved_at":  u.ApprovedAt,
		"created_at":   u.CreatedAt,
		"domain_count": len(tunnel_server.FindDomainsByUserID(u.ID)),
	}
}

// TunnelServerListUsers lists tunnel users with their approval status.
func TunnelServerListUsers(c *fiber.Ctx) error {
	users := tunnel_server.AllTunnelUsers()
	out := make([]fiber.Map, 0, len(users))
	for _, u := range users {
		out = append(out, tunnelUserToMap(u))
	}
	return c.JSON(fiber.Map{"error": false, "data": out})
}

func tunnelUserIDParam(c *fiber.Ctx) (uint, error) {
	id, err := strconv.ParseUint(c.Params("id"), 10, 32)
	if err != nil || id == 0 {
		return 0, fmt.Errorf("invalid id")
	}
	return uint(id), nil
}

// TunnelServerApproveUser activates a pending (or disabled) tunnel user.
func TunnelServerApproveUser(c *fiber.Ctx) error {
	id, err := tunnelUserIDParam(c)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	u, err := tunnel_server.ApproveTunnelUser(id)
	if err != nil {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	return c.JSON(fiber.Map{"error": false, "data": tunnelUserToMap(u)})
}

// TunnelServerDisableUser blocks a tunnel user and drops their connections.
func TunnelServerDisableUser(c *fiber.Ctx) error {
	id, err := tunnelUserIDParam(c)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	u, err := tunnel_server.DisableTunnelUser(id)
	if err != nil {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	return c.JSON(fiber.Map{"error": false, "data": tunnelUserToMap(u)})
}

// TunnelServerDeleteUser deletes a tunnel user and all of their domains.
func TunnelServerDeleteUser(c *fiber.Ctx) error {
	id, err := tunnelUserIDParam(c)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	if err := tunnel_server.DeleteTunnelUser(id); err != nil {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	return c.JSON(fiber.Map{"error": false, "msg": "deleted"})
}

// TunnelRenew accepts POST /tunnel/renew. Body: id, domain. Re-applies all integrations for the domain (gateway routes/services with correct ports, DNS/Cloudflare A record, Let's Encrypt).
func TunnelRenew(c *fiber.Ctx) error {
	userID, isAdmin, ok := getTunnelServerAuth(c)
	if !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   "Authorization: Bearer <token> required (tunnel token or Redock JWT)",
		})
	}
	var body struct {
		ID     uint   `json:"id"`
		Domain string `json:"domain"`
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	var d *tunnel_server.TunnelDomain
	if body.ID != 0 {
		var err error
		d, err = tunnel_server.FindDomainByID(body.ID)
		if err != nil || d == nil {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": true, "msg": "domain not found"})
		}
	} else if strings.TrimSpace(body.Domain) != "" {
		d = tunnel_server.FindDomainByFullDomain(strings.TrimSpace(body.Domain))
		if d == nil {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": true, "msg": "domain not found"})
		}
	} else {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "id or domain required"})
	}
	// Auth: own domain or admin
	if !isAdmin && d.UserID != userID {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": true, "msg": "forbidden"})
	}
	if err := tunnel_server.RefreshTunnelDomainIntegrations(d); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   "refresh failed: " + err.Error(),
		})
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   "refreshed",
		"data": fiber.Map{
			"id":          d.ID,
			"full_domain": d.FullDomain,
			"port":        d.Port,
		},
	})
}

// TunnelServerGetConfig returns tunnel server config. Requires Redock JWT (route is under JWTProtected(); admin-only if desired).
func TunnelServerGetConfig(c *fiber.Ctx) error {
	_, _, ok := getTunnelServerAuth(c)
	if !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   "Authorization required (Redock JWT)",
		})
	}
	cfg := tunnel_server.GetConfig()
	if cfg == nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   "tunnel server config not loaded",
		})
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"data":  cfg,
	})
}

// TunnelServerUpdateConfig updates tunnel server config (Redock JWT). Body: enabled, cloudflare_zone_id, domain_suffix, unused_domain_ttl_days.
func TunnelServerUpdateConfig(c *fiber.Ctx) error {
	_, _, ok := getTunnelServerAuth(c)
	if !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   "Authorization required (Redock JWT)",
		})
	}
	var body struct {
		Enabled             *bool  `json:"enabled"`
		CloudflareZoneID    string `json:"cloudflare_zone_id"`
		ServerPublicIP      string `json:"server_public_ip"`
		DomainSuffix        string `json:"domain_suffix"`
		UnusedDomainTTLDays *int   `json:"unused_domain_ttl_days"`
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}
	cfg := tunnel_server.GetConfig()
	if cfg == nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   "tunnel server config not loaded",
		})
	}
	if body.Enabled != nil {
		cfg.Enabled = *body.Enabled
	}
	if body.CloudflareZoneID != "" {
		cfg.CloudflareZoneID = strings.TrimSpace(body.CloudflareZoneID)
	}
	if body.ServerPublicIP != "" {
		cfg.ServerPublicIP = strings.TrimSpace(body.ServerPublicIP)
	}
	if body.DomainSuffix != "" {
		cfg.DomainSuffix = strings.TrimSpace(body.DomainSuffix)
	}
	if body.UnusedDomainTTLDays != nil && *body.UnusedDomainTTLDays >= 0 {
		cfg.UnusedDomainTTLDays = *body.UnusedDomainTTLDays
	}
	if err := tunnel_server.UpdateConfig(cfg); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"data":  tunnel_server.GetConfig(),
	})
}

// isTunnelStarted returns true if a tunnel client is running for the given domain (keyed by full_domain or subdomain).
func isTunnelStarted(domain string) bool {
	_, ok := activeTunnels.Load(domain)
	return ok
}

// TunnelServerListDomains returns domains for the tunnel user (OAuth2 Bearer) or all domains when Redock JWT (admin).
// Each item includes "started": true/false from the in-memory tunnel client state.
func TunnelServerListDomains(c *fiber.Ctx) error {
	userID, isAdmin, ok := getTunnelServerAuth(c)
	if !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   "Authorization: Bearer <token> required (tunnel token or Redock JWT)",
		})
	}
	var domains []*tunnel_server.TunnelDomain
	if isAdmin {
		domains = tunnel_server.AllDomains()
	} else {
		domains = tunnel_server.FindDomainsByUserID(userID)
	}
	list := make([]fiber.Map, 0, len(domains))
	for _, d := range domains {
		started := isTunnelStarted(d.FullDomain) || isTunnelStarted(d.Subdomain)
		active := tunnel_server.IsDomainBound(d.FullDomain)
		boundUserID := tunnel_server.BoundClientUserID(d.FullDomain)
		ownerEmail := ""
		if d.UserID != 0 {
			if u, err := tunnel_server.FindTunnelUserByID(d.UserID); err == nil && u != nil {
				ownerEmail = u.Email
			}
		}
		ownerLabel := ownerEmail
		if ownerLabel == "" && d.UserID == 0 {
			// Agent-assigned domains: show the agent (os_user@hostname) instead of "admin".
			if ag := tunnel_server.FindAgentByAssignedDomain(d.FullDomain); ag != nil {
				ownerLabel = ag.DisplayLabel()
			} else {
				ownerLabel = "admin"
			}
		}
		item := fiber.Map{
			"id":             d.ID,
			"subdomain":     d.Subdomain,
			"full_domain":   d.FullDomain,
			"port":          d.Port,
			"protocol":      d.Protocol,
			"created_at":    d.CreatedAt,
			"started":       started,
			"user_id":       d.UserID,
			"owner_email":   ownerEmail,
			"owner_label":   ownerLabel,
			"active":          active,
			"bound_user_id":   boundUserID,
			"status":          domainStatusLabel(active, started),
			"status_summary":  domainStatusSummary(active, started),
		}
		if d.LastUsedAt != nil {
			item["last_used_at"] = d.LastUsedAt
		}
		list = append(list, item)
	}
	activeCount := 0
	for _, d := range domains {
		if tunnel_server.IsDomainBound(d.FullDomain) {
			activeCount++
		}
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error":        false,
		"data":         list,
		"total":        len(list),
		"active_count": activeCount,
	})
}

func domainStatusLabel(active, started bool) string {
	if active && started {
		return "active_and_started"
	}
	if active {
		return "active"
	}
	if started {
		return "started"
	}
	return "idle"
}

func domainStatusSummary(active, started bool) string {
	if active && started {
		return "Connected (server + local client running)"
	}
	if active {
		return "Bound on server (tunnel client did BIND)"
	}
	if started {
		return "Local client running (not yet bound to server)"
	}
	return "Idle (not connected)"
}

// createManagedTunnelDomain generates a random subdomain, persists the domain,
// and wires up the API gateway route + Cloudflare DNS. Shared by the domain
// create endpoint and the remote-agent assignment flow (domains are always
// auto-generated, never typed).
func createManagedTunnelDomain(userID, agentID uint, protocol string, allowedIPs []string) (*tunnel_server.TunnelDomain, error) {
	cfg := tunnel_server.GetConfig()
	if cfg == nil {
		return nil, fmt.Errorf("tunnel server config not loaded")
	}
	subdomain, err := tunnel_server.GenerateRandomSubdomain()
	if err != nil || subdomain == "" {
		return nil, fmt.Errorf("could not generate unique subdomain: %v", err)
	}
	port, err := tunnel_server.NextPortForDomain()
	if err != nil {
		return nil, err
	}
	protocol = strings.TrimSpace(protocol)
	if protocol == "" {
		protocol = "all"
	}
	d := &tunnel_server.TunnelDomain{
		UserID:     userID,
		AgentID:    agentID,
		AllowedIPs: allowedIPs,
		Subdomain:  subdomain,
		FullDomain: tunnel_server.FullDomainFor(subdomain, cfg.DomainSuffix),
		Port:       port,
		Protocol:   protocol,
	}
	if err := tunnel_server.CreateDomain(d); err != nil {
		return nil, err
	}
	if err := tunnel_server.AddTunnelDomainToGateway(d); err != nil {
		_ = tunnel_server.DeleteDomainByID(d.ID)
		return nil, fmt.Errorf("API Gateway: %w", err)
	}
	if cfg.CloudflareZoneID != "" {
		serverIP := cfg.ServerPublicIP
		if serverIP == "" {
			if mgr := email_server.GetManager(); mgr != nil {
				serverIP = mgr.GetConfig().IPAddress
			}
		}
		if serverIP == "" {
			serverIP = tunnel_server.DetectPublicIP()
		}
		if serverIP != "" {
			recordID, err := tunnel_server.CreateTunnelDNSRecord(cfg.CloudflareZoneID, d.FullDomain, serverIP)
			if err != nil {
				_ = tunnel_server.RemoveTunnelDomainFromGateway(d)
				_ = tunnel_server.DeleteDomainByID(d.ID)
				return nil, fmt.Errorf("Cloudflare: %w", err)
			}
			d.CloudflareRecordID = recordID
		}
	}
	if err := tunnel_server.UpdateDomain(d); err != nil {
		return nil, err
	}
	return d, nil
}

// deleteManagedTunnelDomainByFull tears down a managed domain (gateway + DNS +
// record) given its full domain. No-op if not found.
func deleteManagedTunnelDomainByFull(fullDomain string) {
	d := tunnel_server.FindDomainByFullDomain(fullDomain)
	if d == nil {
		return
	}
	_ = tunnel_server.RemoveTunnelDomainFromGateway(d)
	if d.CloudflareRecordID != "" {
		if cfg := tunnel_server.GetConfig(); cfg != nil && cfg.CloudflareZoneID != "" {
			_ = tunnel_server.DeleteTunnelDNSRecord(cfg.CloudflareZoneID, d.CloudflareRecordID)
		}
	}
	_ = tunnel_server.DeleteDomainByID(d.ID)
}

// TunnelServerCreateDomain creates a domain (OAuth2 Bearer = tunnel user; Redock JWT = admin, UserID 0).
func TunnelServerCreateDomain(c *fiber.Ctx) error {
	userID, isAdmin, ok := getTunnelServerAuth(c)
	if !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   "Authorization: Bearer <token> required (tunnel token or Redock JWT)",
		})
	}
	// Domains belong to a tunnel user or to an agent assignment. An admin domain
	// with neither owner could never be bound, so the admin makes domains
	// through agent assignments only.
	if isAdmin {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{
			"error": true,
			"msg":   "admins create tunnel domains through agent assignments; log in as a tunnel user to create your own",
		})
	}
	domainUserID := userID
	if len(tunnel_server.FindDomainsByUserID(userID)) >= maxDomainsPerUser {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{
			"error": true,
			"msg":   fmt.Sprintf("domain limit reached (%d per user)", maxDomainsPerUser),
		})
	}
	if !tunnel_server.AllowDomainCreate(userID) {
		return c.Status(fiber.StatusTooManyRequests).JSON(fiber.Map{"error": true, "msg": "too many domains created, try again later"})
	}
	type Body struct {
		Protocol string `json:"protocol"` // optional; default "all" (HTTP+HTTPS+TCP+UDP)
	}
	var body Body
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}
	if !validTunnelProtocol(body.Protocol) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "invalid protocol"})
	}
	d, err := createManagedTunnelDomain(domainUserID, 0, body.Protocol, nil)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}

	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"data": fiber.Map{
			"id":          d.ID,
			"subdomain":   d.Subdomain,
			"full_domain": d.FullDomain,
			"port":        d.Port,
			"protocol":    d.Protocol,
			"created_at":  d.CreatedAt,
		},
	})
}

// TunnelServerDeleteDomain deletes a domain by ID (OAuth2 Bearer = own domain; Redock JWT = any domain).
func TunnelServerDeleteDomain(c *fiber.Ctx) error {
	userID, isAdmin, ok := getTunnelServerAuth(c)
	if !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   "Authorization: Bearer <token> required (tunnel token or Redock JWT)",
		})
	}
	idStr := c.Params("id")
	if idStr == "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   "id required",
		})
	}
	id, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   "invalid id",
		})
	}
	d, err := tunnel_server.FindDomainByID(uint(id))
	if err != nil || d == nil {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{
			"error": true,
			"msg":   "domain not found",
		})
	}
	if !isAdmin && d.UserID != userID {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{
			"error": true,
			"msg":   "forbidden",
		})
	}
	if d.AgentID != 0 {
		return c.Status(fiber.StatusConflict).JSON(fiber.Map{
			"error": true,
			"msg":   "this domain belongs to an agent assignment; delete the assignment instead",
		})
	}

	cfg := tunnel_server.GetConfig()
	if cfg != nil {
		// API Gateway: Route, Service(s), UDPRoute kaldır
		_ = tunnel_server.RemoveTunnelDomainFromGateway(d)
		// Cloudflare: A record sil
		if d.CloudflareRecordID != "" && cfg.CloudflareZoneID != "" {
			_ = tunnel_server.DeleteTunnelDNSRecord(cfg.CloudflareZoneID, d.CloudflareRecordID)
		}
	}

	if err := tunnel_server.DeleteDomainByID(uint(id)); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}
	// Stop any running tunnel and drop its persisted client config.
	if existing, ok := activeTunnels.Load(d.FullDomain); ok {
		if runner, _ := existing.(*tunnelRunner); runner != nil {
			runner.Stop()
		}
		activeTunnels.Delete(d.FullDomain)
	}
	_ = tunnel_server.DeleteClientConfigByDomain(d.FullDomain)
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   "deleted",
	})
}

// requireRedockJWT returns Redock user ID if Authorization Bearer is valid Redock JWT.
func requireRedockJWT(c *fiber.Ctx) (uint, bool) {
	meta, err := utils.ExtractTokenMetadata(c)
	if err != nil || meta == nil {
		return 0, false
	}
	return uint(meta.UserID), true
}

// writeProxyResult ProxyResult'ı Fiber response olarak yazar.
func writeProxyResult(c *fiber.Ctx, res *tunnel_server.ProxyResult) error {
	c.Set("Content-Type", res.ContentType)
	return c.Status(res.StatusCode).Send(res.Body)
}

// proxyHandler JWT + serverID alır, tunnel_server.ProxyToExternal çağırır, sonucu yazar.
func proxyHandler(c *fiber.Ctx, serverID uint, method, path string, body []byte) error {
	userID, ok := requireRedockJWT(c)
	if !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   "Authorization required (Redock JWT)",
		})
	}
	res, err := tunnel_server.ProxyToExternal(userID, serverID, method, path, body)
	if err != nil {
		if err == tunnel_server.ErrInvalidServerID || err == tunnel_server.ErrServerNoBaseURL {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
		}
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	return writeProxyResult(c, res)
}

// TunnelProxyDomainsList: internal proxy GET /tunnel/domains; enriches "started" from locally-running proxy clients.
func TunnelProxyDomainsList(c *fiber.Ctx) error {
	serverIDStr := c.Query("server_id")
	if serverIDStr == "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "server_id required"})
	}
	serverID, err := strconv.ParseUint(serverIDStr, 10, 32)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "invalid server_id"})
	}
	userID, ok := requireRedockJWT(c)
	if !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": true, "msg": "Authorization required (Redock JWT)"})
	}
	res, err := tunnel_server.ProxyToExternal(userID, uint(serverID), http.MethodGet, "/api/v1/tunnel/domains", nil)
	if err != nil {
		if err == tunnel_server.ErrInvalidServerID || err == tunnel_server.ErrServerNoBaseURL {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
		}
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	if res.StatusCode != 200 {
		c.Set("Content-Type", res.ContentType)
		return c.Status(res.StatusCode).Send(res.Body)
	}
	var out struct {
		Error bool          `json:"error"`
		Data  []fiber.Map   `json:"data"`
	}
	if err := json.Unmarshal(res.Body, &out); err != nil {
		c.Set("Content-Type", res.ContentType)
		return c.Status(res.StatusCode).Send(res.Body)
	}
	for _, item := range out.Data {
		fullDomain, _ := item["full_domain"].(string)
		subdomain, _ := item["subdomain"].(string)
		_, startedFull := activeTunnels.Load(proxyTunnelKey(uint(serverID), fullDomain))
		_, startedSub := activeTunnels.Load(proxyTunnelKey(uint(serverID), subdomain))
		item["started"] = startedFull || startedSub
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{"error": out.Error, "data": out.Data})
}

// TunnelProxyDomainCreate: internal proxy POST /tunnel/domains (body: server_id, protocol). Subdomain is generated on the tunnel server.
func TunnelProxyDomainCreate(c *fiber.Ctx) error {
	var body struct {
		ServerID uint   `json:"server_id"`
		Protocol string `json:"protocol"`
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	if body.ServerID == 0 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "server_id required"})
	}
	protocol := body.Protocol
	if protocol == "" {
		protocol = "all"
	}
	payload := fiber.Map{"protocol": protocol}
	raw, _ := json.Marshal(payload)
	return proxyHandler(c, body.ServerID, http.MethodPost, "/api/v1/tunnel/domains", raw)
}

// TunnelProxyDomainDelete: internal proxy DELETE /tunnel/proxy/domains/:id?server_id=
func TunnelProxyDomainDelete(c *fiber.Ctx) error {
	serverIDStr := c.Query("server_id")
	idStr := c.Params("id")
	if serverIDStr == "" || idStr == "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "server_id and id required"})
	}
	serverID, err := strconv.ParseUint(serverIDStr, 10, 32)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "invalid server_id"})
	}
	return proxyHandler(c, uint(serverID), http.MethodDelete, "/api/v1/tunnel/domains/"+idStr, nil)
}

// TunnelProxyList: internal proxy GET /tunnel/domains; enriches "started" from locally-running proxy clients.
func TunnelProxyList(c *fiber.Ctx) error {
	serverIDStr := c.Query("server_id")
	if serverIDStr == "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "server_id required"})
	}
	serverID, err := strconv.ParseUint(serverIDStr, 10, 32)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "invalid server_id"})
	}
	userID, ok := requireRedockJWT(c)
	if !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": true, "msg": "Authorization required (Redock JWT)"})
	}
	res, err := tunnel_server.ProxyToExternal(userID, uint(serverID), http.MethodGet, "/api/v1/tunnel/domains", nil)
	if err != nil {
		if err == tunnel_server.ErrInvalidServerID || err == tunnel_server.ErrServerNoBaseURL {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
		}
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	if res.StatusCode != 200 {
		c.Set("Content-Type", res.ContentType)
		return c.Status(res.StatusCode).Send(res.Body)
	}
	// Enrich "started" from local proxy clients
	var out struct {
		Error bool          `json:"error"`
		Data  []fiber.Map   `json:"data"`
	}
	if err := json.Unmarshal(res.Body, &out); err != nil {
		c.Set("Content-Type", res.ContentType)
		return c.Status(res.StatusCode).Send(res.Body)
	}
	for _, item := range out.Data {
		fullDomain, _ := item["full_domain"].(string)
		subdomain, _ := item["subdomain"].(string)
		_, startedFull := activeTunnels.Load(proxyTunnelKey(uint(serverID), fullDomain))
		_, startedSub := activeTunnels.Load(proxyTunnelKey(uint(serverID), subdomain))
		item["started"] = startedFull || startedSub
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{"error": out.Error, "data": out.Data})
}

// TunnelProxyAdd: internal proxy POST /tunnel/add (body: server_id + data)
func TunnelProxyAdd(c *fiber.Ctx) error {
	var body struct {
		ServerID uint        `json:"server_id"`
		Data     interface{} `json:"data"`
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	if body.ServerID == 0 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "server_id required"})
	}
	raw, _ := json.Marshal(body.Data)
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	return proxyHandler(c, body.ServerID, http.MethodPost, "/api/v1/tunnel/add", raw)
}

// TunnelProxyDelete: internal proxy POST /tunnel/delete (body: server_id + data)
func TunnelProxyDelete(c *fiber.Ctx) error {
	var body struct {
		ServerID uint        `json:"server_id"`
		Data     interface{} `json:"data"`
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	if body.ServerID == 0 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "server_id required"})
	}
	raw, _ := json.Marshal(body.Data)
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	return proxyHandler(c, body.ServerID, http.MethodPost, "/api/v1/tunnel/delete", raw)
}

// proxyTunnelKey returns the activeTunnels key for a proxy-started client.
func proxyTunnelKey(serverID uint, domain string) string {
	return fmt.Sprintf("proxy:%d:%s", serverID, domain)
}

// TunnelProxyStart: start tunnel client locally; client connects to the external tunnel server's host:8443 (daemon).
func TunnelProxyStart(c *fiber.Ctx) error {
	userID, ok := requireRedockJWT(c)
	if !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   "Authorization required (Redock JWT)",
		})
	}
	var body struct {
		ServerID uint        `json:"server_id"`
		Data     interface{} `json:"data"`
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	if body.ServerID == 0 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "server_id required"})
	}
	server, err := tunnel_server.FindTunnelServerByID(body.ServerID)
	if err != nil || server == nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "invalid server_id"})
	}
	baseURL := strings.TrimSpace(server.BaseURL)
	if baseURL == "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "server has no base_url"})
	}
	cred := tunnel_server.CredentialByBaseURLAndUser(baseURL, userID)
	if cred == nil || cred.AccessToken == "" {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   "no credential for this tunnel server; connect via OAuth2 first",
		})
	}
	// Parse data (same shape as TunnelStart)
	var data struct {
		DomainId                 uint   `json:"DomainId"`
		Domain                   string `json:"Domain"`
		LocalIp                  string `json:"LocalIp"`
		DestinationIp            string `json:"DestinationIp"`
		DestinationPort          int    `json:"DestinationPort"`
		LocalPort                int    `json:"LocalPort"`
		LocalHttpIp              string `json:"LocalHttpIp"`
		LocalHttpPort            int    `json:"LocalHttpPort"`
		LocalTcpIp               string `json:"LocalTcpIp"`
		LocalTcpPort             int    `json:"LocalTcpPort"`
		LocalUdpIp               string `json:"LocalUdpIp"`
		LocalUdpPort             int    `json:"LocalUdpPort"`
		SourceBindIp             string `json:"SourceBindIp"`
		HostRewrite              string `json:"HostRewrite"`
		KeepaliveIntervalSeconds int    `json:"KeepaliveIntervalSeconds"`
	}
	raw, _ := json.Marshal(body.Data)
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "invalid data"})
	}
	if data.Domain == "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "domain required"})
	}
	legacyAddr := ""
	if data.DestinationIp != "" && data.DestinationPort > 0 {
		legacyAddr = net.JoinHostPort(data.DestinationIp, strconv.Itoa(data.DestinationPort))
	} else if data.LocalIp != "" && data.LocalPort > 0 {
		legacyAddr = net.JoinHostPort(data.LocalIp, strconv.Itoa(data.LocalPort))
	}
	localHTTP := ""
	if data.LocalHttpIp != "" && data.LocalHttpPort > 0 {
		localHTTP = net.JoinHostPort(data.LocalHttpIp, strconv.Itoa(data.LocalHttpPort))
	} else if legacyAddr != "" {
		localHTTP = legacyAddr
	}
	localTCP := ""
	if data.LocalTcpIp != "" && data.LocalTcpPort > 0 {
		localTCP = net.JoinHostPort(data.LocalTcpIp, strconv.Itoa(data.LocalTcpPort))
	} else if legacyAddr != "" {
		localTCP = legacyAddr
	}
	localUDP := ""
	if data.LocalUdpIp != "" && data.LocalUdpPort > 0 {
		localUDP = net.JoinHostPort(data.LocalUdpIp, strconv.Itoa(data.LocalUdpPort))
	}
	if localHTTP == "" && localTCP == "" && localUDP == "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "at least one of: LocalHttpIp+LocalHttpPort, LocalTcpIp+LocalTcpPort, LocalUdpIp+LocalUdpPort, or legacy LocalIp+LocalPort / DestinationIp+DestinationPort required"})
	}
	serverDaemonAddr := daemonAddrForBaseURL(baseURL)
	if serverDaemonAddr == "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "could not parse server base_url"})
	}
	serverHost, _, _ := net.SplitHostPort(serverDaemonAddr)
	key := proxyTunnelKey(body.ServerID, data.Domain)
	if existing, ok := activeTunnels.Load(key); ok {
		if runner, _ := existing.(*tunnelRunner); runner != nil {
			runner.Stop()
		}
		activeTunnels.Delete(key)
	}
	keepaliveInterval := time.Duration(data.KeepaliveIntervalSeconds) * time.Second
	if data.KeepaliveIntervalSeconds < 0 {
		keepaliveInterval = 0
	}
	cfg := client.Config{
		ServerAddr:        serverDaemonAddr,
		Token:             cred.AccessToken,
		Domain:            data.Domain,
		LocalHttpAddr:     localHTTP,
		LocalTCPAddr:      localTCP,
		LocalUDPAddr:      localUDP,
		SourceBindIP:      strings.TrimSpace(data.SourceBindIp),
		HostRewrite:       strings.TrimSpace(data.HostRewrite),
		KeepaliveInterval: keepaliveInterval,
		// TLS so the federation connection looks like HTTPS and traverses firewalls.
		UseTLS:        true,
		TLSServerName: serverHost,
	}
	stopRunnersForDomainExcept(cfg.Domain, key)
	stopCh := make(chan struct{})
	runner := &tunnelRunner{stop: stopCh, domain: cfg.Domain}
	activeTunnels.Store(key, runner)
	go func() {
		_ = client.RunWithReconnect(cfg, stopCh)
		activeTunnels.Delete(key)
	}()
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  []interface{}{},
	})
}

// TunnelProxyStop: stop the locally-running tunnel client for the given server and domain.
func TunnelProxyStop(c *fiber.Ctx) error {
	if _, ok := requireRedockJWT(c); !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   "Authorization required (Redock JWT)",
		})
	}
	var body struct {
		ServerID uint        `json:"server_id"`
		Data     interface{} `json:"data"`
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	if body.ServerID == 0 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "server_id required"})
	}
	var data struct {
		Domain string `json:"Domain"`
	}
	raw, _ := json.Marshal(body.Data)
	if len(raw) > 0 && string(raw) != "null" {
		_ = json.Unmarshal(raw, &data)
	}
	if data.Domain == "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "domain required in data"})
	}
	key := proxyTunnelKey(body.ServerID, data.Domain)
	if existing, ok := activeTunnels.Load(key); ok {
		if runner, _ := existing.(*tunnelRunner); runner != nil {
			runner.Stop()
		}
		activeTunnels.Delete(key)
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   nil,
		"data":  fiber.Map{},
	})
}

// TunnelProxyRenew: internal proxy POST /tunnel/renew (body: server_id + data)
func TunnelProxyRenew(c *fiber.Ctx) error {
	var body struct {
		ServerID uint        `json:"server_id"`
		Data     interface{} `json:"data"`
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	if body.ServerID == 0 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "server_id required"})
	}
	raw, _ := json.Marshal(body.Data)
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	return proxyHandler(c, body.ServerID, http.MethodPost, "/api/v1/tunnel/renew", raw)
}

// TunnelServerListServers returns the federation tunnel server list (Redock JWT).
// If the list is empty, creates and returns a default server "Redock" with https://redock.tnpx.org.
func TunnelServerListServers(c *fiber.Ctx) error {
	if _, ok := requireRedockJWT(c); !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   "Authorization required (Redock JWT)",
		})
	}
	list := tunnel_server.AllTunnelServers()
	if len(list) == 0 {
		defaultServer := &tunnel_server.TunnelServer{
			Name:      "Redock",
			BaseURL:   "https://redock.tnpx.org",
			IsDefault: true,
			Order:     0,
		}
		if err := tunnel_server.CreateTunnelServer(defaultServer); err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
				"error": true,
				"msg":   err.Error(),
			})
		}
		_ = tunnel_server.SetDefaultTunnelServer(defaultServer.ID)
		list = tunnel_server.AllTunnelServers()
	}
	data := make([]fiber.Map, 0, len(list))
	for _, s := range list {
		data = append(data, fiber.Map{
			"id":         s.ID,
			"name":       s.Name,
			"base_url":   s.BaseURL,
			"is_default": s.IsDefault,
			"order":      s.Order,
			"created_at": s.CreatedAt,
		})
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"data":  data,
	})
}

// TunnelServerCreateServer adds a tunnel server to the list (Redock JWT). Body: name, base_url, is_default?, order?.
func TunnelServerCreateServer(c *fiber.Ctx) error {
	if _, ok := requireRedockJWT(c); !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   "Authorization required (Redock JWT)",
		})
	}
	var body struct {
		Name      string `json:"name"`
		BaseURL   string `json:"base_url"`
		IsDefault *bool  `json:"is_default"`
		Order     *int   `json:"order"`
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = "Tunnel Server"
	}
	baseURL := strings.TrimSpace(body.BaseURL)
	s := &tunnel_server.TunnelServer{
		Name:      name,
		BaseURL:   baseURL,
		IsDefault: false,
		Order:     0,
	}
	if body.IsDefault != nil {
		s.IsDefault = *body.IsDefault
	}
	if body.Order != nil {
		s.Order = *body.Order
	}
	all := tunnel_server.AllTunnelServers()
	if len(all) == 0 {
		s.IsDefault = true
	}
	if err := tunnel_server.CreateTunnelServer(s); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}
	if s.IsDefault {
		_ = tunnel_server.SetDefaultTunnelServer(s.ID)
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"data": fiber.Map{
			"id":         s.ID,
			"name":       s.Name,
			"base_url":   s.BaseURL,
			"is_default": s.IsDefault,
			"order":      s.Order,
			"created_at": s.CreatedAt,
		},
	})
}

// TunnelServerUpdateServer updates a tunnel server (Redock JWT). Body: name?, is_default?.
func TunnelServerUpdateServer(c *fiber.Ctx) error {
	if _, ok := requireRedockJWT(c); !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   "Authorization required (Redock JWT)",
		})
	}
	idStr := c.Params("id")
	if idStr == "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   "id required",
		})
	}
	id, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   "invalid id",
		})
	}
	s, err := tunnel_server.FindTunnelServerByID(uint(id))
	if err != nil || s == nil {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{
			"error": true,
			"msg":   "server not found",
		})
	}
	var body struct {
		Name      *string `json:"name"`
		IsDefault *bool   `json:"is_default"`
		Order     *int    `json:"order"`
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}
	if body.Name != nil {
		s.Name = strings.TrimSpace(*body.Name)
		if s.Name == "" {
			s.Name = "Tunnel Server"
		}
	}
	if body.IsDefault != nil && *body.IsDefault {
		_ = tunnel_server.SetDefaultTunnelServer(s.ID)
		s.IsDefault = true
	}
	if body.Order != nil {
		s.Order = *body.Order
	}
	if err := tunnel_server.UpdateTunnelServer(s); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"data": fiber.Map{
			"id":         s.ID,
			"name":       s.Name,
			"base_url":   s.BaseURL,
			"is_default": s.IsDefault,
			"order":      s.Order,
			"created_at": s.CreatedAt,
		},
	})
}

// TunnelServerDeleteServer deletes a tunnel server from the list (Redock JWT).
func TunnelServerDeleteServer(c *fiber.Ctx) error {
	if _, ok := requireRedockJWT(c); !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   "Authorization required (Redock JWT)",
		})
	}
	idStr := c.Params("id")
	if idStr == "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   "id required",
		})
	}
	id, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   "invalid id",
		})
	}
	if err := tunnel_server.DeleteTunnelServerByID(uint(id)); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   "deleted",
	})
}

// TunnelCredentialList returns credentials for the current Redock user (has_token per base_url; token dönmez).
func TunnelCredentialList(c *fiber.Ctx) error {
	userID, ok := requireRedockJWT(c)
	if !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   "Authorization required (Redock JWT)",
		})
	}
	baseURL := c.Query("base_url")
	if baseURL != "" {
		cred := tunnel_server.CredentialByBaseURLAndUser(baseURL, userID)
		if cred == nil || cred.AccessToken == "" {
			return c.Status(fiber.StatusOK).JSON(fiber.Map{
				"error": false,
				"data":  fiber.Map{"base_url": baseURL, "has_token": false},
			})
		}
		return c.Status(fiber.StatusOK).JSON(fiber.Map{
			"error": false,
			"data": fiber.Map{
				"base_url":     baseURL,
				"has_token":    true,
				"access_token": cred.AccessToken,
			},
		})
	}
	all := tunnel_server.AllTunnelServers()
	type credItem struct {
		BaseURL  string `json:"base_url"`
		HasToken bool   `json:"has_token"`
	}
	out := make([]credItem, 0, len(all))
	for _, s := range all {
		cred := tunnel_server.CredentialByBaseURLAndUser(s.BaseURL, userID)
		out = append(out, credItem{
			BaseURL:  s.BaseURL,
			HasToken: cred != nil && cred.AccessToken != "",
		})
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"data":  out,
	})
}

// TunnelAuthPrepare (JWT) creates a one-time state and returns callback_url for OAuth redirect. Body: server_id, client_redirect (frontend URL to redirect after callback).
func TunnelAuthPrepare(c *fiber.Ctx) error {
	userID, ok := requireRedockJWT(c)
	if !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   "Authorization required (Redock JWT)",
		})
	}
	var body struct {
		ServerID       uint   `json:"server_id"`
		ClientRedirect string `json:"client_redirect"`
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	if body.ServerID == 0 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "server_id required"})
	}
	_, err := tunnel_server.FindTunnelServerByID(body.ServerID)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "invalid server_id"})
	}
	state := tunnel_server.PutAuthState(userID, body.ServerID, strings.TrimSpace(body.ClientRedirect))
	callbackURL := c.Protocol() + "://" + c.Hostname() + "/api/v1/tunnel/auth/callback?state=" + state
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"data":  fiber.Map{"callback_url": callbackURL, "state": state},
	})
}

// TunnelAuthCallback (no auth) receives redirect from tunnel login page: state, tunnel_token, tunnel_base_url. Saves credential and redirects to client_redirect (proxy client page).
// Token is read from raw query and decoded without converting + to space, so JWT is stored exactly as issued by the external tunnel server.
func TunnelAuthCallback(c *fiber.Ctx) error {
	state := strings.TrimSpace(c.Query("state"))
	// Raw query'den tunnel_token al; Query() + karakterini boşluğa çevirir, JWT bozulmasın diye sadece %xx decode
	tokenRaw := string(c.Context().QueryArgs().Peek("tunnel_token"))
	if tokenRaw != "" {
		if decoded, err := url.PathUnescape(tokenRaw); err == nil {
			tokenRaw = decoded
		}
	}
	token := strings.TrimSpace(tokenRaw)
	baseURL := strings.TrimSpace(c.Query("tunnel_base_url"))
	if state == "" || token == "" || baseURL == "" {
		return c.Status(fiber.StatusBadRequest).SendString("state, tunnel_token and tunnel_base_url are required")
	}
	auth := tunnel_server.GetAuthState(state)
	if auth == nil {
		return c.Status(fiber.StatusBadRequest).SendString("Invalid or expired state. Please try Connect again from the Tunnel Proxy Client page.")
	}
	server, err := tunnel_server.FindTunnelServerByID(auth.ServerID)
	if err != nil || server == nil {
		return c.Status(fiber.StatusBadRequest).SendString("Server not found")
	}
	effectiveBaseURL := strings.TrimSpace(server.BaseURL)
	if effectiveBaseURL == "" {
		effectiveBaseURL = baseURL
	}
	cred := &tunnel_server.TunnelServerCredential{
		BaseURL:     effectiveBaseURL,
		AccessToken: token,
		UserID:      auth.UserID,
	}
	if err := tunnel_server.SaveCredential(cred); err != nil {
		return c.Status(fiber.StatusInternalServerError).SendString("Failed to save token")
	}
	redirectTo := auth.ClientRedirect
	if redirectTo == "" {
		redirectTo = c.Protocol() + "://" + c.Hostname() + "/#/tunnel-proxy-client?server=" + strconv.FormatUint(uint64(auth.ServerID), 10)
	}
	return c.Redirect(redirectTo, fiber.StatusFound)
}

// TunnelCredentialSave saves a tunnel credential for the current user (Redock JWT). Body: base_url, access_token, refresh_token?, expires_at?.
func TunnelCredentialSave(c *fiber.Ctx) error {
	userID, ok := requireRedockJWT(c)
	if !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": true,
			"msg":   "Authorization required (Redock JWT)",
		})
	}
	var body struct {
		BaseURL      string `json:"base_url"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresAt    string `json:"expires_at"`
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}
	baseURL := strings.TrimSpace(body.BaseURL)
	if baseURL == "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": true,
			"msg":   "base_url required",
		})
	}
	var expiresAt time.Time
	if body.ExpiresAt != "" {
		if t, err := time.Parse(time.RFC3339, body.ExpiresAt); err == nil {
			expiresAt = t
		}
	}
	cred := &tunnel_server.TunnelServerCredential{
		BaseURL:      baseURL,
		AccessToken:  strings.TrimSpace(body.AccessToken),
		RefreshToken: strings.TrimSpace(body.RefreshToken),
		ExpiresAt:    expiresAt,
		UserID:       userID,
	}
	if err := tunnel_server.SaveCredential(cred); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": true,
			"msg":   err.Error(),
		})
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"msg":   "saved",
	})
}

// maxDomainsPerUser caps how many domains one tunnel user may hold. Each domain
// takes public ports, gateway routes and a DNS record on the server.
const maxDomainsPerUser = 10

// validTunnelProtocol accepts "", "all" and "+"-joined http/https/tcp/udp.
func validTunnelProtocol(p string) bool {
	p = strings.ToLower(strings.TrimSpace(p))
	if p == "" || p == "all" {
		return true
	}
	for _, part := range strings.Split(p, "+") {
		switch part {
		case "http", "https", "tcp", "udp":
		default:
			return false
		}
	}
	return true
}
