package controllers

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"strconv"
	"strings"
	"sync"
	"time"

	"redock/tunnel_server"
	"redock/tunnel_server/client"

	"github.com/gofiber/fiber/v2"
)

// Device side of the agent feature: this Redock, once enrolled with a tunnel
// server by a one-time code, opens the tunnels that server's admin assigns to
// it, but only to targets on this device's own allowlist.

const (
	agentPollInterval = 20 * time.Second
	agentHTTPTimeout  = 20 * time.Second
	agentVersion      = "redock"
	// agentMaxKeepalive caps the tunnel keepalive for agents (which usually sit
	// behind NAT/firewall) so conntrack never drops the idle return path.
	agentMaxKeepalive = 5 * time.Second
)

var agentHTTPClient = &http.Client{Timeout: agentHTTPTimeout}

// agentTunnel is one running agent-managed tunnel.
type agentTunnel struct {
	sig  string        // assignment signature; a change triggers a restart
	stop chan struct{} // closed to stop the reconnect loop
}

var (
	agentTunnelsMu sync.Mutex
	agentTunnels   = map[string]*agentTunnel{}

	agentLoopMu   sync.Mutex
	agentLoopStop chan struct{} // closed to stop the running loop; nil when none
)

// StartTunnelAgents starts the agent loop if this device is enrolled. It does
// nothing otherwise: a device never registers itself anywhere on its own.
func StartTunnelAgents() {
	enr := tunnel_server.GetAgentLocal()
	if enr == nil || enr.AgentID == 0 || enr.Secret == "" || enr.ServerURL == "" {
		return
	}
	restartAgentLoop()
}

// restartAgentLoop stops any running loop and its tunnels and starts a new one
// from the stored enrollment.
func restartAgentLoop() {
	stopAgentLoop()
	stop := make(chan struct{})
	agentLoopMu.Lock()
	agentLoopStop = stop
	agentLoopMu.Unlock()
	go agentLoop(stop)
}

func stopAgentLoop() {
	agentLoopMu.Lock()
	if agentLoopStop != nil {
		close(agentLoopStop)
		agentLoopStop = nil
	}
	agentLoopMu.Unlock()
	agentTunnelsMu.Lock()
	for domain, t := range agentTunnels {
		close(t.stop)
		delete(agentTunnels, domain)
	}
	agentTunnelsMu.Unlock()
}

func agentIdentity() (hostname, osUser string) {
	hostname, _ = os.Hostname()
	if u, err := user.Current(); err == nil {
		osUser = u.Username
	}
	return hostname, osUser
}

func ensureAgentTunnel(domain, sig string, cfg client.Config) {
	agentTunnelsMu.Lock()
	defer agentTunnelsMu.Unlock()
	if t := agentTunnels[domain]; t != nil {
		if t.sig == sig {
			return
		}
		close(t.stop)
		delete(agentTunnels, domain)
	}
	stopRunnersForDomainExcept(domain, "")
	log.Printf("tunnel agent: opening %s", domain)
	t := &agentTunnel{sig: sig, stop: make(chan struct{})}
	agentTunnels[domain] = t
	go func() { _ = client.RunWithReconnect(cfg, t.stop) }()
}

func stopAgentTunnel(domain string) {
	agentTunnelsMu.Lock()
	defer agentTunnelsMu.Unlock()
	if t := agentTunnels[domain]; t != nil {
		close(t.stop)
		delete(agentTunnels, domain)
		log.Printf("tunnel agent: closing %s", domain)
	}
}

// agentLoop reconciles the server's assignments into running tunnels.
func agentLoop(stop chan struct{}) {
	mine := map[string]bool{}
	sleep := func() bool {
		select {
		case <-stop:
			return false
		case <-time.After(agentPollInterval):
			return true
		}
	}
	for {
		select {
		case <-stop:
			return
		default:
		}
		enr := tunnel_server.GetAgentLocal()
		if enr == nil {
			return
		}
		assignments, err := agentFetchAssignments(enr)
		if err != nil {
			log.Printf("tunnel agent: assignments: %v", err)
			if !sleep() {
				return
			}
			continue
		}
		want := map[string]bool{}
		for _, a := range assignments {
			if !a.Enabled || !a.AutoConnect || strings.TrimSpace(a.Domain) == "" {
				continue
			}
			cfg, err := assignmentToConfig(enr, a)
			if err != nil {
				log.Printf("tunnel agent: not opening %s: %v", a.Domain, err)
				continue
			}
			want[a.Domain] = true
			ensureAgentTunnel(a.Domain, assignmentSignature(a), cfg)
		}
		for domain := range mine {
			if !want[domain] {
				stopAgentTunnel(domain)
			}
		}
		mine = want
		if !sleep() {
			return
		}
	}
}

// assignmentToConfig builds a client.Config for an assignment, refusing any
// target not on this device's allowlist. The server's source-bind choice is
// ignored: which local interface to dial from is the device's business.
func assignmentToConfig(enr *tunnel_server.TunnelAgentLocal, a *tunnel_server.TunnelAgentAssignment) (client.Config, error) {
	targets := []struct {
		ip   string
		port int
	}{{a.LocalHttpIp, a.LocalHttpPort}, {a.LocalTcpIp, a.LocalTcpPort}, {a.LocalUdpIp, a.LocalUdpPort}}
	for _, t := range targets {
		if t.port <= 0 {
			continue
		}
		if !tunnel_server.TargetAllowed(enr.AllowedTargets, t.ip, t.port) {
			return client.Config{}, fmt.Errorf("target %s is not in this device's allowed targets",
				net.JoinHostPort(strings.TrimSpace(t.ip), strconv.Itoa(t.port)))
		}
	}
	localHTTP := joinHostPortIf(a.LocalHttpIp, a.LocalHttpPort)
	localTCP := joinHostPortIf(a.LocalTcpIp, a.LocalTcpPort)
	localUDP := joinHostPortIf(a.LocalUdpIp, a.LocalUdpPort)
	if localHTTP == "" && localTCP == "" && localUDP == "" {
		return client.Config{}, fmt.Errorf("no local target")
	}
	serverDaemon := daemonAddrForBaseURL(enr.ServerURL)
	if serverDaemon == "" {
		return client.Config{}, fmt.Errorf("invalid server url")
	}
	serverHost, _, _ := net.SplitHostPort(serverDaemon)
	keepalive := time.Duration(a.KeepaliveIntervalSeconds) * time.Second
	if keepalive <= 0 || keepalive > agentMaxKeepalive {
		keepalive = agentMaxKeepalive
	}
	return client.Config{
		ServerAddr: serverDaemon,
		TokenProvider: func() (string, error) {
			cur := tunnel_server.GetAgentLocal()
			if cur == nil {
				return "", fmt.Errorf("not enrolled")
			}
			return agentToken(cur)
		},
		Domain:            a.Domain,
		LocalHttpAddr:     localHTTP,
		LocalTCPAddr:      localTCP,
		LocalUDPAddr:      localUDP,
		HostRewrite:       strings.TrimSpace(a.HostRewrite),
		KeepaliveInterval: keepalive,
		UseTLS:            true,
		TLSServerName:     serverHost,
	}, nil
}

func joinHostPortIf(ip string, port int) string {
	ip = strings.TrimSpace(ip)
	if ip == "" || port <= 0 {
		return ""
	}
	return net.JoinHostPort(ip, strconv.Itoa(port))
}

func assignmentSignature(a *tunnel_server.TunnelAgentAssignment) string {
	return fmt.Sprintf("%s|%s:%d|%s:%d|%s:%d|%s|%d",
		a.Domain,
		a.LocalHttpIp, a.LocalHttpPort,
		a.LocalTcpIp, a.LocalTcpPort,
		a.LocalUdpIp, a.LocalUdpPort,
		a.HostRewrite, a.KeepaliveIntervalSeconds)
}

func agentServerURL(enr *tunnel_server.TunnelAgentLocal, path string) string {
	return strings.TrimSuffix(enr.ServerURL, "/") + path
}

// agentToken asks the server for a fresh daemon token.
func agentToken(enr *tunnel_server.TunnelAgentLocal) (string, error) {
	hostname, osUser := agentIdentity()
	out, status, err := agentHTTP("POST", agentServerURL(enr, "/api/v1/tunnel/agent/token"), enr,
		map[string]interface{}{"hostname": hostname, "os_user": osUser, "version": agentVersion})
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("token status %d", status)
	}
	data, _ := out["data"].(map[string]interface{})
	token, _ := data["daemon_token"].(string)
	if token == "" {
		return "", fmt.Errorf("no daemon_token in response")
	}
	return token, nil
}

func agentFetchAssignments(enr *tunnel_server.TunnelAgentLocal) ([]*tunnel_server.TunnelAgentAssignment, error) {
	out, status, err := agentHTTP("GET", agentServerURL(enr, "/api/v1/tunnel/agent/assignments"), enr, nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("assignments status %d", status)
	}
	raw, _ := json.Marshal(out["data"])
	var list []*tunnel_server.TunnelAgentAssignment
	_ = json.Unmarshal(raw, &list)
	return list, nil
}

func agentHTTP(method, target string, enr *tunnel_server.TunnelAgentLocal, body interface{}) (map[string]interface{}, int, error) {
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, target, rdr)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if enr != nil && enr.AgentID != 0 {
		req.Header.Set("X-Agent-Id", strconv.FormatUint(uint64(enr.AgentID), 10))
		req.Header.Set("X-Agent-Secret", enr.Secret)
	}
	resp, err := agentHTTPClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out map[string]interface{}
	_ = json.Unmarshal(raw, &out)
	return out, resp.StatusCode, nil
}

func randomClientID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("client-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// ---------------------------------------------------------------------------
// Device panel endpoints (routes sit behind JWTProtected + AdminOnly).
// ---------------------------------------------------------------------------

func agentLocalToMap(enr *tunnel_server.TunnelAgentLocal) fiber.Map {
	if enr == nil {
		return fiber.Map{"enrolled": false, "allowed_targets": []string{}, "open_tunnels": []string{}}
	}
	agentTunnelsMu.Lock()
	open := make([]string, 0, len(agentTunnels))
	for d := range agentTunnels {
		open = append(open, d)
	}
	agentTunnelsMu.Unlock()
	targets := enr.AllowedTargets
	if targets == nil {
		targets = []string{}
	}
	return fiber.Map{
		"enrolled":        true,
		"server_url":      enr.ServerURL,
		"agent_id":        enr.AgentID,
		"allowed_targets": targets,
		"open_tunnels":    open,
	}
}

// TunnelLocalAgentStatus handles GET /tunnel/client/agent.
func TunnelLocalAgentStatus(c *fiber.Ctx) error {
	return c.JSON(fiber.Map{"error": false, "data": agentLocalToMap(tunnel_server.GetAgentLocal())})
}

// TunnelLocalAgentEnroll handles POST /tunnel/client/agent/enroll.
// Body: { server_url, code, allowed_targets }. Enrolls this device with the
// server using the admin's one-time code and starts the agent.
func TunnelLocalAgentEnroll(c *fiber.Ctx) error {
	var body struct {
		ServerURL      string   `json:"server_url"`
		Code           string   `json:"code"`
		AllowedTargets []string `json:"allowed_targets"`
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "invalid request"})
	}
	u, err := url.Parse(strings.TrimSpace(body.ServerURL))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "server_url must be an https:// URL"})
	}
	serverURL := u.Scheme + "://" + u.Host
	targets, err := tunnel_server.NormalizeAllowedTargets(body.AllowedTargets)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	hostname, osUser := agentIdentity()
	out, status, err := agentHTTP("POST", serverURL+"/api/v1/tunnel/agent/enroll", nil, map[string]interface{}{
		"code":      strings.TrimSpace(body.Code),
		"client_id": randomClientID(),
		"hostname":  hostname,
		"os_user":   osUser,
		"version":   agentVersion,
	})
	if err != nil {
		return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{"error": true, "msg": "could not reach the tunnel server: " + err.Error()})
	}
	if status != http.StatusOK {
		msg, _ := out["msg"].(string)
		if msg == "" {
			msg = fmt.Sprintf("enrollment refused (status %d)", status)
		}
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": msg})
	}
	data, _ := out["data"].(map[string]interface{})
	idF, _ := data["agent_id"].(float64)
	secret, _ := data["agent_secret"].(string)
	if idF <= 0 || secret == "" {
		return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{"error": true, "msg": "unexpected enrollment response"})
	}
	enr := &tunnel_server.TunnelAgentLocal{ServerURL: serverURL, AgentID: uint(idF), Secret: secret, AllowedTargets: targets}
	if err := tunnel_server.SaveAgentLocal(enr); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	if tunnel_server.FeatureEnabled {
		restartAgentLoop()
	}
	return c.JSON(fiber.Map{"error": false, "data": agentLocalToMap(enr)})
}

// TunnelLocalAgentSetTargets handles PUT /tunnel/client/agent/allowed-targets.
// Body: { allowed_targets }. Takes effect on the next poll; tunnels to targets
// no longer allowed are closed.
func TunnelLocalAgentSetTargets(c *fiber.Ctx) error {
	enr := tunnel_server.GetAgentLocal()
	if enr == nil {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": true, "msg": "this device is not enrolled"})
	}
	var body struct {
		AllowedTargets []string `json:"allowed_targets"`
	}
	if err := c.BodyParser(&body); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": "invalid request"})
	}
	targets, err := tunnel_server.NormalizeAllowedTargets(body.AllowedTargets)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	enr.AllowedTargets = targets
	if err := tunnel_server.SaveAgentLocal(enr); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	if tunnel_server.FeatureEnabled {
		restartAgentLoop()
	}
	return c.JSON(fiber.Map{"error": false, "data": agentLocalToMap(enr)})
}

// TunnelLocalAgentUnenroll handles DELETE /tunnel/client/agent. Stops the agent
// and forgets the enrollment on this device (the server admin should also
// delete the agent there).
func TunnelLocalAgentUnenroll(c *fiber.Ctx) error {
	stopAgentLoop()
	if err := tunnel_server.DeleteAgentLocal(); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": true, "msg": err.Error()})
	}
	return c.JSON(fiber.Map{"error": false, "data": agentLocalToMap(nil)})
}
