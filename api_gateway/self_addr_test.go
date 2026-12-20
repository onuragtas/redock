package api_gateway

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSelfAddressesAreNeverAutoBlocked(t *testing.T) {
	orig := localInterfaceAddrs
	localInterfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("10.0.70.5"), Mask: net.CIDRMask(24, 32)}}, nil
	}
	selfAddrs.Lock()
	selfAddrs.set = nil
	selfAddrs.Unlock()
	t.Cleanup(func() {
		localInterfaceAddrs = orig
		selfAddrs.Lock()
		selfAddrs.set = nil
		selfAddrs.Unlock()
	})

	g := &Gateway{
		clientStats:      make(map[string]*clientStatsTracker),
		clientStatsLimit: 100,
		config: &GatewayConfig{ClientSecurity: &ClientSecurityConfig{
			TrackingEnabled: true, AutoBlockEnabled: true, NoRouteThreshold: 5,
		}},
	}
	for _, ip := range []string{"127.0.0.1", "::1", "10.0.70.5", "203.0.113.9"} {
		for i := 0; i < 10; i++ {
			g.trackClientActivity(ip, "/version", "", 404, false)
		}
	}
	for _, ip := range []string{"127.0.0.1", "::1", "10.0.70.5"} {
		blocked, _ := g.isClientBlocked(ip)
		assert.False(t, blocked, "%s is this host and must not be auto-blocked", ip)
	}
	blocked, _ := g.isClientBlocked("203.0.113.9")
	assert.True(t, blocked, "an outside client past the threshold is still blocked")
}
