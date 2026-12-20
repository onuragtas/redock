package controllers

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"redock/pkg/middleware"
	"redock/tunnel_server"

	"github.com/gofiber/fiber/v2"
)

// agentOnlineWindow: an agent seen within this window is considered "online".
const agentOnlineWindow = 90 * time.Second

// ---------------------------------------------------------------------------
// Agent-facing endpoints (called by enrolled devices). Public routes, but every
// call except enroll needs the agent's id and secret, and enroll needs a
// one-time code the admin made.
// ---------------------------------------------------------------------------

// agentFromRequest authenticates X-Agent-Id + X-Agent-Secret.
func agentFromRequest(c *fiber.Ctx) (*tunnel_server.TunnelAgent, bool) {
	id, err := strconv.ParseUint(strings.TrimSpace(c.Get("X-Agent-Id")), 10, 32)
	if err != nil {
		return nil, false
	}
	a, err := tunnel_server.AuthenticateAgent(uint(id), c.Get("X-Agent-Secret"))
	if err != nil {
		return nil, false
	}
	return a, true
}

// TunnelAgentEnroll handles POST /tunnel/agent/enroll.
// Body: { code, client_id, hostname, os_user, version }. Returns the agent id
// and secret; the secret is shown only in this response.
func TunnelAgentEnroll(c *fiber.Ctx) error {
	if !tunnel_server.AllowAgentEnroll(middleware.ClientIP(c)) {
		return c.Status(fiber.StatusTooManyRequests).JSON(fiber.Map{"error": true, "msg": "too many attempts, try again later"})
	}
	var body struct {
		Code     string `json:"code"`
		ClientID string `json:"client_id"`
		Hostname string `json:"hostname"`
		OSUser   string `json:"os_user"`
		Version  string `json:"version"`
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "invalid request"})
	}
	agent, secret, err := tunnel_server.EnrollAgent(body.Code, body.ClientID, body.Hostname, body.OSUser, body.Version)
	if err != nil {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{
		"error": false,
		"data":  fiber.Map{"agent_id": agent.ID, "agent_secret": secret},
	})
}

// TunnelAgentToken handles POST /tunnel/agent/token (X-Agent-Id + X-Agent-Secret).
// Returns a short-lived daemon token that can bind only this agent's domains.
func TunnelAgentToken(c *fiber.Ctx) error {
	if !tunnel_server.AllowAgentToken(middleware.ClientIP(c)) {
		return c.Status(fiber.StatusTooManyRequests).JSON(fiber.Map{"error": true, "msg": "too many requests"})
	}
	agent, ok := agentFromRequest(c)
	if !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": true, "msg": "invalid agent credentials"})
	}
	var body struct {
		Hostname string `json:"hostname"`
		OSUser   string `json:"os_user"`
		Version  string `json:"version"`
	}
	_ = c.BodyParser(&body)
	if v := strings.TrimSpace(body.Version); v != "" && len(v) <= 32 {
		agent.Version = v
	}
	tunnel_server.TouchAgent(agent)
	token, err := tunnel_server.GenerateAgentToken(agent)
	if err != nil {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{"error": false, "data": fiber.Map{"daemon_token": token}})
}

// TunnelAgentAssignments handles GET /tunnel/agent/assignments (X-Agent-Id + X-Agent-Secret).
// Returns the agent's active assignments so it can reconcile its tunnels.
func TunnelAgentAssignments(c *fiber.Ctx) error {
	if !tunnel_server.AllowAgentToken(middleware.ClientIP(c)) {
		return c.Status(fiber.StatusTooManyRequests).JSON(fiber.Map{"error": true, "msg": "too many requests"})
	}
	agent, ok := agentFromRequest(c)
	if !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": true, "msg": "invalid agent credentials"})
	}
	tunnel_server.TouchAgent(agent)
	out := make([]*tunnel_server.TunnelAgentAssignment, 0)
	for _, a := range tunnel_server.AssignmentsByAgentID(agent.ID) {
		if a.Enabled && !a.Expired() {
			out = append(out, a)
		}
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{"error": false, "data": out})
}

// ---------------------------------------------------------------------------
// Admin-facing endpoints. Routes sit behind JWTProtected + AdminOnly.
// ---------------------------------------------------------------------------

func agentToMap(a *tunnel_server.TunnelAgent) fiber.Map {
	return fiber.Map{
		"id":           a.ID,
		"client_id":    a.ClientID,
		"hostname":     a.Hostname,
		"os_user":      a.OSUser,
		"label":        a.DisplayLabel(),
		"version":      a.Version,
		"last_seen_at": a.LastSeenAt,
		"online":       time.Since(a.LastSeenAt) <= agentOnlineWindow,
		"enrolled":     a.SecretHash != "",
		"created_at":   a.CreatedAt,
	}
}

// TunnelCreateAgentEnrollment handles POST /tunnel/agents/enrollments. Body: { label }.
// Returns a one-time code to type on the device within 10 minutes.
func TunnelCreateAgentEnrollment(c *fiber.Ctx) error {
	var body struct {
		Label string `json:"label"`
	}
	_ = c.BodyParser(&body)
	code, expires, err := tunnel_server.CreateAgentEnrollment(body.Label)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	return c.JSON(fiber.Map{"error": false, "data": fiber.Map{"code": code, "expires_at": expires}})
}

// TunnelListAgents handles GET /tunnel/agents.
func TunnelListAgents(c *fiber.Ctx) error {
	agents := tunnel_server.AllAgents()
	data := make([]fiber.Map, 0, len(agents))
	for _, a := range agents {
		data = append(data, agentToMap(a))
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{"error": false, "data": data})
}

func uintParam(c *fiber.Ctx, name string) (uint, bool) {
	v, err := strconv.ParseUint(c.Params(name), 10, 32)
	if err != nil || v == 0 {
		return 0, false
	}
	return uint(v), true
}

// TunnelDeleteAgent handles DELETE /tunnel/agents/:id. Revokes the agent and
// removes its assignments and their domains.
func TunnelDeleteAgent(c *fiber.Ctx) error {
	id, ok := uintParam(c, "id")
	if !ok {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "invalid id"})
	}
	if err := tunnel_server.DeleteAgentByID(id); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{"error": false, "msg": "deleted"})
}

// TunnelListAgentAssignments handles GET /tunnel/agents/:id/assignments.
func TunnelListAgentAssignments(c *fiber.Ctx) error {
	id, ok := uintParam(c, "id")
	if !ok {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "invalid id"})
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{"error": false, "data": tunnel_server.AssignmentsByAgentID(id)})
}

// agentAssignmentBody is the create/update payload for an assignment. The domain
// is generated on create, never supplied.
type agentAssignmentBody struct {
	LocalHttpIp              string `json:"local_http_ip"`
	LocalHttpPort            int    `json:"local_http_port"`
	LocalTcpIp               string `json:"local_tcp_ip"`
	LocalTcpPort             int    `json:"local_tcp_port"`
	LocalUdpIp               string `json:"local_udp_ip"`
	LocalUdpPort             int    `json:"local_udp_port"`
	SourceBindIp             string `json:"source_bind_ip"`
	HostRewrite              string `json:"host_rewrite"`
	KeepaliveIntervalSeconds int    `json:"keepalive_interval_seconds"`
	AutoConnect              *bool  `json:"auto_connect"`
	Enabled                  *bool  `json:"enabled"`
	// TTLMinutes opens the port for this long (0 = until closed; capped at 7 days).
	// On update it restarts the window; omit it to keep the current one.
	TTLMinutes *int `json:"ttl_minutes"`
	// AllowedIPs restricts who can reach the public port (IPs/CIDRs).
	AllowedIPs *[]string `json:"allowed_ips"`
}

// protocolForAssignment derives the tunnel protocol from which local targets are
// set, as a "+"-joined combination (e.g. "http+tcp"). All three → "all".
func protocolForAssignment(b *agentAssignmentBody) string {
	parts := make([]string, 0, 3)
	if b.LocalHttpPort > 0 {
		parts = append(parts, "http")
	}
	if b.LocalTcpPort > 0 {
		parts = append(parts, "tcp")
	}
	if b.LocalUdpPort > 0 {
		parts = append(parts, "udp")
	}
	if len(parts) == 0 || len(parts) == 3 {
		return "all"
	}
	return strings.Join(parts, "+")
}

func validPort(p int) bool { return p >= 0 && p <= 65535 }

func validateAssignmentBody(b *agentAssignmentBody) error {
	if !validPort(b.LocalHttpPort) || !validPort(b.LocalTcpPort) || !validPort(b.LocalUdpPort) {
		return fmt.Errorf("invalid port")
	}
	if b.HostRewrite != "" && !hostRewriteOK(b.HostRewrite) {
		return fmt.Errorf("invalid host_rewrite")
	}
	if b.TTLMinutes != nil && *b.TTLMinutes < 0 {
		return fmt.Errorf("ttl_minutes must be 0 or more")
	}
	return nil
}

func hostRewriteOK(h string) bool {
	if len(h) > 253 {
		return false
	}
	for _, r := range h {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == ':', r == '_':
		default:
			return false
		}
	}
	return true
}

func applyAssignmentBody(a *tunnel_server.TunnelAgentAssignment, b *agentAssignmentBody) {
	a.LocalHttpIp = strings.TrimSpace(b.LocalHttpIp)
	a.LocalHttpPort = b.LocalHttpPort
	a.LocalTcpIp = strings.TrimSpace(b.LocalTcpIp)
	a.LocalTcpPort = b.LocalTcpPort
	a.LocalUdpIp = strings.TrimSpace(b.LocalUdpIp)
	a.LocalUdpPort = b.LocalUdpPort
	a.SourceBindIp = strings.TrimSpace(b.SourceBindIp)
	a.HostRewrite = strings.TrimSpace(b.HostRewrite)
	a.KeepaliveIntervalSeconds = b.KeepaliveIntervalSeconds
	if b.AutoConnect != nil {
		a.AutoConnect = *b.AutoConnect
	}
	if b.Enabled != nil {
		a.Enabled = *b.Enabled
	}
	if b.TTLMinutes != nil {
		a.ExpiresAt = tunnel_server.ClampAssignmentTTL(time.Duration(*b.TTLMinutes) * time.Minute)
	} else if a.Enabled && a.AutoConnect && a.Expired() {
		// Re-opening an assignment whose window already ended, without a new
		// TTL: "keep the current window" would close it again on the next
		// cleanup pass, seconds later. Start a fresh default window instead.
		a.ExpiresAt = tunnel_server.ClampAssignmentTTL(defaultReopenTTL)
	}
}

// defaultReopenTTL is the window given to an expired assignment that is
// opened again without an explicit ttl_minutes (same as the UI's default).
const defaultReopenTTL = 60 * time.Minute

func assignmentTargets(a *tunnel_server.TunnelAgentAssignment) string {
	var parts []string
	if a.LocalHttpPort > 0 {
		parts = append(parts, fmt.Sprintf("http %s:%d", a.LocalHttpIp, a.LocalHttpPort))
	}
	if a.LocalTcpPort > 0 {
		parts = append(parts, fmt.Sprintf("tcp %s:%d", a.LocalTcpIp, a.LocalTcpPort))
	}
	if a.LocalUdpPort > 0 {
		parts = append(parts, fmt.Sprintf("udp %s:%d", a.LocalUdpIp, a.LocalUdpPort))
	}
	return strings.Join(parts, ", ")
}

func notifyAssignment(a *tunnel_server.TunnelAgentAssignment, what string) {
	label := fmt.Sprintf("agent %d", a.AgentID)
	if ag, err := tunnel_server.FindAgentByID(a.AgentID); err == nil && ag != nil {
		label = ag.DisplayLabel()
	}
	detail := fmt.Sprintf("%s on %s: %s.", a.Domain, label, assignmentTargets(a))
	if a.ExpiresAt != nil {
		detail += " Closes at " + a.ExpiresAt.Format(time.RFC1123) + "."
	}
	if len(a.AllowedIPs) > 0 {
		detail += " Reachable only from " + strings.Join(a.AllowedIPs, ", ") + "."
	} else {
		detail += " Reachable from anywhere."
	}
	tunnel_server.NotifyTunnelEvent(fmt.Sprintf("tunnel-assignment-%s:%d:%d", what, a.ID, time.Now().Unix()), "Tunnel port "+what, detail)
}

// TunnelCreateAgentAssignment handles POST /tunnel/agents/:id/assignments.
func TunnelCreateAgentAssignment(c *fiber.Ctx) error {
	id, ok := uintParam(c, "id")
	if !ok {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "invalid id"})
	}
	agent, err := tunnel_server.FindAgentByID(id)
	if err != nil || agent == nil || agent.Revoked || agent.SecretHash == "" {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": true, "msg": "agent not found"})
	}
	var body agentAssignmentBody
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	if body.LocalHttpPort <= 0 && body.LocalTcpPort <= 0 && body.LocalUdpPort <= 0 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "at least one local target (HTTP/TCP/UDP ip+port) required"})
	}
	if err := validateAssignmentBody(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	var allowed []string
	if body.AllowedIPs != nil {
		if allowed, err = tunnel_server.NormalizeAllowedIPs(*body.AllowedIPs); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
		}
	}
	d, err := createManagedTunnelDomain(0, agent.ID, protocolForAssignment(&body), allowed)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	a := &tunnel_server.TunnelAgentAssignment{AgentID: agent.ID, Domain: d.FullDomain, Enabled: true, AllowedIPs: allowed}
	applyAssignmentBody(a, &body)
	if err := tunnel_server.CreateAssignment(a); err != nil {
		_ = tunnel_server.DeleteDomainFully(d)
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	if a.Enabled && a.AutoConnect {
		notifyAssignment(a, "opened")
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{"error": false, "data": a})
}

// assignmentOfAgent loads :asgId and checks it belongs to agent :id.
func assignmentOfAgent(c *fiber.Ctx) (*tunnel_server.TunnelAgentAssignment, error) {
	agentID, ok := uintParam(c, "id")
	if !ok {
		return nil, fmt.Errorf("invalid id")
	}
	asgID, ok := uintParam(c, "asgId")
	if !ok {
		return nil, fmt.Errorf("invalid assignment id")
	}
	a, err := tunnel_server.FindAssignmentByID(asgID)
	if err != nil || a == nil || a.AgentID != agentID {
		return nil, fmt.Errorf("assignment not found")
	}
	return a, nil
}

// TunnelUpdateAgentAssignment handles PUT /tunnel/agents/:id/assignments/:asgId.
func TunnelUpdateAgentAssignment(c *fiber.Ctx) error {
	a, err := assignmentOfAgent(c)
	if err != nil {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	// Start from the stored values so a partial update (e.g. only auto_connect)
	// leaves the other fields as they are instead of zeroing them.
	body := agentAssignmentBody{
		LocalHttpIp:              a.LocalHttpIp,
		LocalHttpPort:            a.LocalHttpPort,
		LocalTcpIp:               a.LocalTcpIp,
		LocalTcpPort:             a.LocalTcpPort,
		LocalUdpIp:               a.LocalUdpIp,
		LocalUdpPort:             a.LocalUdpPort,
		SourceBindIp:             a.SourceBindIp,
		HostRewrite:              a.HostRewrite,
		KeepaliveIntervalSeconds: a.KeepaliveIntervalSeconds,
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	if err := validateAssignmentBody(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	wasOpen := a.Enabled && a.AutoConnect && !a.Expired()
	applyAssignmentBody(a, &body)
	if body.AllowedIPs != nil {
		allowed, err := tunnel_server.NormalizeAllowedIPs(*body.AllowedIPs)
		if err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
		}
		a.AllowedIPs = allowed
		if d := tunnel_server.FindDomainByFullDomain(a.Domain); d != nil {
			if err := tunnel_server.SetTunnelDomainAllowedIPs(d, allowed); err != nil {
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": true, "msg": "apply allowed IPs: " + err.Error()})
			}
		}
	}
	if err := tunnel_server.UpdateAssignment(a); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	isOpen := a.Enabled && a.AutoConnect && !a.Expired()
	// Closing drops the live tunnel at once (the daemon also refuses re-binds).
	if !isOpen && a.Domain != "" {
		tunnel_server.DisconnectDomain(a.Domain)
	}
	switch {
	case isOpen && !wasOpen:
		notifyAssignment(a, "opened")
	case !isOpen && wasOpen:
		notifyAssignment(a, "closed")
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{"error": false, "data": a})
}

// TunnelDeleteAgentAssignment handles DELETE /tunnel/agents/:id/assignments/:asgId.
func TunnelDeleteAgentAssignment(c *fiber.Ctx) error {
	a, err := assignmentOfAgent(c)
	if err != nil {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	if d := tunnel_server.FindDomainByFullDomain(a.Domain); d != nil {
		_ = tunnel_server.DeleteDomainFully(d)
	}
	if err := tunnel_server.DeleteAssignmentByID(a.ID); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	if a.Enabled && a.AutoConnect && !a.Expired() {
		notifyAssignment(a, "closed")
	}
	return c.Status(fiber.StatusOK).JSON(fiber.Map{"error": false, "msg": "deleted"})
}
