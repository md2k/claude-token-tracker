package main

import (
	"sync"
	"time"
)

// The daemon asks a gateway other people share. Many sessions, or the first
// count of a long one, must not flood it.
const (
	gwCallsPerMinute = 60
	gwJitter         = 10 * time.Second // spreads sessions that would refresh together
)

var gwCalls = &callLimiter{max: gwCallsPerMinute, window: time.Minute}

type callLimiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	recent map[string][]time.Time // per gateway host
}

// reserve records a call and returns zero when one may be made now, else how
// long until the oldest call leaves the window.
func (l *callLimiter) reserve(host string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.recent == nil {
		l.recent = map[string][]time.Time{}
	}
	calls := l.recent[host]
	for len(calls) > 0 && now.Sub(calls[0]) >= l.window {
		calls = calls[1:]
	}
	if len(calls) >= l.max {
		l.recent[host] = calls
		return l.window - now.Sub(calls[0])
	}
	l.recent[host] = append(calls, now)
	return 0
}

// wait blocks until a call may be made. Callers run in the background.
func (l *callLimiter) wait(host string) {
	for {
		d := l.reserve(host, time.Now())
		if d <= 0 {
			return
		}
		time.Sleep(d)
	}
}
