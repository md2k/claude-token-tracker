package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func setupTestDaemon(t *testing.T) {
	t.Helper()
	oldDaemon, oldLogger := daemon, logger
	daemon = &Daemon{
		config:   Config{MaxScanBufferSize: 1 << 20, CacheDropThreshold: 1000, CacheRebuildAlertDuration: time.Minute, Spend: true, Prices: true},
		sessions: make(map[string]*SessionTracker),
	}
	logger = log.New(io.Discard, "", 0)
	t.Cleanup(func() {
		for _, tr := range daemon.sessions {
			tr.stop()
		}
		daemon, logger = oldDaemon, oldLogger
	})
}

func assistantLine(id, model, ts string, input, output, cacheRead int) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"id":%q,"model":%q,"usage":{"input_tokens":%d,"output_tokens":%d,"cache_read_input_tokens":%d,"cache_creation_input_tokens":0}}}`,
		ts, id, model, input, output, cacheRead)
}

func writeTranscript(t *testing.T, name string, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name+".jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const deepseekRouterID = "claude-router-646565707365656b2d76342d70726f" // deepseek-v4-pro

func TestParseFileModels(t *testing.T) {
	setupTestDaemon(t)

	t.Run("mixed session", func(t *testing.T) {
		path := writeTranscript(t, "mixed",
			assistantLine("msg_1", deepseekRouterID, "2026-12-29T09:31:02.523Z", 10, 20, 1000),
			assistantLine("msg_1", deepseekRouterID, "2026-12-29T09:31:02.523Z", 10, 20, 1000), // logged twice
			assistantLine("msg_2", "claude-sonnet-5-5[1m]", "2026-12-29T09:32:00Z", 5, 6, 2000),
			assistantLine("msg_3", "<synthetic>", "2026-12-29T09:33:00Z", 0, 0, 0),
		)
		tr, err := newSessionTracker(path)
		if err != nil {
			t.Fatal(err)
		}
		defer tr.stop()

		if tr.lastModel.Real != "claude-sonnet-5-5[1m]" || !tr.lastModel.Anthropic {
			t.Errorf("lastModel = %+v, want the Sonnet message (synthetic ignored)", tr.lastModel)
		}
		if !tr.nonAnthropicSeen {
			t.Error("nonAnthropicSeen = false, want true after a DeepSeek message")
		}
		if !tr.modelsSeen["deepseek-v4-pro"] || !tr.modelsSeen["claude-sonnet-5-5[1m]"] || len(tr.modelsSeen) != 2 {
			t.Errorf("modelsSeen = %v", tr.modelsSeen)
		}
		if want := time.Date(2026, 12, 29, 9, 31, 2, 523000000, time.UTC); !tr.firstTimestamp.Equal(want) {
			t.Errorf("firstTimestamp = %v, want %v", tr.firstTimestamp, want)
		}
		if tr.usage.InputTokens != 15 || tr.usage.OutputTokens != 26 {
			t.Errorf("usage = %+v, want deduplicated 15 in / 26 out", tr.usage)
		}
	})

	t.Run("direct Claude only", func(t *testing.T) {
		path := writeTranscript(t, "direct",
			assistantLine("msg_1", "claude-opus-5-5", "2026-12-29T09:31:02Z", 1, 2, 3))
		tr, err := newSessionTracker(path)
		if err != nil {
			t.Fatal(err)
		}
		defer tr.stop()
		if tr.nonAnthropicSeen {
			t.Error("nonAnthropicSeen = true for a Claude-only session")
		}
	})
}

func getTokens(t *testing.T, path string, headers map[string]string) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/tokens?path="+path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	serveTokens(rec, req, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("/tokens = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "sk-secret") {
		t.Fatalf("/tokens reply carries the gateway key: %s", rec.Body.String())
	}
	return decodeReply(t, rec)
}

func decodeReply(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func gatewayOf(t *testing.T, reply map[string]any) map[string]any {
	t.Helper()
	gc, ok := reply["gateway_cost"].(map[string]any)
	if !ok {
		t.Fatalf("no gateway_cost in %v", reply)
	}
	return gc
}

func TestTokensHandlerGatewayCost(t *testing.T) {
	setupTestDaemon(t)

	var requests atomic.Int32
	var gotAuth atomic.Value
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/spend/") {
			http.NotFound(w, r) // the price list, asked for while the first lookup runs
			return
		}
		requests.Add(1)
		gotAuth.Store(r.Header.Get("Authorization"))
		w.Write([]byte(`{"data":[{"session_id":"sess-1","startTime":"` + time.Now().UTC().Format(time.RFC3339) + `","spend":0.5},{"session_id":"other","spend":9},{"session_id":"sess-1","startTime":"` + time.Now().UTC().Format(time.RFC3339) + `","spend":0.25}],"total_pages":1}`))
	}))
	defer gw.Close()

	path := writeTranscript(t, "sess-1",
		assistantLine("msg_1", deepseekRouterID, time.Now().UTC().Format(time.RFC3339), 10, 20, 1000))

	// No gateway headers: nothing to ask.
	reply := getTokens(t, path, nil)
	if got := gatewayOf(t, reply)["state"]; got != gwNone {
		t.Errorf("without headers state = %v, want none", got)
	}
	if reply["model"] != "deepseek-v4-pro" || reply["model_via_router"] != true || reply["model_anthropic"] != false || reply["non_anthropic_seen"] != true {
		t.Errorf("model fields = %v / %v / %v / %v", reply["model"], reply["model_via_router"], reply["model_anthropic"], reply["non_anthropic_seen"])
	}

	// Direct Anthropic: still nothing to ask, and no request leaves.
	getTokens(t, path, map[string]string{"X-Gateway-Base-Url": "https://api.anthropic.com", "X-Gateway-Key": "sk-secret"})
	if requests.Load() != 0 {
		t.Fatalf("a request went out for a direct Anthropic session")
	}

	// A gateway: the first reply is pending, the answer arrives without blocking.
	headers := map[string]string{"X-Gateway-Base-Url": gw.URL, "X-Gateway-Key": "sk-secret"}
	first := gatewayOf(t, getTokens(t, path, headers))
	if first["state"] != gwPending && first["state"] != gwOK {
		t.Errorf("first state = %v, want pending (or ok on a fast run)", first["state"])
	}
	deadline := time.Now().Add(3 * time.Second)
	var last map[string]any
	for time.Now().Before(deadline) {
		last = gatewayOf(t, getTokens(t, path, headers))
		if last["state"] == gwOK {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if last["state"] != gwOK || last["usd"] != 0.75 || last["rows"] != float64(2) {
		t.Fatalf("gateway_cost = %v, want ok / 0.75 / 2", last)
	}
	if gotAuth.Load() != "Bearer sk-secret" {
		t.Errorf("gateway received Authorization %q", gotAuth.Load())
	}

	// Repeated refreshes inside the interval do not hit the gateway again.
	for i := 0; i < 5; i++ {
		getTokens(t, path, headers)
	}
	time.Sleep(50 * time.Millisecond)
	if n := requests.Load(); n != 1 {
		t.Errorf("gateway got %d requests, want 1", n)
	}

	// Leaving the gateway clears the answer.
	if got := gatewayOf(t, getTokens(t, path, nil))["state"]; got != gwNone {
		t.Errorf("after dropping the headers state = %v, want none", got)
	}
}

func TestTokensHandlerGatewayRefusesSpend(t *testing.T) {
	setupTestDaemon(t)
	var requests atomic.Int32
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/spend/") {
			requests.Add(1)
		}
		http.Error(w, "route not allowed", http.StatusForbidden)
	}))
	defer gw.Close()

	path := writeTranscript(t, "sess-2",
		assistantLine("msg_1", "gpt-6-luna", time.Now().UTC().Format(time.RFC3339), 1, 1, 1))
	headers := map[string]string{"X-Gateway-Base-Url": gw.URL, "X-Gateway-Key": "sk-secret"}

	deadline := time.Now().Add(3 * time.Second)
	var state any
	for time.Now().Before(deadline) {
		state = gatewayOf(t, getTokens(t, path, headers))["state"]
		if state == gwUnavailable {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if state != gwUnavailable {
		t.Fatalf("state = %v, want unavailable", state)
	}
	for i := 0; i < 5; i++ {
		getTokens(t, path, headers)
	}
	time.Sleep(50 * time.Millisecond)
	if n := requests.Load(); n != 1 {
		t.Errorf("a refusing gateway got %d requests, want 1 (backoff)", n)
	}
}

func TestTwoGatewaysAtOnce(t *testing.T) {
	setupTestDaemon(t)

	type fake struct {
		srv   *httptest.Server
		wrong atomic.Int32 // requests that carried another gateway's key
	}
	start := func(session, key string, spend float64) *fake {
		f := &fake{}
		f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+key {
				f.wrong.Add(1)
			}
			fmt.Fprintf(w, `{"data":[{"session_id":%q,"startTime":"`+time.Now().UTC().Format(time.RFC3339)+`","spend":%v}],"total_pages":1}`, session, spend)
		}))
		t.Cleanup(f.srv.Close)
		return f
	}
	home := start("sess-home", "sk-secret-home", 0.5)
	second := start("sess-second", "sk-secret-second", 2.25)

	line := assistantLine("msg_1", deepseekRouterID, time.Now().UTC().Format(time.RFC3339), 1, 1, 1)
	sessions := []struct {
		path    string
		headers map[string]string
		want    float64
	}{
		{writeTranscript(t, "sess-home", line), map[string]string{"X-Gateway-Base-Url": home.srv.URL, "X-Gateway-Key": "sk-secret-home"}, 0.5},
		{writeTranscript(t, "sess-second", line), map[string]string{"X-Gateway-Base-Url": second.srv.URL, "X-Gateway-Key": "sk-secret-second"}, 2.25},
	}

	// Alternate between the two, as two status lines refreshing side by side do.
	got := make([]float64, len(sessions))
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		done := 0
		for i, s := range sessions {
			gc := gatewayOf(t, getTokens(t, s.path, s.headers))
			if gc["state"] == gwOK {
				got[i] = gc["usd"].(float64)
				done++
			}
		}
		if done == len(sessions) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	for i, s := range sessions {
		if got[i] != s.want {
			t.Errorf("session %d: usd = %v, want %v", i, got[i], s.want)
		}
	}
	if home.wrong.Load() != 0 || second.wrong.Load() != 0 {
		t.Errorf("a gateway received another gateway's key: home=%d second=%d", home.wrong.Load(), second.wrong.Load())
	}
}
