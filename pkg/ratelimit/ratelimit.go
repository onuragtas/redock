// Package ratelimit holds a small fixed-window counter per key (an IP, an
// e-mail, ...). It is meant to make guessing slow on login-style endpoints,
// not to shape traffic precisely.
package ratelimit

import (
	"sync"
	"time"
)

type entry struct {
	start time.Time
	count int
}

// Limiter allows at most Max events per key in each Window.
type Limiter struct {
	mu      sync.Mutex
	max     int
	window  time.Duration
	entries map[string]*entry
	lastGC  time.Time
}

// New returns a limiter of max events per key per window.
func New(max int, window time.Duration) *Limiter {
	return &Limiter{max: max, window: window, entries: make(map[string]*entry)}
}

// Allow counts one event for key and reports whether it is within the limit.
func (l *Limiter) Allow(key string) bool {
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
		l.entries[key] = &entry{start: now, count: 1}
		return true
	}
	if e.count >= l.max {
		return false
	}
	e.count++
	return true
}

// Exceeded reports whether key has used up its window, without counting.
func (l *Limiter) Exceeded(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[key]
	return e != nil && time.Since(e.start) <= l.window && e.count >= l.max
}

// Reset forgets every key.
func (l *Limiter) Reset() {
	l.mu.Lock()
	l.entries = make(map[string]*entry)
	l.mu.Unlock()
}
