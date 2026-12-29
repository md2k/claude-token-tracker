package main

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func cacheLine(id, model, ts string, read, create5m, create1h int) string {
	return `{"type":"assistant","timestamp":"` + ts + `","message":{"id":"` + id + `","model":"` + model + `","usage":{"input_tokens":1,"output_tokens":1,` +
		`"cache_read_input_tokens":` + itoa(read) + `,"cache_creation_input_tokens":` + itoa(create5m+create1h) + `,` +
		`"cache_creation":{"ephemeral_5m_input_tokens":` + itoa(create5m) + `,"ephemeral_1h_input_tokens":` + itoa(create1h) + `}}}}`
}

func appendTo(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func TestCacheTTLFollowsLatestWrite(t *testing.T) {
	setupTestDaemon(t)
	const m = "claude-sonnet-5-6"
	path := writeTranscript(t, "ttl", cacheLine("msg_1", m, "2026-12-29T10:00:00Z", 0, 0, 500))
	tr, err := newSessionTracker(path)
	if err != nil {
		t.Fatal(err)
	}
	tr.stop() // parse by hand below
	if tr.cacheTTL != 3600 {
		t.Fatalf("after a 1h write ttl = %d, want 3600", tr.cacheTTL)
	}
	if tr.lastCacheReadTime.IsZero() {
		t.Error("a write alone must start the countdown")
	}

	step := func(line string, wantTTL int, wantAt string) {
		t.Helper()
		appendTo(t, path, line+"\n")
		if err := tr.parseFile(); err != nil {
			t.Fatal(err)
		}
		if tr.cacheTTL != wantTTL {
			t.Errorf("ttl = %d, want %d", tr.cacheTTL, wantTTL)
		}
		if got := tr.lastCacheReadTime.UTC().Format(time.RFC3339); got != wantAt {
			t.Errorf("countdown start = %s, want %s", got, wantAt)
		}
	}
	step(cacheLine("msg_2", m, "2026-12-29T10:01:00Z", 500, 0, 0), 3600, "2026-12-29T10:01:00Z") // a read keeps the tier and restarts
	step(cacheLine("msg_3", m, "2026-12-29T10:02:00Z", 500, 40, 0), 300, "2026-12-29T10:02:00Z")
	step(cacheLine("msg_4", m, "2026-12-29T10:03:00Z", 0, 0, 0), 300, "2026-12-29T10:02:00Z") // no cache use
}

func TestUnfinishedLineIsReadLater(t *testing.T) {
	setupTestDaemon(t)
	path := writeTranscript(t, "partial", cacheLine("msg_1", "claude-sonnet-5-6", "2026-12-29T10:00:00Z", 0, 10, 0))
	tr, err := newSessionTracker(path)
	if err != nil {
		t.Fatal(err)
	}
	tr.stop()

	next := cacheLine("msg_2", "claude-sonnet-5-6", "2026-12-29T10:01:00Z", 100, 0, 0)
	for _, chunk := range []string{next[:40], next[40:] + "\n"} {
		appendTo(t, path, chunk)
		if err := tr.parseFile(); err != nil {
			t.Fatal(err)
		}
	}
	if tr.usage.CacheReadTokens != 100 || tr.usage.InputTokens != 2 {
		t.Errorf("usage = %+v, want the line written in two halves counted once", tr.usage)
	}
}

func TestSubagents(t *testing.T) {
	setupTestDaemon(t)
	const m = "claude-sonnet-5-6"
	path := writeTranscript(t, "parent", cacheLine("msg_main", m, "2026-12-29T10:00:00Z", 0, 0, 500))

	// No subagent directory yet.
	reply := getTokens(t, path, nil)
	if reply["subagents_total"] != float64(0) || reply["subagents_running"] != float64(0) {
		t.Fatalf("without subagents: %v / %v", reply["subagents_running"], reply["subagents_total"])
	}

	dir := subagentDir(path)
	nested := filepath.Join(dir, "workflows", "wf_1")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	a, b := filepath.Join(dir, "agent-aaa"), filepath.Join(nested, "agent-bbb")
	appendTo(t, a+".meta.json", `{"agentType":"x"}`)
	appendTo(t, a+".jsonl", cacheLine("msg_a", "claude-haiku-5-5", "2026-12-29T10:05:00Z", 1000, 70, 0)+"\n")
	appendTo(t, b+".meta.json", `{"agentType":"x","finished":true}`)
	appendTo(t, b+".jsonl", cacheLine("msg_b", deepseekRouterID, "2026-12-29T10:05:00Z", 2000, 0, 0)+"\n")
	appendTo(t, filepath.Join(nested, "journal.jsonl"), cacheLine("msg_j", m, "2026-12-29T10:05:00Z", 9999, 0, 0)+"\n")

	reply = getTokens(t, path, nil)
	want := map[string]any{
		"subagents_running": float64(1), "subagents_total": float64(2),
		"cache_read_tokens": float64(3000), "cache_create_tokens": float64(570), "input_tokens": float64(3),
		// the main conversation's figures are not touched by subagents
		"last_cache_create_tokens": float64(500), "cache_ttl_seconds": float64(3600),
		"model": m, "non_anthropic_seen": true,
		// the subagents' own share, already part of the totals above
		"subagents_input_tokens": float64(2), "subagents_output_tokens": float64(2),
		"subagents_cache_read": float64(3000), "subagents_cache_create": float64(70),
	}
	for k, v := range want {
		if reply[k] != v {
			t.Errorf("%s = %v, want %v", k, reply[k], v)
		}
	}

	// Asking again counts nothing twice; finishing the first agent clears "running".
	if err := os.WriteFile(a+".meta.json", []byte(`{"agentType":"x","finished":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reply = getTokens(t, path, nil)
	if reply["subagents_running"] != float64(0) || reply["cache_read_tokens"] != float64(3000) {
		t.Errorf("after finish: running=%v cache_read=%v", reply["subagents_running"], reply["cache_read_tokens"])
	}

	// A killed agent never gets the mark: it stops counting once silent.
	appendTo(t, filepath.Join(dir, "agent-ccc.meta.json"), `{"agentType":"x"}`)
	tr, _ := daemon.getOrCreateTracker(path)
	if running, _ := tr.scanSubagents(time.Now()); running != 1 {
		t.Errorf("fresh unfinished agent: running = %d, want 1", running)
	}
	if running, _ := tr.scanSubagents(time.Now().Add(subagentStale + time.Minute)); running != 0 {
		t.Errorf("long-silent agent: running = %d, want 0", running)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
