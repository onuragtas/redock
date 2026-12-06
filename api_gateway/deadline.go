package api_gateway

import (
	"net/http"
	"sync/atomic"
	"time"
)

// idleDeadlineSteps sets how often a busy transfer pushes a deadline forward:
// at most once per window/idleDeadlineSteps. Silence is therefore detected
// after between (1 - 1/steps) and 1 full window, while a fast transfer costs
// one deadline update per step instead of one per write.
const idleDeadlineSteps = 4

// idleDeadline turns the server's read and write timeouts into idle timeouts
// for one request.
//
// http.Server arms both deadlines once, when it starts reading the request, so
// they cap the whole exchange: a download that takes longer than
// server_write_seconds, or an upload that takes longer than
// server_read_seconds, is cut mid-transfer even though bytes are still moving.
//
// Each deadline is moved to now + window right after data moves, so the
// connection only dies after a full window without progress: a client that
// stops reading, an upload that stops sending, or an upstream that stops
// producing mid-response.
//
//   - Request body reads slide the read deadline, and the write deadline too:
//     the response can only start once the upstream has the body, so a long
//     upload must not leave it already expired.
//   - Response writes slide only the write deadline. The read deadline is left
//     alone: once the body has been read, the HTTP/1 server clears it for its
//     background read, and re-arming it there would make an expiry cancel the
//     request context in the middle of a download.
type idleDeadline struct {
	rc    *http.ResponseController
	read  time.Duration
	write time.Duration

	lastRead   atomic.Int64 // unix nanos of the last read deadline extension
	lastWrite  atomic.Int64 // unix nanos of the last write deadline extension
	lastActive atomic.Int64 // unix nanos of the last data movement either way
	stopped    atomic.Bool
}

func newIdleDeadline(w http.ResponseWriter, read, write time.Duration) *idleDeadline {
	d := &idleDeadline{rc: http.NewResponseController(w), read: read, write: write}
	// The server armed both deadlines a moment ago, when it began reading the
	// request; extending them again right away would only cost syscalls.
	now := time.Now().UnixNano()
	d.lastRead.Store(now)
	d.lastWrite.Store(now)
	d.lastActive.Store(now)
	return d
}

// due reports whether a deadline last extended at *last is due another
// extension, and claims it. Safe for concurrent use: the request body is read
// by the transport's goroutine while the response is written by the handler's.
func due(last *atomic.Int64, window time.Duration, now int64) bool {
	prev := last.Load()
	return now-prev >= int64(window/idleDeadlineSteps) && last.CompareAndSwap(prev, now)
}

// readProgress is called after request body bytes were read, but never with
// the read that hit the end of the body (see capturingBody.Read).
func (d *idleDeadline) readProgress() {
	if d == nil || d.stopped.Load() {
		return
	}
	now := time.Now().UnixNano()
	d.lastActive.Store(now)
	if due(&d.lastRead, d.read, now) {
		_ = d.rc.SetReadDeadline(time.Unix(0, now).Add(d.read))
	}
	d.slideWrite(now)
}

// writeProgress is called after response bytes were handed to the client.
//
// Those bytes may only have reached the server's output buffer, so a write
// that follows a long silence (an upstream that hung mid-response, or one
// slower to answer than the window) would otherwise extend the deadline
// before they hit the socket, and the silence would go unnoticed. Such a
// write therefore ends sliding instead: the deadline, armed at the last
// activity, has already passed, so the next socket write fails.
func (d *idleDeadline) writeProgress() {
	if d == nil || d.stopped.Load() {
		return
	}
	now := time.Now().UnixNano()
	if now-d.lastActive.Swap(now) > int64(d.write) {
		d.stopped.Store(true)
		return
	}
	d.slideWrite(now)
}

func (d *idleDeadline) slideWrite(now int64) {
	if due(&d.lastWrite, d.write, now) {
		_ = d.rc.SetWriteDeadline(time.Unix(0, now).Add(d.write))
	}
}

// stop ends sliding, for a response that turned out to be an endless stream
// whose write deadline was cleared: a later extension must not re-arm it.
func (d *idleDeadline) stop() {
	if d != nil {
		d.stopped.Store(true)
	}
}
