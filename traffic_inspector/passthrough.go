package traffic_inspector

import (
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// When a client refuses our injected certificate (Android apps that only
// trust system CAs, pinned apps), every retry would fail the same way and the
// device effectively has no network. Instead the target is remembered for that
// client and, for a while, its TLS connections are relayed undecrypted: the
// device keeps working and the dashboard still shows where it connected.
// Keyed per user, since another device (e.g. a browser that trusts the user
// CA) can still be inspected for the same host.

const (
	passthroughTTL        = 6 * time.Hour
	passthroughMaxEntries = 8192
)

type passthroughSet struct {
	mu      sync.Mutex
	entries map[string]time.Time // key -> expiry
	now     func() time.Time
}

func newPassthroughSet() *passthroughSet {
	return &passthroughSet{entries: make(map[string]time.Time), now: time.Now}
}

func passthroughKey(userID uint, sni, host string) string {
	target := strings.ToLower(strings.TrimSuffix(sni, "."))
	if target == "" {
		target = host
	}
	return fmt.Sprintf("%d|%s", userID, target)
}

func (p *passthroughSet) add(userID uint, sni, host string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	if len(p.entries) >= passthroughMaxEntries {
		for k, exp := range p.entries {
			if !exp.After(now) {
				delete(p.entries, k)
			}
		}
		if len(p.entries) >= passthroughMaxEntries {
			return
		}
	}
	p.entries[passthroughKey(userID, sni, host)] = now.Add(passthroughTTL)
}

func (p *passthroughSet) has(userID uint, sni, host string) bool {
	if p == nil {
		return false
	}
	key := passthroughKey(userID, sni, host)
	p.mu.Lock()
	defer p.mu.Unlock()
	exp, ok := p.entries[key]
	if !ok {
		return false
	}
	if !exp.After(p.now()) {
		delete(p.entries, key)
		return false
	}
	return true
}

// handlePassthroughConn relays a TLS connection to its real destination
// without terminating it. Bytes already peeked (the ClientHello) are replayed
// because every read goes through pc's buffered reader. Content stays
// encrypted, so only the connection itself is reported.
func handlePassthroughConn(m *Manager, pc *peekConn, userID uint, sni, host string, port int) {
	upstream, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 10*time.Second)
	if err != nil {
		logWarn("traffic_inspector: dial upstream %s:%d failed: %v", host, port, err)
		m.publishConnEvent("tcp-tls", sni, host, port, userID, "failed", err.Error())
		return
	}
	defer upstream.Close()
	m.publishConnEvent("tcp-tls", sni, host, port, userID, "passthrough",
		"client rejected the inspection certificate; relayed without decryption")

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, pc)
		if c, ok := upstream.(*net.TCPConn); ok {
			_ = c.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(pc.Conn, upstream)
		if c, ok := pc.Conn.(*net.TCPConn); ok {
			_ = c.CloseWrite()
		}
		done <- struct{}{}
	}()
	<-done
	<-done
}
