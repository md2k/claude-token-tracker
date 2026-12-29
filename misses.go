package main

import (
	"fmt"
	"time"
)

// cacheMisses describes what lost prompt cache cost the main conversation.
type cacheMisses struct {
	rewritten     int64 // tokens sent again at write price, all misses
	lastRewritten int64
	lastCause     string // "model switch", "idle 100m" or "unknown"
	lastAt        time.Time
}

// cacheRequest is what the next request is compared against.
type cacheRequest struct {
	model  string
	at     time.Time
	prompt int64 // input + cache read + cache write
}

// recordMiss is called once a drop in cache reads has been seen. fresh is what
// this request sent without reading it from cache: cache writes, or uncached
// input for providers that report no writes. ttl is the lifetime in seconds of
// the entry that was lost, 0 when unknown.
func (m *cacheMisses) recordMiss(prev cacheRequest, model string, at time.Time, cacheRead, fresh int64, ttl int) {
	// Only what had been sent before counts as sent again; the rest is new.
	again := max(0, min(fresh, prev.prompt-cacheRead))

	gap := at.Sub(prev.at)
	cause := "unknown"
	switch {
	case prev.model != "" && model != "" && model != prev.model:
		cause = "model switch"
	case ttl > 0 && !prev.at.IsZero() && gap >= time.Duration(ttl)*time.Second:
		cause = fmt.Sprintf("idle %dm", int(gap.Minutes()))
	}

	m.rewritten += again
	m.lastRewritten, m.lastCause, m.lastAt = again, cause, at
}
