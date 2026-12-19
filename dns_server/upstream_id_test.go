package dns_server

import (
	"net"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// The upstream must not see the client's message ID, and the client must get
// its own ID back.
func TestUpstreamQueryUsesFreshID(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	seen := make(chan uint16, 1)
	srv := &dns.Server{PacketConn: pc, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		seen <- r.Id
		m := new(dns.Msg)
		m.SetReply(r)
		_ = w.WriteMsg(m)
	})}
	go func() { _ = srv.ActivateAndServe() }()
	defer srv.Shutdown()
	time.Sleep(50 * time.Millisecond)

	u := NewUpstreamManager([]string{pc.LocalAddr().String()})
	q := new(dns.Msg)
	q.SetQuestion("example.com.", dns.TypeA)
	q.Id = 4242
	resp, err := u.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	if got := <-seen; got == 4242 {
		t.Error("upstream saw the client's message ID")
	}
	if resp.Id != 4242 {
		t.Errorf("client got ID %d, want 4242", resp.Id)
	}
}
