package tunnel_server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"redock/platform/memory"
)

const (
	// TableTunnelAgents stores remote clients ("agents") enrolled with this server.
	TableTunnelAgents = "tunnel_agents"
	// TableTunnelAgentAssignments stores the tunnel definitions an admin assigns to an agent.
	TableTunnelAgentAssignments = "tunnel_agent_assignments"

	// enrollmentTTL is how long an enrollment code can be used.
	enrollmentTTL = 10 * time.Minute
	// maxAssignmentTTL caps how long an assigned port stays open.
	maxAssignmentTTL = 7 * 24 * time.Hour
)

// TunnelAgent is a device the admin enrolled with a one-time code. It proves
// who it is with the secret it received at enrollment; the server keeps only
// the secret's hash. ClientID, Hostname and OSUser are descriptive only.
type TunnelAgent struct {
	memory.BaseEntity
	ClientID   string    `json:"client_id"`
	Hostname   string    `json:"hostname"`
	OSUser     string    `json:"os_user"`
	Version    string    `json:"version"`
	Label      string    `json:"label,omitempty"` // name the admin gave the enrollment code
	LastSeenAt time.Time `json:"last_seen_at"`
	// SecretHash is the SHA-256 of the agent secret (hex). Empty on agents that
	// registered before enrollment existed: those can never authenticate.
	SecretHash   string `json:"secret_hash"`
	TokenVersion int    `json:"token_version"`
	Revoked      bool   `json:"revoked"`
}

// TunnelAgentAssignment is a tunnel the admin assigns to an agent. The target
// (ip:port) is only a request: the agent opens it only if its own local
// allowlist permits that target.
type TunnelAgentAssignment struct {
	memory.BaseEntity
	AgentID                  uint   `json:"agent_id"`
	Domain                   string `json:"domain"` // full domain to bind on this server
	LocalHttpIp              string `json:"local_http_ip"`
	LocalHttpPort            int    `json:"local_http_port"`
	LocalTcpIp               string `json:"local_tcp_ip"`
	LocalTcpPort             int    `json:"local_tcp_port"`
	LocalUdpIp               string `json:"local_udp_ip"`
	LocalUdpPort             int    `json:"local_udp_port"`
	SourceBindIp             string `json:"source_bind_ip"`
	HostRewrite              string `json:"host_rewrite"`
	KeepaliveIntervalSeconds int    `json:"keepalive_interval_seconds"`
	AutoConnect              bool   `json:"auto_connect"`
	Enabled                  bool   `json:"enabled"`
	// ExpiresAt closes the tunnel automatically (nil = stays until closed).
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// AllowedIPs limits who may reach the public port (IPs/CIDRs); empty = everyone.
	AllowedIPs []string `json:"allowed_ips,omitempty"`
}

// Expired reports whether the assignment's open window has passed.
func (a *TunnelAgentAssignment) Expired() bool {
	return a.ExpiresAt != nil && !a.ExpiresAt.IsZero() && time.Now().After(*a.ExpiresAt)
}

// DisplayLabel returns a human-friendly identifier for the agent.
func (a *TunnelAgent) DisplayLabel() string {
	who := ""
	switch {
	case a.OSUser != "" && a.Hostname != "":
		who = a.OSUser + "@" + a.Hostname
	case a.Hostname != "":
		who = a.Hostname
	case a.OSUser != "":
		who = a.OSUser
	}
	switch {
	case a.Label != "" && who != "":
		return a.Label + " (" + who + ")"
	case a.Label != "":
		return a.Label
	case who != "":
		return who
	}
	return a.ClientID
}

// --- Enrollment codes (in memory: short-lived and single-use) ---

type enrollment struct {
	label     string
	expiresAt time.Time
}

var (
	enrollmentsMu sync.Mutex
	enrollments   = map[string]enrollment{} // sha256(code) -> enrollment
)

func hashSecret(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return strings.TrimRight(base32.StdEncoding.EncodeToString(b), "="), nil
}

// CreateAgentEnrollment returns a one-time code (valid for enrollmentTTL) the
// admin types on the device to enroll it.
func CreateAgentEnrollment(label string) (string, time.Time, error) {
	code, err := randomToken(10) // 16 base32 chars, 80 bits
	if err != nil {
		return "", time.Time{}, err
	}
	expires := time.Now().Add(enrollmentTTL)
	enrollmentsMu.Lock()
	now := time.Now()
	for k, e := range enrollments {
		if now.After(e.expiresAt) {
			delete(enrollments, k)
		}
	}
	enrollments[hashSecret(code)] = enrollment{label: strings.TrimSpace(label), expiresAt: expires}
	enrollmentsMu.Unlock()
	return code, expires, nil
}

// takeEnrollment consumes a code; it works once.
func takeEnrollment(code string) (enrollment, bool) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if code == "" {
		return enrollment{}, false
	}
	key := hashSecret(code)
	enrollmentsMu.Lock()
	defer enrollmentsMu.Unlock()
	e, ok := enrollments[key]
	if !ok {
		return enrollment{}, false
	}
	delete(enrollments, key)
	if time.Now().After(e.expiresAt) {
		return enrollment{}, false
	}
	return e, true
}

// EnrollAgent turns a valid enrollment code into a new agent and returns the
// agent with its secret. The secret is shown only here.
func EnrollAgent(code, clientID, hostname, osUser, version string) (*TunnelAgent, string, error) {
	e, ok := takeEnrollment(code)
	if !ok {
		return nil, "", fmt.Errorf("invalid or expired enrollment code")
	}
	secret, err := randomToken(32)
	if err != nil {
		return nil, "", err
	}
	a := &TunnelAgent{
		ClientID:   truncate(clientID, 64),
		Hostname:   truncate(hostname, 128),
		OSUser:     truncate(osUser, 64),
		Version:    truncate(version, 32),
		Label:      truncate(e.label, 64),
		LastSeenAt: time.Now(),
		SecretHash: hashSecret(secret),
	}
	if err := memory.Create[*TunnelAgent](GetDB(), TableTunnelAgents, a); err != nil {
		return nil, "", err
	}
	notifyTunnelEvent(fmt.Sprintf("tunnel-agent-enrolled:%d", a.ID), "Tunnel agent enrolled",
		fmt.Sprintf("Agent %s was enrolled with a code.", a.DisplayLabel()))
	return a, secret, nil
}

// AuthenticateAgent checks an agent's id and secret.
func AuthenticateAgent(agentID uint, secret string) (*TunnelAgent, error) {
	if agentID == 0 || secret == "" {
		return nil, fmt.Errorf("agent credentials required")
	}
	a, err := FindAgentByID(agentID)
	if err != nil || a == nil || a.Revoked || a.SecretHash == "" {
		return nil, fmt.Errorf("invalid agent credentials")
	}
	if subtle.ConstantTimeCompare([]byte(a.SecretHash), []byte(hashSecret(secret))) != 1 {
		return nil, fmt.Errorf("invalid agent credentials")
	}
	return a, nil
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n]
	}
	return s
}

// --- Agent repo ---

func AllAgents() []*TunnelAgent {
	return memory.FindAll[*TunnelAgent](GetDB(), TableTunnelAgents)
}

// FindAgentByAssignedDomain returns the agent that has an assignment for the
// given full domain, or nil. Used to label agent-owned domains in the UI.
func FindAgentByAssignedDomain(fullDomain string) *TunnelAgent {
	as := AgentAssignmentForDomain(fullDomain)
	if as == nil {
		return nil
	}
	if a, err := FindAgentByID(as.AgentID); err == nil {
		return a
	}
	return nil
}

func FindAgentByID(id uint) (*TunnelAgent, error) {
	return memory.FindByID[*TunnelAgent](GetDB(), TableTunnelAgents, id)
}

// AgentAssignmentForDomain returns the agent assignment that owns the given full
// domain, or nil if the domain isn't agent-managed.
func AgentAssignmentForDomain(fullDomain string) *TunnelAgentAssignment {
	if fullDomain == "" {
		return nil
	}
	for _, as := range memory.FindAll[*TunnelAgentAssignment](GetDB(), TableTunnelAgentAssignments) {
		if as.Domain == fullDomain {
			return as
		}
	}
	return nil
}

// AgentDomainActive reports whether an agent-managed domain should currently be
// bound (assignment enabled, auto-connect on, not expired). Non-agent domains
// are always active.
func AgentDomainActive(fullDomain string) bool {
	a := AgentAssignmentForDomain(fullDomain)
	if a == nil {
		return true
	}
	return a.Enabled && a.AutoConnect && !a.Expired()
}

// DeleteAgentByID revokes the agent: closes its connections and removes its
// assignments and their domains, then the agent itself.
func DeleteAgentByID(id uint) error {
	if a, err := FindAgentByID(id); err == nil && a != nil {
		a.Revoked = true
		a.TokenVersion++
		_ = memory.Update[*TunnelAgent](GetDB(), TableTunnelAgents, a)
	}
	DisconnectPrincipal(Principal{Kind: PrincipalAgent, AgentID: id})
	for _, as := range AssignmentsByAgentID(id) {
		if d := FindDomainByFullDomain(as.Domain); d != nil {
			if err := DeleteDomainFully(d); err != nil {
				log.Printf("tunnel_server: delete domain %s of agent %d: %v", as.Domain, id, err)
			}
		}
		_ = memory.Delete[*TunnelAgentAssignment](GetDB(), TableTunnelAgentAssignments, as.ID)
	}
	return memory.Delete[*TunnelAgent](GetDB(), TableTunnelAgents, id)
}

// TouchAgent updates the agent's last-seen timestamp.
func TouchAgent(a *TunnelAgent) {
	a.LastSeenAt = time.Now()
	_ = memory.Update[*TunnelAgent](GetDB(), TableTunnelAgents, a)
}

// --- Assignment repo ---

func AssignmentsByAgentID(agentID uint) []*TunnelAgentAssignment {
	out := make([]*TunnelAgentAssignment, 0)
	for _, as := range memory.FindAll[*TunnelAgentAssignment](GetDB(), TableTunnelAgentAssignments) {
		if as.AgentID == agentID {
			out = append(out, as)
		}
	}
	return out
}

func AllAssignments() []*TunnelAgentAssignment {
	return memory.FindAll[*TunnelAgentAssignment](GetDB(), TableTunnelAgentAssignments)
}

func FindAssignmentByID(id uint) (*TunnelAgentAssignment, error) {
	return memory.FindByID[*TunnelAgentAssignment](GetDB(), TableTunnelAgentAssignments, id)
}

func CreateAssignment(a *TunnelAgentAssignment) error {
	return memory.Create[*TunnelAgentAssignment](GetDB(), TableTunnelAgentAssignments, a)
}

func UpdateAssignment(a *TunnelAgentAssignment) error {
	return memory.Update[*TunnelAgentAssignment](GetDB(), TableTunnelAgentAssignments, a)
}

func DeleteAssignmentByID(id uint) error {
	return memory.Delete[*TunnelAgentAssignment](GetDB(), TableTunnelAgentAssignments, id)
}

// ClampAssignmentTTL turns a requested open window into an expiry time, capped
// at maxAssignmentTTL. ttl <= 0 means no expiry.
func ClampAssignmentTTL(ttl time.Duration) *time.Time {
	if ttl <= 0 {
		return nil
	}
	if ttl > maxAssignmentTTL {
		ttl = maxAssignmentTTL
	}
	t := time.Now().Add(ttl)
	return &t
}

// ExpireAssignments disables assignments whose window has passed and closes
// their bindings. Run from the cleanup loop.
func ExpireAssignments() {
	for _, as := range AllAssignments() {
		if !as.Enabled || !as.Expired() {
			continue
		}
		as.Enabled = false
		if err := UpdateAssignment(as); err != nil {
			log.Printf("tunnel_server: expire assignment %d: %v", as.ID, err)
			continue
		}
		DisconnectDomain(as.Domain)
		label := fmt.Sprintf("agent %d", as.AgentID)
		if a, err := FindAgentByID(as.AgentID); err == nil && a != nil {
			label = a.DisplayLabel()
		}
		notifyTunnelEvent(fmt.Sprintf("tunnel-assignment-expired:%d", as.ID), "Tunnel port closed (expired)",
			fmt.Sprintf("%s on %s was closed because its open window ended.", as.Domain, label))
	}
}
