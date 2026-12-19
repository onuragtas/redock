package tunnel_server

import (
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"strconv"
	"time"

	"redock/pkg/utils"

	"github.com/golang-jwt/jwt/v5"
)

// tunnelIssuer is the "iss" of tunnel tokens; anything else is not one.
const tunnelIssuer = "tunnel"

// Kinds of tunnel token. A user token belongs to an approved tunnel user and
// reaches only that user's domains; an agent token belongs to one enrolled
// agent and reaches only the domains assigned to it. There is no token that
// stands for "admin": the panel admin uses the panel's own token.
const (
	PrincipalUser  = "user"
	PrincipalAgent = "agent"
)

const (
	userTokenTTL  = 24 * time.Hour
	agentTokenTTL = time.Hour
)

// Principal is who a valid tunnel token speaks for.
type Principal struct {
	Kind    string
	UserID  uint // Kind == PrincipalUser
	AgentID uint // Kind == PrincipalAgent
}

// IsUser reports whether p is an approved tunnel user.
func (p Principal) IsUser() bool { return p.Kind == PrincipalUser && p.UserID != 0 }

// IsAgent reports whether p is an enrolled agent.
func (p Principal) IsAgent() bool { return p.Kind == PrincipalAgent && p.AgentID != 0 }

func (p Principal) String() string {
	if p.IsAgent() {
		return "agent:" + strconv.FormatUint(uint64(p.AgentID), 10)
	}
	return "user:" + strconv.FormatUint(uint64(p.UserID), 10)
}

// getTunnelJWTSecret is a key of its own for tunnel tokens, derived one-way from the panel's JWT secret.
// Tunnel tokens used to be signed with the panel key itself, so a tunnel account's token passed the panel's
// JWT check (2026-11-21); with separate keys neither kind of token verifies as the other.
func getTunnelJWTSecret() []byte {
	m := hmac.New(sha256.New, utils.GetJWTSecretKey())
	m.Write([]byte("redock/tunnel-jwt/v1"))
	return m.Sum(nil)
}

func signTunnelToken(kind string, id uint, version int, ttl time.Duration) (string, error) {
	claims := jwt.MapClaims{
		"iss":  tunnelIssuer,
		"kind": kind,
		"id":   strconv.FormatUint(uint64(id), 10),
		"tv":   version,
		"exp":  time.Now().Add(ttl).Unix(),
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(getTunnelJWTSecret())
}

// GenerateUserToken issues a token for an active tunnel user.
func GenerateUserToken(u *TunnelUser) (string, error) {
	if u == nil || u.ID == 0 || u.EffectiveStatus() != TunnelUserActive {
		return "", fmt.Errorf("user is not active")
	}
	return signTunnelToken(PrincipalUser, u.ID, u.TokenVersion, userTokenTTL)
}

// GenerateAgentToken issues a daemon token for an enrolled, non-revoked agent.
func GenerateAgentToken(a *TunnelAgent) (string, error) {
	if a == nil || a.ID == 0 || a.Revoked {
		return "", fmt.Errorf("agent is not enrolled")
	}
	return signTunnelToken(PrincipalAgent, a.ID, a.TokenVersion, agentTokenTTL)
}

// ValidateTunnelToken checks the signature and expiry and then that the
// principal still exists and is allowed in right now: a disabled or deleted
// user, or a revoked agent, is refused even with an unexpired token.
// Tokens issued before principals existed (no "kind" claim, or id 0, which
// once meant "admin") are refused.
func ValidateTunnelToken(accessToken string) (Principal, error) {
	token, err := jwt.Parse(accessToken, func(t *jwt.Token) (interface{}, error) {
		return getTunnelJWTSecret(), nil
	}, jwt.WithValidMethods([]string{"HS256"}))
	if err != nil {
		return Principal{}, fmt.Errorf("invalid token: %w", err)
	}
	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok || !token.Valid {
		return Principal{}, fmt.Errorf("invalid token claims")
	}
	// Only tunnel tokens: a panel token ("iss": "redock") is rejected here.
	if iss, _ := claims["iss"].(string); iss != tunnelIssuer {
		return Principal{}, fmt.Errorf("not a tunnel token")
	}
	idStr, _ := claims["id"].(string)
	id, err := strconv.ParseUint(idStr, 10, 32)
	if err != nil || id == 0 {
		return Principal{}, fmt.Errorf("invalid id in token")
	}
	tvFloat, ok := claims["tv"].(float64)
	if !ok {
		return Principal{}, fmt.Errorf("missing token version")
	}
	version := int(tvFloat)

	switch kind, _ := claims["kind"].(string); kind {
	case PrincipalUser:
		u, err := FindTunnelUserByID(uint(id))
		if err != nil || u == nil {
			return Principal{}, fmt.Errorf("unknown user")
		}
		if u.EffectiveStatus() != TunnelUserActive {
			return Principal{}, fmt.Errorf("user is not active")
		}
		if u.TokenVersion != version {
			return Principal{}, fmt.Errorf("token revoked")
		}
		return Principal{Kind: PrincipalUser, UserID: u.ID}, nil
	case PrincipalAgent:
		a, err := FindAgentByID(uint(id))
		if err != nil || a == nil || a.Revoked {
			return Principal{}, fmt.Errorf("unknown agent")
		}
		if a.TokenVersion != version {
			return Principal{}, fmt.Errorf("token revoked")
		}
		return Principal{Kind: PrincipalAgent, AgentID: a.ID}, nil
	default:
		return Principal{}, fmt.Errorf("unsupported token kind")
	}
}
