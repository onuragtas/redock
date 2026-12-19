package tunnel_server

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	"redock/platform/memory"
)

// TableTunnelAgentLocal stores this device's own enrollment (device side).
const TableTunnelAgentLocal = "tunnel_agent_local"

// TunnelAgentLocal is this device's enrollment with a tunnel server, and the
// targets the device agrees to expose. The server decides which tunnels to
// open; this list decides which of them the device will actually serve, so a
// compromised server cannot reach anything the device owner did not allow.
type TunnelAgentLocal struct {
	memory.BaseEntity
	ServerURL      string   `json:"server_url"`
	AgentID        uint     `json:"agent_id"`
	Secret         string   `json:"secret"`
	AllowedTargets []string `json:"allowed_targets"` // "ip:port" or "ip:*"
}

// GetAgentLocal returns this device's enrollment, or nil when not enrolled.
func GetAgentLocal() *TunnelAgentLocal {
	all := memory.FindAll[*TunnelAgentLocal](GetDB(), TableTunnelAgentLocal)
	if len(all) == 0 {
		return nil
	}
	return all[0]
}

// SaveAgentLocal stores the enrollment (single row).
func SaveAgentLocal(a *TunnelAgentLocal) error {
	if existing := GetAgentLocal(); existing != nil {
		a.ID = existing.ID
		a.CreatedAt = existing.CreatedAt
		return memory.Update[*TunnelAgentLocal](GetDB(), TableTunnelAgentLocal, a)
	}
	return memory.Create[*TunnelAgentLocal](GetDB(), TableTunnelAgentLocal, a)
}

// DeleteAgentLocal forgets the enrollment.
func DeleteAgentLocal() error {
	for _, a := range memory.FindAll[*TunnelAgentLocal](GetDB(), TableTunnelAgentLocal) {
		if err := memory.Delete[*TunnelAgentLocal](GetDB(), TableTunnelAgentLocal, a.ID); err != nil {
			return err
		}
	}
	return nil
}

// NormalizeAllowedTargets validates "ip:port" / "ip:*" entries. Host names are
// refused: a name can be re-pointed later, an address cannot.
func NormalizeAllowedTargets(list []string) ([]string, error) {
	out := make([]string, 0, len(list))
	seen := map[string]bool{}
	for _, raw := range list {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		host, port, err := net.SplitHostPort(raw)
		if err != nil {
			return nil, fmt.Errorf("%q: use ip:port or ip:*", raw)
		}
		ip := net.ParseIP(host)
		if ip == nil {
			return nil, fmt.Errorf("%q: %q is not an IP address", raw, host)
		}
		if ip.IsUnspecified() {
			return nil, fmt.Errorf("%q: 0.0.0.0/:: is not a target", raw)
		}
		if port != "*" {
			n, err := strconv.Atoi(port)
			if err != nil || n < 1 || n > 65535 {
				return nil, fmt.Errorf("%q: invalid port", raw)
			}
		}
		norm := net.JoinHostPort(ip.String(), port)
		if !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	return out, nil
}

// TargetAllowed reports whether ip:port is in the allowlist.
func TargetAllowed(allowed []string, ipStr string, port int) bool {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil || port < 1 || port > 65535 {
		return false
	}
	for _, entry := range allowed {
		host, p, err := net.SplitHostPort(entry)
		if err != nil {
			continue
		}
		eip := net.ParseIP(host)
		if eip == nil || !eip.Equal(ip) {
			continue
		}
		if p == "*" || p == strconv.Itoa(port) {
			return true
		}
	}
	return false
}
