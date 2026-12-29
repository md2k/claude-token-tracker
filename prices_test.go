package main

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func info(t *testing.T, text string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestCostOf(t *testing.T) {
	prices := modelPrices{
		"flat": info(t, `{"input_cost_per_token":2,"output_cost_per_token":10,"cache_read_input_token_cost":0.1,
			"cache_creation_input_token_cost":2.5,"cache_creation_input_token_cost_above_1hr":4}`),
		"nocache": info(t, `{"input_cost_per_token":1,"output_cost_per_token":3}`),
		"tiered": info(t, `{"input_cost_per_token":1,"output_cost_per_token":1,"input_cost_per_token_above_100k_tokens":5,
			"input_cost_per_token_above_200k_tokens":9,"input_cost_per_token_above_100k_tokens_batches":100}`),
		"offpeak": info(t, `{"input_cost_per_token":10,"output_cost_per_token":20,"off_peak_pricing":{"input_cost_per_token":5,
			"windows":[{"hours_utc":["10:00-00:00"],"weekdays":[1,2,3,4,5]},{"hours_utc":"00:00-00:00","weekdays":[6,7]}]}}`),
		"noprice": info(t, `{"mode":"chat"}`),
	}
	tuesday := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		r    usageRecord
		want float64
		ok   bool
	}{
		{"all kinds", usageRecord{model: "flat", input: 1, output: 1, read: 10, write5m: 2, write1h: 1}, 2 + 10 + 1 + 5 + 4, true},
		{"no cache rates: cache tokens at the input rate", usageRecord{model: "nocache", input: 1, read: 1, write1h: 1}, 3, true},
		{"under the tier", usageRecord{model: "tiered", input: 100000}, 100000, true},
		{"over 100k, batch rates ignored", usageRecord{model: "tiered", input: 100001}, 500005, true},
		{"over 200k", usageRecord{model: "tiered", input: 200001}, 1800009, true},
		{"peak", usageRecord{model: "offpeak", at: tuesday, input: 1, output: 1}, 30, true},
		{"off peak keeps unlisted rates", usageRecord{model: "offpeak", at: tuesday.Add(2 * time.Hour), input: 1, output: 1}, 25, true},
		{"weekend", usageRecord{model: "offpeak", at: tuesday.AddDate(0, 0, 4), input: 1}, 5, true},
		{"unknown model", usageRecord{model: "other", input: 1}, 0, false},
		{"model without price", usageRecord{model: "noprice", input: 1}, 0, false},
	}
	for _, c := range cases {
		got, ok := costOf(prices, c.r)
		if ok != c.ok || math.Abs(got-c.want) > 1e-6 {
			t.Errorf("%s: %v %v, want %v %v", c.name, got, ok, c.want, c.ok)
		}
	}
	if _, ok := estimateCost(prices, []usageRecord{{model: "flat", input: 1}, {model: "other", input: 1}}); ok {
		t.Error("a session with an unpriced model must have no estimate, not a partial one")
	}
	if usd, ok := estimateCost(prices, []usageRecord{{model: "flat", input: 1}, {model: "nocache", input: 1}}); !ok || usd != 3 {
		t.Errorf("estimate = %v %v", usd, ok)
	}
}

// Spend lookups turned off: nothing reads the spend logs, the session is priced here.
func TestTokensHandlerEstimateMode(t *testing.T) {
	setupTestDaemon(t)
	var spend, priced atomic.Int32
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/spend/") {
			spend.Add(1)
			return
		}
		priced.Add(1)
		w.Write([]byte(`{"data":[{"model_name":"deepseek-v4-pro","model_info":{"input_cost_per_token":0.5,"output_cost_per_token":2,"cache_read_input_token_cost":0.001}}]}`))
	}))
	defer gw.Close()
	path := writeTranscript(t, "sess-e",
		assistantLine("m1", deepseekRouterID, time.Now().UTC().Format(time.RFC3339), 10, 3, 1000))
	headers := map[string]string{"X-Gateway-Base-Url": gw.URL, "X-Gateway-Key": "sk-secret", "X-Cost-Mode": "estimate"}

	var reply map[string]any
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		reply = getTokens(t, path, headers)
		if reply["estimate"].(map[string]any)["state"] == gwOK {
			break
		}
	}
	est := reply["estimate"].(map[string]any)
	if est["state"] != gwOK || math.Abs(est["usd"].(float64)-12) > 1e-9 { // 10*0.5 + 3*2 + 1000*0.001
		t.Fatalf("estimate = %v, want 12", est)
	}
	if state := gatewayOf(t, reply)["state"]; state != gwOff {
		t.Errorf("gateway state = %v, want off", state)
	}
	for i := 0; i < 5; i++ {
		getTokens(t, path, headers)
	}
	time.Sleep(50 * time.Millisecond)
	if spend.Load() != 0 || priced.Load() != 1 {
		t.Errorf("spend lookups %d, price lookups %d; want 0 and 1", spend.Load(), priced.Load())
	}
}

func TestFailureBackoff(t *testing.T) {
	for n, want := range map[int]time.Duration{1: 30 * time.Second, 2: time.Minute, 3: 2 * time.Minute, 4: 4 * time.Minute, 5: 8 * time.Minute, 6: 10 * time.Minute, 99: 10 * time.Minute} {
		if got := failureBackoff(n); got != want {
			t.Errorf("failureBackoff(%d) = %v, want %v", n, got, want)
		}
	}
	var g gatewayState
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	g.configure("https://gw.example.test", "k", "")
	for i := 0; i < 3; i++ {
		g.finish("https://gw.example.test", "k", "s", 0, 0, &gatewayError{Status: 500}, now)
	}
	if got := g.retryAfter.Sub(now); got != 2*time.Minute {
		t.Errorf("after three 500s the wait is %v, want 2m", got)
	}
	g.finish("https://gw.example.test", "k", "s", 1, 1, nil, now)
	g.finish("https://gw.example.test", "k", "s", 0, 0, errors.New("timeout"), now)
	if got := g.retryAfter.Sub(now); got != 30*time.Second {
		t.Errorf("a success must reset the backoff, got %v", got)
	}
}

func TestCallLimiter(t *testing.T) {
	l := &callLimiter{max: 3, window: time.Minute}
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		if d := l.reserve("a", now); d != 0 {
			t.Fatalf("call %d made to wait %v", i, d)
		}
	}
	if d := l.reserve("a", now.Add(20*time.Second)); d != 40*time.Second {
		t.Errorf("wait = %v, want 40s", d)
	}
	if d := l.reserve("b", now); d != 0 {
		t.Error("another gateway has its own allowance")
	}
	if d := l.reserve("a", now.Add(time.Minute)); d != 0 {
		t.Errorf("after the window: %v", d)
	}
}

func TestPruneFollowsTranscripts(t *testing.T) {
	dir := t.TempDir()
	transcript := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(transcript, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	(spendStore{dir: dir, transcript: transcript}).save("kept", checkpoint{Base: "b"})
	(spendStore{dir: dir, transcript: transcript + ".gone"}).save("gone", checkpoint{Base: "b"})
	store := spendStore{dir: dir}
	store.prune(time.Now().Add(spendStateMaxAge * 4)) // however old
	if _, err := os.Stat(store.file("kept")); err != nil {
		t.Error("a resumable session lost its checkpoint")
	}
	if _, err := os.Stat(store.file("gone")); err == nil {
		t.Error("kept a checkpoint whose transcript is gone")
	}
}

// Both switches off: the gateway is not asked anything. Price list off alone: no
// price request, and nothing is priced.
func TestTokensHandlerSwitches(t *testing.T) {
	for name, tc := range map[string]struct {
		headers      map[string]string
		spend, price bool
		state        string
	}{
		"both off":   {map[string]string{"X-Cost-Mode": "estimate", "X-Price-List": "off"}, false, false, gwOff},
		"prices off": {map[string]string{"X-Price-List": "off"}, true, false, gwOK},
		"spend off":  {map[string]string{"X-Cost-Mode": "estimate"}, false, true, gwOff},
	} {
		t.Run(name, func(t *testing.T) {
			setupTestDaemon(t)
			var spend, priced atomic.Int32
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/spend/") {
					spend.Add(1)
					w.Write([]byte(`{"data":[],"total_pages":0}`))
					return
				}
				priced.Add(1)
				w.Write([]byte(`{"data":[{"model_name":"deepseek-v4-pro","model_info":{"input_cost_per_token":1,"output_cost_per_token":1}}]}`))
			}))
			defer gw.Close()
			path := writeTranscript(t, "sess-sw",
				assistantLine("m1", deepseekRouterID, time.Now().UTC().Format(time.RFC3339), 1, 1, 1))
			headers := map[string]string{"X-Gateway-Base-Url": gw.URL, "X-Gateway-Key": "sk-secret"}
			for k, v := range tc.headers {
				headers[k] = v
			}
			var reply map[string]any
			for i := 0; i < 15; i++ {
				reply = getTokens(t, path, headers)
				time.Sleep(20 * time.Millisecond)
			}
			if (spend.Load() > 0) != tc.spend || (priced.Load() > 0) != tc.price {
				t.Errorf("spend requests %d, price requests %d", spend.Load(), priced.Load())
			}
			if got := gatewayOf(t, reply)["state"]; got != tc.state {
				t.Errorf("state = %v, want %v", got, tc.state)
			}
			if reply["estimate"].(map[string]any)["state"] == gwOK && !tc.price {
				t.Error("priced without the price list")
			}
		})
	}
}

// A daemon flag holds even for a session that asks for the gateway.
func TestDaemonSwitchesWinOverSession(t *testing.T) {
	setupTestDaemon(t)
	daemon.config.NoSpend, daemon.config.NoPrices = true, true
	var requests atomic.Int32
	gw := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer gw.Close()
	path := writeTranscript(t, "sess-flag",
		assistantLine("m1", deepseekRouterID, time.Now().UTC().Format(time.RFC3339), 1, 1, 1))
	var reply map[string]any
	for i := 0; i < 10; i++ {
		reply = getTokens(t, path, map[string]string{"X-Gateway-Base-Url": gw.URL, "X-Gateway-Key": "sk-secret"})
		time.Sleep(20 * time.Millisecond)
	}
	if requests.Load() != 0 || gatewayOf(t, reply)["state"] != gwOff {
		t.Errorf("requests %d, state %v; want none and off", requests.Load(), gatewayOf(t, reply)["state"])
	}
}
