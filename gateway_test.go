package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestIsGatewayBase(t *testing.T) {
	tests := map[string]bool{
		"":                              false,
		"https://api.anthropic.com":     false,
		"https://API.Anthropic.com/":    false,
		"https://ai-gw.example.test":    true,
		"http://192.168.1.5:4000":       true,
		"https://gw.example.test/proxy": true,
		"ai-gw.example.test":            false, // no scheme
		"ftp://gw.example.test":         false,
		"https://":                      false,
	}
	for base, want := range tests {
		if got := isGatewayBase(base); got != want {
			t.Errorf("isGatewayBase(%q) = %v, want %v", base, got, want)
		}
	}
}

func TestSessionIDFromPath(t *testing.T) {
	got := sessionIDFromPath("/Users/x/.claude/projects/-p/01fe6720-f91b-4cb6-80d5-81f9016365a7.jsonl")
	if got != "01fe6720-f91b-4cb6-80d5-81f9016365a7" {
		t.Errorf("sessionIDFromPath = %q", got)
	}
}

func TestFetchGatewaySpend(t *testing.T) {
	var gotAuth, gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath, gotQuery = r.Header.Get("Authorization"), r.URL.Path, r.URL.RawQuery
		page := `[{"session_id":"mine","startTime":"2026-12-29T09:40:00Z","spend":0.5,"model":"a","metadata":{"big":{"x":[1,2,3]}}},{"session_id":"other","spend":9}]`
		if r.URL.Query().Get("page") == "2" {
			page = `[{"session_id":"mine","startTime":"2026-12-29T09:41:00.123+00:00","spend":0.25},{"session_id":"mine-not","spend":3}]`
		}
		fmt.Fprintf(w, `{"data":%s,"total_pages":2}`, page)
	}))
	defer srv.Close()

	from := time.Date(2026, 12, 29, 9, 31, 0, 0, time.UTC)
	to := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	usd, rows, err := fetchGatewaySpend(newGatewayClient(""), spendStore{}, srv.URL+"/", "sk-test", "mine", from, to, nil)
	if err != nil {
		t.Fatal(err)
	}
	if usd != 0.75 || rows != 2 {
		t.Errorf("usd=%v rows=%d, want 0.75 and 2", usd, rows)
	}
	if gotAuth != "Bearer sk-test" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotPath != "/spend/logs/v2" {
		t.Errorf("path = %q", gotPath)
	}
	for _, want := range []string{"session_id=mine", "start_date=2026-12-29+08%3A31%3A00", "end_date=2026-12-30+12%3A00%3A00", "page=2"} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("query %q lacks %q", gotQuery, want)
		}
	}
}

func TestFetchGatewaySpendRefusals(t *testing.T) {
	var secondHits atomic.Int32
	second := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { secondHits.Add(1) }))
	defer second.Close()

	tests := []struct {
		name    string
		handler http.HandlerFunc
		refused bool
	}{
		{"forbidden route", func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", 403) }, true},
		{"missing route", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }, true},
		{"not a listing", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"detail":"x"}`)) }, true},
		{"html page", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`<html>`)) }, true},
		{"redirect is not followed", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, second.URL, 302) }, true},
		{"server error is passing", func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", 502) }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(tt.handler)
			defer srv.Close()
			_, _, err := fetchGatewaySpend(newGatewayClient(""), spendStore{}, srv.URL, "sk-test", "s", time.Now(), time.Now(), nil)
			var ge *gatewayError
			if !errors.As(err, &ge) {
				t.Fatalf("err = %v, want *gatewayError", err)
			}
			if ge.refused() != tt.refused {
				t.Errorf("refused() = %v, want %v (%v)", ge.refused(), tt.refused, err)
			}
			if strings.Contains(err.Error(), "sk-test") {
				t.Errorf("error text carries the key: %v", err)
			}
		})
	}
	if n := secondHits.Load(); n != 0 {
		t.Errorf("redirect target received %d requests, want 0 (the key must not follow redirects)", n)
	}
}

func TestNeedsRefresh(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	tests := []struct {
		name                         string
		lastStart, lastMod, retryAft time.Time
		inFlight                     bool
		want                         bool
	}{
		{"first ask", time.Time{}, ago(time.Hour), time.Time{}, false, true},
		{"already running", time.Time{}, ago(time.Hour), time.Time{}, true, false},
		{"too soon after the last fetch", ago(5 * time.Second), ago(time.Second), time.Time{}, false, false},
		{"transcript changed after the last fetch settled", ago(time.Minute), ago(20 * time.Second), time.Time{}, false, true},
		{"fetched after the last change settled", ago(time.Minute), ago(2 * time.Minute), time.Time{}, false, false},
		{"changed within the settle window of the last fetch", ago(time.Minute), ago(55 * time.Second), time.Time{}, false, true},
		{"backing off", time.Time{}, ago(time.Hour), now.Add(time.Minute), false, false},
		{"backoff over", ago(time.Hour), ago(30 * time.Minute), now.Add(-time.Second), false, true},
		{"unknown modification time", ago(time.Minute), time.Time{}, time.Time{}, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := needsRefresh(now, tt.lastStart, tt.lastMod, tt.retryAft, tt.inFlight); got != tt.want {
				t.Errorf("needsRefresh = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGatewayStateLifecycle(t *testing.T) {
	var g gatewayState
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	const base = "https://gw.example.test"

	if got := g.snapshotAt(now.Add(2 * time.Minute)).State; got != gwNone {
		t.Fatalf("fresh state = %q, want none", got)
	}
	g.configure("https://api.anthropic.com", "k1", "")
	if got := g.snapshotAt(now.Add(2 * time.Minute)).State; got != gwNone {
		t.Errorf("direct Anthropic state = %q, want none", got)
	}
	g.configure(base, "", "")
	if got := g.snapshotAt(now.Add(2 * time.Minute)).State; got != gwNone {
		t.Errorf("no key state = %q, want none", got)
	}

	g.configure(base, "k1", "")
	if got := g.snapshotAt(now.Add(2 * time.Minute)).State; got != gwPending {
		t.Fatalf("after configure = %q, want pending", got)
	}
	g.configure(base, "k1", "") // the status line repeats this on every refresh
	if got := g.snapshotAt(now.Add(2 * time.Minute)).State; got != gwPending {
		t.Errorf("repeat configure = %q, want pending", got)
	}

	g.finish(base, "k1", "s", 1.5, 3, nil, now)
	if c := g.snapshotAt(now.Add(2 * time.Minute)); c.State != gwOK || c.USD != 1.5 || c.Rows != 3 || c.AsOf != now.Unix() {
		t.Errorf("after success = %+v", c)
	}

	g.finish(base, "k1", "s", 0, 0, errors.New("request failed"), now.Add(time.Minute))
	if c := g.snapshotAt(now.Add(2 * time.Minute)); c.State != gwOK || c.USD != 1.5 {
		t.Errorf("a passing failure dropped the last good figure: %+v", c)
	}
	g.finish(base, "k1", "s", 0, 0, &gatewayError{Status: 403}, now.Add(2*time.Minute))
	if c := g.snapshotAt(now.Add(2 * time.Minute)); c.State != gwOK || c.USD != 1.5 {
		t.Errorf("a refusal after success dropped the last good figure: %+v", c)
	}
	if needsRefresh(now.Add(3*time.Minute), time.Time{}, now, g.retryAfter, false) {
		t.Error("should back off after a refusal")
	}

	g.configure(base, "k2", "") // new key, same gateway: the figure stays until it answers
	if c := g.snapshotAt(now.Add(2 * time.Minute)); c.State != gwOK || c.USD != 1.5 {
		t.Errorf("after key change = %+v, want the last figure", c)
	}
	g.finish(base, "k1", "s", 9, 9, nil, now) // late answer for the old key
	if got := g.snapshotAt(now.Add(2 * time.Minute)); got.USD != 1.5 {
		t.Errorf("a late answer for the old key was applied: %+v", got)
	}

	g.configure("https://other.example.test", "k2", "") // another gateway: nothing carries over
	if got := g.snapshotAt(now.Add(2 * time.Minute)).State; got != gwPending {
		t.Errorf("after gateway change = %q, want pending", got)
	}
	g.configure(base, "k2", "")

	g.finish(base, "k2", "s", 0, 0, &gatewayError{Status: 403}, now)
	if got := g.snapshotAt(now.Add(2 * time.Minute)).State; got != gwUnavailable {
		t.Errorf("never succeeded and refused = %q, want unavailable", got)
	}

	g.configure("", "", "") // back to a direct connection
	if got := g.snapshotAt(now.Add(2 * time.Minute)).State; got != gwNone {
		t.Errorf("after leaving the gateway = %q, want none", got)
	}
}

func TestGatewayClientProxy(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://daemon-env-proxy.example.test:8080")
	target, _ := http.NewRequest(http.MethodGet, "https://gw.example.test/spend/logs", nil)
	for proxy, want := range map[string]string{
		"":                          "",
		"http://proxy.example.test": "http://proxy.example.test",
		"not a url":                 "",
	} {
		pf := newGatewayClient(proxy).Transport.(*http.Transport).Proxy
		got := ""
		if pf != nil {
			u, err := pf(target)
			if err != nil {
				t.Fatal(err)
			}
			if u != nil {
				got = u.String()
			}
		}
		if got != want {
			t.Errorf("proxy %q: used %q, want %q (the daemon's own environment must not count)", proxy, got, want)
		}
	}
}

func TestFetchGatewaySpendTooManyPages(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fmt.Fprintf(w, `{"data":[{"session_id":"s","startTime":%q,"spend":1}],"total_pages":100000}`, time.Now().UTC().Format(time.RFC3339))
	}))
	defer srv.Close()
	usd, _, err := fetchGatewaySpend(newGatewayClient(""), spendStore{}, srv.URL, "sk-test", "s", time.Now(), time.Now(), nil)
	if err == nil || usd != 0 {
		t.Fatalf("usd = %v err = %v, want an error rather than a partial sum", usd, err)
	}
	if n := requests.Load(); n != gwMaxPages {
		t.Errorf("requests = %d, want %d", n, gwMaxPages)
	}
}

func TestGatewayStale(t *testing.T) {
	var g gatewayState
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	const base = "https://gw.example.test"
	g.configure(base, "k1", "")
	g.reportClaudeCost(23.49)
	g.costAtStart = 23.49
	g.finish(base, "k1", "s", 19.30, 5, nil, now)

	g.finish(base, "k1", "s", 0, 0, &gatewayError{Status: 401}, now.Add(time.Minute))
	if c := g.snapshotAt(now.Add(2 * time.Minute)); c.State != gwOK {
		t.Errorf("one minute of failures: %q, want still ok", c.State)
	}
	g.finish(base, "k1", "s", 0, 0, errors.New("request failed"), now.Add(3*time.Minute))
	c := g.snapshotAt(now.Add(4 * time.Minute))
	if c.State != gwStale || c.USD != 19.30 || c.ClaudeCostAt != 23.49 {
		t.Errorf("after three minutes of failures: %+v, want stale 19.30 from 23.49", c)
	}

	// A working key arrives: asked at once, and the figure is current again.
	g.configure(base, "k2", "")
	if !needsRefresh(now.Add(4*time.Minute), g.lastStart, time.Time{}, g.retryAfter, false) {
		t.Error("a new key should be tried at once")
	}
	g.finish(base, "k2", "s", 20.10, 6, nil, now.Add(5*time.Minute))
	if c := g.snapshotAt(now.Add(time.Hour)); c.State != gwOK || c.USD != 20.10 {
		t.Errorf("after recovery: %+v", c)
	}
}
