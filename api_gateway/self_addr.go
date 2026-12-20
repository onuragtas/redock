package api_gateway

import (
	"net"
	"sync"
	"time"
)

// Requests from this host itself (loopback, or one of its own interface
// addresses, e.g. health checks or an audit agent probing local ports) must
// never be auto-blocked: blocking the host's own IP cuts off hairpin traffic
// and local tooling, and an attacker gains nothing by being exempted since
// they cannot originate from these addresses.

const selfAddrRefresh = time.Minute

var selfAddrs = struct {
	sync.RWMutex
	set     map[string]struct{}
	updated time.Time
}{}

// localInterfaceAddrs is swapped in tests.
var localInterfaceAddrs = net.InterfaceAddrs

func isSelfAddress(ip string) bool {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return false
	}
	if parsed.IsLoopback() || parsed.IsUnspecified() {
		return true
	}
	key := parsed.String()

	selfAddrs.RLock()
	fresh := selfAddrs.set != nil && time.Since(selfAddrs.updated) < selfAddrRefresh
	if fresh {
		_, ok := selfAddrs.set[key]
		selfAddrs.RUnlock()
		return ok
	}
	selfAddrs.RUnlock()

	selfAddrs.Lock()
	defer selfAddrs.Unlock()
	if selfAddrs.set == nil || time.Since(selfAddrs.updated) >= selfAddrRefresh {
		set := make(map[string]struct{})
		if addrs, err := localInterfaceAddrs(); err == nil {
			for _, a := range addrs {
				var aip net.IP
				switch v := a.(type) {
				case *net.IPNet:
					aip = v.IP
				case *net.IPAddr:
					aip = v.IP
				}
				if aip != nil {
					set[aip.String()] = struct{}{}
				}
			}
		}
		selfAddrs.set = set
		selfAddrs.updated = time.Now()
	}
	_, ok := selfAddrs.set[key]
	return ok
}
