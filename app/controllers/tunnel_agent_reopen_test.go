package controllers

import (
	"testing"
	"time"

	"redock/tunnel_server"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReopeningExpiredAssignmentStartsNewWindow(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	a := &tunnel_server.TunnelAgentAssignment{Enabled: false, AutoConnect: true, ExpiresAt: &past, LocalHttpPort: 80}
	enabled := true
	applyAssignmentBody(a, &agentAssignmentBody{LocalHttpPort: 80, Enabled: &enabled})
	require.NotNil(t, a.ExpiresAt)
	assert.False(t, a.Expired(), "re-opened assignment must not be expired at once")
	assert.WithinDuration(t, time.Now().Add(defaultReopenTTL), *a.ExpiresAt, time.Minute)
}

func TestOpenAssignmentKeepsItsWindowWhenTTLOmitted(t *testing.T) {
	future := time.Now().Add(10 * time.Minute)
	a := &tunnel_server.TunnelAgentAssignment{Enabled: true, AutoConnect: true, ExpiresAt: &future}
	applyAssignmentBody(a, &agentAssignmentBody{})
	assert.Equal(t, future, *a.ExpiresAt)
}

func TestClosedExpiredAssignmentIsLeftAlone(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	a := &tunnel_server.TunnelAgentAssignment{Enabled: false, AutoConnect: true, ExpiresAt: &past}
	applyAssignmentBody(a, &agentAssignmentBody{})
	assert.Equal(t, past, *a.ExpiresAt)
}
