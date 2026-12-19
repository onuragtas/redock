package tunnel_server

import (
	"log"

	"redock/notify"
)

// NotifyTunnelEvent is notifyTunnelEvent for callers outside the package.
func NotifyTunnelEvent(key, title, detail string) { notifyTunnelEvent(key, title, detail) }

// notifyTunnelEvent records a tunnel event in the log and, when alert mail is
// configured, sends it to the operator. Sending is asynchronous so a slow mail
// server never holds up a request or the daemon.
func notifyTunnelEvent(key, title, detail string) {
	log.Printf("tunnel_server: event %s: %s", title, detail)
	n := notify.Get()
	if n == nil {
		return
	}
	go n.Event(key, title, detail)
}
