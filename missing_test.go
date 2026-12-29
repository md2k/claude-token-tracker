package main

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRepliesBefore(t *testing.T) {
	oldest := at(1000)
	records := []usageRecord{{at: at(0), input: 1}, {at: at(10), input: 2, copied: true}, {at: at(950), input: 3}, {at: at(1001), input: 4}}
	got := repliesBefore(records, oldest)
	if len(got) != 1 || got[0].input != 1 {
		t.Errorf("missing = %+v, want only the first: copies are billed elsewhere and 950 is within the margin", got)
	}
	if own := ownReplies(records); len(own) != 3 {
		t.Errorf("own = %d, want 3", len(own))
	}
}

func TestCopiedLine(t *testing.T) {
	for name, tc := range map[string]struct {
		data map[string]interface{}
		want bool
	}{
		"own":                 {map[string]interface{}{}, false},
		"same session":        {map[string]interface{}{"requestSessionId": "s"}, false},
		"from another":        {map[string]interface{}{"requestSessionId": "other"}, true},
		"branched":            {map[string]interface{}{"forkedFrom": map[string]interface{}{}}, true},
		"not a session value": {map[string]interface{}{"requestSessionId": 5.0}, false},
	} {
		if got := copiedLine(tc.data, "s"); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// The gateway has only the recent part of a session: the older replies are
// priced and the total is flagged.
func TestTokensHandlerMissingHistory(t *testing.T) {
	setupTestDaemon(t)
	recent := time.Now().UTC().Add(-time.Minute)
	old := recent.AddDate(0, 0, -100)
	var priced atomic.Bool
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/spend/"):
			from, _ := time.Parse("2006-01-02 15:04:05", r.URL.Query().Get("start_date"))
			to, _ := time.Parse("2006-01-02 15:04:05", r.URL.Query().Get("end_date"))
			data := ""
			if !recent.Before(from) && recent.Before(to) {
				data = fmt.Sprintf(`{"session_id":"sess-m","request_id":"new","startTime":%q,"spend":2}`, recent.Format(time.RFC3339))
			}
			fmt.Fprintf(w, `{"data":[%s],"total_pages":1}`, data)
		case priced.Load():
			w.Write([]byte(`{"data":[{"model_name":"claude-sonnet-5-6","model_info":{"input_cost_per_token":0.5,"output_cost_per_token":1}}]}`))
		default:
			http.Error(w, "no", http.StatusForbidden)
		}
	}))
	defer gw.Close()

	line := func(id string, when time.Time, extra string) string {
		l := assistantLine(id, "claude-sonnet-5-6", when.Format(time.RFC3339), 10, 4, 0)
		return "{" + extra + l[1:]
	}
	path := writeTranscript(t, "sess-m",
		line("old", old, ""),
		line("fork", old, `"requestSessionId":"another",`),
		line("new", recent, ""))
	headers := map[string]string{"X-Gateway-Base-Url": gw.URL, "X-Gateway-Key": "sk-secret"}
	wait := func(done func(map[string]any) bool) map[string]any {
		t.Helper()
		var c map[string]any
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if c = gatewayOf(t, getTokens(t, path, headers)); done(c) {
				return c
			}
		}
		t.Fatalf("gateway_cost = %v", c)
		return nil
	}

	// Without prices: marked, nothing added.
	c := wait(func(c map[string]any) bool { return c["state"] == gwOK })
	if c["incomplete"] != true || c["usd"] != 2.0 || c["estimated_usd"] != nil {
		t.Fatalf("without prices: %v", c)
	}
	// With prices: the old reply only, 10*0.5 + 4*1; the copy is not counted.
	tr, _ := daemon.getOrCreateTracker(path)
	// let the refused price request finish before clearing its retry delay
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		tr.gw.mu.Lock()
		refused := !tr.gw.pricesFetching && !tr.gw.pricesRetry.IsZero()
		if refused {
			tr.gw.pricesRetry = time.Time{}
		}
		tr.gw.mu.Unlock()
		if refused {
			priced.Store(true)
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the price list was never asked for")
		}
	}
	c = wait(func(c map[string]any) bool { return c["estimated_usd"] != nil })
	if math.Abs(c["estimated_usd"].(float64)-9) > 1e-9 || c["incomplete"] != true {
		t.Errorf("with prices: %v", c)
	}
}

// Rows the gateway deletes after they were counted stay counted, so nothing is missing.
func TestOldestSurvivesDeletion(t *testing.T) {
	l := &ledger{rows: []fakeRow{{"a", spendNow.AddDate(0, 0, -100), 1}, {"b", spendNow.Add(-time.Hour), 1}}}
	srv := httptest.NewServer(l)
	defer srv.Close()
	store := spendStore{dir: t.TempDir()}
	start := spendNow.AddDate(0, 0, -100)
	var active spans // without these a hundred days are walked one by one
	active = active.add(start).add(spendNow.Add(-time.Hour))
	for round := 0; round < 2; round++ {
		usd, _, err := fetchGatewaySpend(newGatewayClient(""), store, srv.URL, "k", "s", start, spendNow, active)
		if err != nil || usd != 2 {
			t.Fatalf("round %d: usd = %v err = %v", round, usd, err)
		}
		if got := store.load("s", srv.URL).Oldest; !got.Equal(start) {
			t.Fatalf("round %d: oldest = %v, want %v", round, got, start)
		}
		l.mu.Lock()
		l.rows = l.rows[1:]
		l.mu.Unlock()
	}
	store.save("t", checkpoint{Base: srv.URL, Rows: 3, USD: 3})
	if got := store.load("t", srv.URL); got.Rows != 0 {
		t.Error("a total saved without its oldest row must be counted again")
	}
}
