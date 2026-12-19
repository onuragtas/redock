package tunnel_server

import (
	"strconv"
	"sync"
	"time"
)

// limiter is a fixed-window counter per key (an IP, an e-mail, ...). It is
// deliberately simple: the public tunnel endpoints only need to make guessing
// and flooding slow, not to shape traffic precisely.
type limiter struct {
	mu      sync.Mutex
	max     int
	window  time.Duration
	entries map[string]*limiterEntry
	lastGC  time.Time
}

type limiterEntry struct {
	start time.Time
	count int
}

func newLimiter(max int, window time.Duration) *limiter {
	return &limiter{max: max, window: window, entries: make(map[string]*limiterEntry)}
}

// Allow counts one attempt for key and reports whether it is within the limit.
func (l *limiter) Allow(key string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.lastGC) > l.window {
		for k, e := range l.entries {
			if now.Sub(e.start) > l.window {
				delete(l.entries, k)
			}
		}
		l.lastGC = now
	}
	e := l.entries[key]
	if e == nil || now.Sub(e.start) > l.window {
		l.entries[key] = &limiterEntry{start: now, count: 1}
		return true
	}
	if e.count >= l.max {
		return false
	}
	e.count++
	return true
}

// Exceeded reports whether key has used up its window, without counting.
func (l *limiter) Exceeded(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[key]
	return e != nil && time.Since(e.start) <= l.window && e.count >= l.max
}

// reset forgets every key (tests).
func (l *limiter) reset() {
	l.mu.Lock()
	l.entries = make(map[string]*limiterEntry)
	l.mu.Unlock()
}

// Limits on the public tunnel endpoints and the daemon. Package variables so
// tests can lower them.
var (
	registerPerIP       = newLimiter(5, time.Hour)
	loginPerIP          = newLimiter(20, 10*time.Minute)
	loginPerEmail       = newLimiter(10, 10*time.Minute)
	agentEnrollPerIP    = newLimiter(10, 10*time.Minute)
	agentTokenPerIP     = newLimiter(120, 10*time.Minute)
	daemonAuthFailPerIP = newLimiter(20, 10*time.Minute)
	domainCreatePerUser = newLimiter(20, time.Hour)
)

// AllowRegister / AllowLogin / ... are the checks the HTTP handlers make.
func AllowRegister(ip string) bool { return registerPerIP.Allow(ip) }
func AllowLogin(ip, email string) bool {
	return loginPerIP.Allow(ip) && loginPerEmail.Allow(normalizeEmail(email))
}
func AllowAgentEnroll(ip string) bool    { return agentEnrollPerIP.Allow(ip) }
func AllowAgentToken(ip string) bool     { return agentTokenPerIP.Allow(ip) }
func AllowDomainCreate(userID uint) bool { return domainCreatePerUser.Allow(uintKey(userID)) }
func recordDaemonAuthFailure(ip string)  { daemonAuthFailPerIP.Allow(ip) }
func daemonAuthBlocked(ip string) bool   { return daemonAuthFailPerIP.Exceeded(ip) }

// ResetLimitsForTest clears every limiter.
func ResetLimitsForTest() {
	for _, l := range []*limiter{registerPerIP, loginPerIP, loginPerEmail, agentEnrollPerIP, agentTokenPerIP, daemonAuthFailPerIP, domainCreatePerUser} {
		l.reset()
	}
}

func uintKey(v uint) string { return strconv.FormatUint(uint64(v), 10) }
