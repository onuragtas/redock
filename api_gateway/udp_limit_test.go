package api_gateway

import (
	"net"
	"testing"
	"time"
)

// One IP opening many source ports gets at most udpMaxSessionsPerIP
// backend sessions; the rest are dropped.
func TestUDPSessionsPerIPAreCapped(t *testing.T) {
	backend, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	go func() {
		buf := make([]byte, 1500)
		for {
			n, a, err := backend.ReadFromUDP(buf)
			if err != nil {
				return
			}
			_, _ = backend.WriteToUDP(buf[:n], a)
		}
	}()

	probe, _ := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	port := probe.LocalAddr().(*net.UDPAddr).Port
	probe.Close()

	g := &Gateway{services: map[string]*Service{
		"svc": {ID: "svc", Host: "127.0.0.1", Port: backend.LocalAddr().(*net.UDPAddr).Port, Protocol: "udp", Enabled: true},
	}}
	stop := make(chan struct{})
	defer close(stop)
	go g.runUDPRoute(UDPRoute{ID: "r", ListenPort: port, ServiceID: "svc", Enabled: true}, stop)
	time.Sleep(100 * time.Millisecond)

	answered := 0
	total := udpMaxSessionsPerIP + 16
	for i := 0; i < total; i++ {
		c, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_, _ = c.Write([]byte("ping"))
		_ = c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		buf := make([]byte, 16)
		if _, err := c.Read(buf); err == nil {
			answered++
		}
	}
	if answered != udpMaxSessionsPerIP {
		t.Fatalf("%d of %d client ports were proxied, want %d", answered, total, udpMaxSessionsPerIP)
	}
}
