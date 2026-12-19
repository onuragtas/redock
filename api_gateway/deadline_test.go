package api_gateway

import (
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

const (
	trickleChunk    = 1024
	trickleInterval = 200 * time.Millisecond
	trickleChunks   = 13 // ~2.6s in total, well past a 1s server timeout
)

// trickleBackend streams trickleChunks chunks, pausing between them. If stall
// is set, it pauses for stall once, after the first chunk.
func trickleBackend(t *testing.T, stall time.Duration) (string, int) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(trickleChunk*trickleChunks))
		rc := http.NewResponseController(w)
		chunk := make([]byte, trickleChunk)
		for i := 0; i < trickleChunks; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			_ = rc.Flush()
			if i == 0 && stall > 0 {
				time.Sleep(stall)
			}
			time.Sleep(trickleInterval)
		}
	}))
	t.Cleanup(srv.Close)
	addr := srv.Listener.Addr().(*net.TCPAddr)
	return addr.IP.String(), addr.Port
}

func shortTimeoutGateway(t *testing.T, host string, port int) string {
	t.Helper()
	g := newTestGateway(host, port, "http", &Route{Paths: []string{"/"}})
	g.config.Timeouts = &TimeoutsConfig{ServerReadSec: 1, ServerWriteSec: 1}
	return startGatewayFront(t, g)
}

// A download that keeps moving must outlive the server timeouts: they are
// idle limits, not caps on the whole transfer.
func TestDownloadOutlivesServerTimeoutsWhileDataFlows(t *testing.T) {
	host, port := trickleBackend(t, 0)
	front := shortTimeoutGateway(t, host, port)

	resp, err := (&http.Client{Timeout: 10 * time.Second}).Get(front + "/file")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	n, err := io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	assert.EqualValues(t, trickleChunk*trickleChunks, n)
}

// A response that goes silent for longer than the window is still cut, so an
// upstream hanging mid-body cannot hold the client connection forever.
func TestDownloadIsCutWhenItStallsPastTheIdleWindow(t *testing.T) {
	host, port := trickleBackend(t, 2500*time.Millisecond)
	front := shortTimeoutGateway(t, host, port)

	// The first chunk may still sit in the server's output buffer when the
	// connection is cut, so the cut can surface before the headers arrive.
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Get(front + "/file")
	if err != nil {
		return
	}
	defer resp.Body.Close()

	n, err := io.Copy(io.Discard, resp.Body)
	assert.Error(t, err)
	assert.Less(t, n, int64(trickleChunk*trickleChunks))
}

// slowReader yields trickleChunks chunks with a pause before each.
type slowReader struct{ sent int }

func (s *slowReader) Read(p []byte) (int, error) {
	if s.sent >= trickleChunks {
		return 0, io.EOF
	}
	time.Sleep(trickleInterval)
	s.sent++
	return copy(p, make([]byte, min(len(p), trickleChunk))), nil
}

// An upload that keeps moving must outlive the read timeout, and its response
// must not then be refused by a write deadline that ran out meanwhile.
func TestUploadOutlivesServerTimeoutsWhileDataFlows(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		io.WriteString(w, strconv.FormatInt(n, 10))
	}))
	t.Cleanup(srv.Close)
	addr := srv.Listener.Addr().(*net.TCPAddr)
	front := shortTimeoutGateway(t, addr.IP.String(), addr.Port)

	resp, err := (&http.Client{Timeout: 10 * time.Second}).Post(front+"/upload", "application/octet-stream", &slowReader{})
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	assert.Equal(t, strconv.Itoa(trickleChunk*trickleChunks), string(body))
}

// The gRPC content type is set by the client. Over HTTP/1.1 it is not a real
// gRPC call, and it must not lift the server deadlines: a client that sends
// a few bytes and goes quiet is cut off after the idle window, not held open
// forever.
func TestFakeGRPCRequestDoesNotLiftDeadlines(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	t.Cleanup(backend.Close)
	addr := backend.Listener.Addr().(*net.TCPAddr)
	front := shortTimeoutGateway(t, addr.IP.String(), addr.Port)

	conn, err := net.Dial("tcp", front[len("http://"):])
	require.NoError(t, err)
	defer conn.Close()
	_, err = io.WriteString(conn, "POST /svc HTTP/1.1\r\nHost: x\r\nContent-Type: application/grpc\r\nContent-Length: 100000\r\n\r\nhello")
	require.NoError(t, err)

	start := time.Now()
	_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
	_, _ = io.ReadAll(conn) // returns when the gateway closes the connection
	assert.Less(t, time.Since(start), 5*time.Second, "stalled fake gRPC request was held open")
}
