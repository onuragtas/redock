package traffic_inspector

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPassthroughSetIsPerUserAndExpires(t *testing.T) {
	p := newPassthroughSet()
	now := time.Now()
	p.now = func() time.Time { return now }

	p.add(1, "Example.COM.", "203.0.113.1")
	assert.True(t, p.has(1, "example.com", "198.51.100.9"), "keyed by SNI, case and trailing dot ignored")
	assert.False(t, p.has(2, "example.com", ""), "another device is still inspected")

	p.add(1, "", "203.0.113.7")
	assert.True(t, p.has(1, "", "203.0.113.7"), "no SNI falls back to the destination address")

	now = now.Add(passthroughTTL + time.Second)
	assert.False(t, p.has(1, "example.com", ""), "entries expire")

	var nilSet *passthroughSet
	nilSet.add(1, "x", "")
	assert.False(t, nilSet.has(1, "x", ""))
}

// A client that refuses the inspection certificate loses that connection, but
// its next connection to the same target is relayed undecrypted and works.
func TestRejectedCertificateSwitchesTargetToPassthrough(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "real upstream")
	}))
	defer upstream.Close()
	upHost, upPortStr, _ := net.SplitHostPort(upstream.Listener.Addr().String())
	upPort, _ := strconv.Atoi(upPortStr)

	ca, err := LoadOrCreateCAManager(newTestDB(t))
	require.NoError(t, err)
	m := &Manager{CA: ca, Hub: NewHub(), passthrough: newPassthroughSet()}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				serveInterceptedConn(m, c, 7, upHost, upPort)
			}()
		}
	}()

	// 1st: an Android-like client that does not trust our CA refuses the leaf.
	_, err = tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", ln.Addr().String(),
		&tls.Config{ServerName: "example.com"})
	require.Error(t, err, "client must reject the injected certificate")
	require.Eventually(t, func() bool { return m.passthrough.has(7, "example.com", upHost) },
		2*time.Second, 10*time.Millisecond, "refused target is remembered")

	// 2nd: the same target now reaches the real server end to end.
	tr := upstream.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig.ServerName = "example.com"
	tr.DialContext = nil
	tr.DialTLSContext = nil
	tr.Dial = func(_, _ string) (net.Conn, error) { return net.Dial("tcp", ln.Addr().String()) }
	resp, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Get("https://example.com/")
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	assert.Equal(t, "real upstream", string(body))

	var sawPassthrough bool
	for _, e := range m.Hub.Recent() {
		if e.Status == "passthrough" && e.SNI == "example.com" {
			sawPassthrough = true
		}
		assert.Empty(t, e.Data, "passthrough content is not captured")
	}
	assert.True(t, sawPassthrough, "dashboard sees the passthrough connection")
}

// The ClientHello must be readable without waiting for bytes the client will
// never send before our reply; a fixed-size peek used to stall here.
func TestPeekTLSRecordReturnsExactlyOneRecordWithoutBlocking(t *testing.T) {
	for _, bodyLen := range []int{1, 300, 0x0101, 1800} {
		client, server := net.Pipe()
		rec := make([]byte, 5+bodyLen)
		rec[0], rec[1], rec[2] = 0x16, 0x03, 0x01
		rec[3], rec[4] = byte(bodyLen>>8), byte(bodyLen)
		go func() { _, _ = client.Write(rec) }() // then stays silent, like a real client

		got := make(chan []byte, 1)
		go func() { got <- peekTLSRecord(newPeekConn(server)) }()
		select {
		case b := <-got:
			assert.Len(t, b, len(rec), "body %d", bodyLen)
		case <-time.After(2 * time.Second):
			t.Fatalf("peek blocked for a %d-byte record", bodyLen)
		}
		client.Close()
		server.Close()
	}
}
