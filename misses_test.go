package main

import "testing"

func TestCacheMisses(t *testing.T) {
	setupTestDaemon(t)
	daemon.config.CacheDropThreshold = 100
	const sonnet, other = "claude-sonnet-5-6", "claude-sonnet-5-5"
	line := func(id, model, at string, read, write int) string {
		return cacheLine(id, model, "2026-12-29T"+at+"Z", read, 0, write)
	}
	path := writeTranscript(t, "misses",
		line("m1", sonnet, "10:00:00", 0, 1000),
		line("m2", sonnet, "10:01:00", 1000, 50),
		line("m3", sonnet, "11:41:00", 0, 1100), // idle past the 1h lifetime
		line("m4", sonnet, "11:42:00", 1100, 20),
		line("m5", other, "11:43:00", 0, 900), // model switch, shorter prompt
		line("m6", other, "11:44:00", 900, 10),
		// error notice, in the shape Claude Code writes it: no tokens at all
		`{"type":"assistant","timestamp":"2026-12-29T11:45:00Z","message":{"id":"m7","model":"<synthetic>","usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}`,
		line("m8", other, "11:46:00", 910, 5),
	)
	tr, err := newSessionTracker(path)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.stop()

	if tr.invalidationCount != 2 {
		t.Errorf("misses = %d, want 2 (a line with no prompt tokens is not one)", tr.invalidationCount)
	}
	// Every line has 1 uncached input token. Idle miss: 1101 sent again or new, of
	// which the 1051 already sent count. Switch: 901, all of it sent before.
	if want := int64(1051 + 901); tr.misses.rewritten != want {
		t.Errorf("rewritten = %d, want %d", tr.misses.rewritten, want)
	}
	if tr.misses.lastCause != "model switch" || tr.misses.lastRewritten != 901 {
		t.Errorf("last miss = %q %d", tr.misses.lastCause, tr.misses.lastRewritten)
	}
}

func TestMissCause(t *testing.T) {
	setupTestDaemon(t)
	daemon.config.CacheDropThreshold = 100
	for name, tc := range map[string]struct{ second, want string }{
		"idle":    {cacheLine("m2", "claude-sonnet-5-6", "2026-12-29T11:40:00Z", 0, 0, 1000), "idle 100m"},
		"unknown": {cacheLine("m2", "claude-sonnet-5-6", "2026-12-29T10:01:00Z", 0, 0, 1000), "unknown"},
	} {
		path := writeTranscript(t, "cause-"+name,
			cacheLine("m1", "claude-sonnet-5-6", "2026-12-29T10:00:00Z", 1000, 0, 10), tc.second)
		tr, err := newSessionTracker(path)
		if err != nil {
			t.Fatal(err)
		}
		tr.stop()
		if tr.misses.lastCause != tc.want {
			t.Errorf("%s: cause = %q, want %q", name, tr.misses.lastCause, tc.want)
		}
	}
}

func TestMissWithoutCacheWrites(t *testing.T) {
	setupTestDaemon(t)
	daemon.config.CacheDropThreshold = 100
	// Providers like DeepSeek report no writes: what is sent again is plain input.
	path := writeTranscript(t, "nowrites",
		assistantLine("m1", deepseekRouterID, "2026-12-29T10:00:00Z", 50, 1, 2000),
		assistantLine("m2", deepseekRouterID, "2026-12-29T15:00:00Z", 2100, 1, 0))
	tr, err := newSessionTracker(path)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.stop()
	if tr.misses.rewritten != 2050 || tr.misses.lastCause != "unknown" {
		t.Errorf("rewritten = %d cause = %q, want 2050 and unknown (no known lifetime)", tr.misses.rewritten, tr.misses.lastCause)
	}
}
