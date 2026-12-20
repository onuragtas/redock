package dns_server

import (
	"net"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// A domain blocked after it was cached must be blocked, not served from cache.
func TestBlockedDomainIsNotServedFromCache(t *testing.T) {
	s := &DNSServer{
		config:       &DNSConfig{CacheEnabled: true, BlockingEnabled: true},
		cache:        NewDNSCache(300),
		filterEngine: NewFilterEngine(nil),
	}
	s.rebuildACL()

	q := new(dns.Msg)
	q.SetQuestion("ads.example.com.", dns.TypeA)
	cached := new(dns.Msg)
	cached.SetReply(q)
	rr, _ := dns.NewRR("ads.example.com. 300 IN A 192.0.2.1")
	cached.Answer = append(cached.Answer, rr)
	s.cache.Set("ads.example.com.", dns.TypeA, cached)

	client := "192.168.1.10"
	s.filterEngine.clientRulesCache[client] = &ClientRules{
		BlockedDomains: map[string]bool{}, AllowedDomains: map[string]bool{}, LastUpdate: time.Now(),
	}
	s.filterEngine.blockedDomains["ads.example.com"] = true

	w := &fakeWriter{addr: &net.UDPAddr{IP: net.ParseIP(client), Port: 5353}}
	s.handleDNSRequest(w, q)
	if w.msg == nil || w.msg.Rcode != dns.RcodeNameError {
		t.Fatalf("got %v, want NXDOMAIN", w.msg)
	}
}
