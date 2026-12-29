package main

import (
	"math/rand/v2"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

func at(minutes int) time.Time {
	return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(minutes) * time.Minute)
}

func TestSpans(t *testing.T) {
	// the same times in any order give the same stretches
	times := []int{0, 30, 100, 400, 401, 1000, 1110, 1235, 5000}
	want := spans{{at(0), at(100)}, {at(400), at(401)}, {at(1000), at(1110)}, {at(1235), at(1235)}, {at(5000), at(5000)}}
	for round := 0; round < 50; round++ {
		shuffled := slices.Clone(times)
		rand.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		var s spans
		for _, m := range shuffled {
			s = s.add(at(m))
		}
		if !slices.Equal(s, want) {
			t.Fatalf("order %v gave %v", shuffled, s)
		}
	}
	w := want.windows()
	if w[0].from != at(-60) || w[0].to != at(160) {
		t.Errorf("window = %v", w[0])
	}
}

func TestLineTime(t *testing.T) {
	got, ok := lineTime(`{"type":"user","message":{"content":"say \"timestamp\":\"1999-01-01T00:00:00Z\""},"timestamp":"2026-12-29T10:00:00.123Z"}`)
	if !ok || got.Hour() != 10 || got.Year() != 2026 {
		t.Errorf("lineTime = %v %v", got, ok)
	}
	for _, line := range []string{`{"type":"x"}`, `{"timestamp":"soon"}`, `{"timestamp":"`} {
		if _, ok := lineTime(line); ok {
			t.Errorf("%q gave a time", line)
		}
	}
}

func TestOverlap(t *testing.T) {
	for seconds, want := range map[float64]time.Duration{0: spendOverlapUnknown, 30: spendOverlapMin, 200: 400 * time.Second, 9000: spendOverlapMax} {
		if got := (checkpoint{Longest: seconds}).overlap(); got != want {
			t.Errorf("longest %vs: overlap %v, want %v", seconds, got, want)
		}
	}
}

// A 45-day session worked on three of those days: only those are asked about,
// and resuming after two more weeks skips them too.
func TestSpendAsksOnlyAboutWork(t *testing.T) {
	start := spendNow.AddDate(0, 0, -45)
	l := &ledger{}
	var active spans
	work := func(from time.Time, id string) {
		for i := 0; i < 10; i++ {
			when := from.Add(time.Duration(i) * 10 * time.Minute)
			active = active.add(when)
			l.rows = append(l.rows, fakeRow{id + string(rune('a'+i)), when.Add(time.Second), 1})
		}
	}
	work(start, "one")
	work(start.AddDate(0, 0, 20), "two")
	work(spendNow.Add(-2*time.Hour), "three")

	srv := httptest.NewServer(l)
	defer srv.Close()
	store := spendStore{dir: t.TempDir()}
	ask := func(now time.Time) float64 {
		t.Helper()
		l.queries, l.spans, l.starts = 0, nil, nil
		usd, _, err := fetchGatewaySpend(newGatewayClient(""), store, srv.URL, "k", "s", start, now, active)
		if err != nil {
			t.Fatal(err)
		}
		return usd
	}
	if usd := ask(spendNow); usd != 30 || l.queries != 3 {
		t.Fatalf("first count = %v in %d queries, want 30 in 3", usd, l.queries)
	}
	if usd := ask(spendNow.Add(time.Minute)); usd != 30 || l.queries != 1 {
		t.Errorf("refresh = %v in %d queries, want 30 in 1", usd, l.queries)
	}

	later := spendNow.AddDate(0, 0, 14)
	work(later.Add(-2*time.Hour), "four")
	if usd := ask(later); usd != 40 || l.queries != 2 {
		t.Errorf("after a two week pause = %v in %d queries from %v, want 40 in 2", usd, l.queries, l.starts)
	}
	if got := store.load("s", srv.URL); got.Through.After(later) {
		t.Errorf("checkpoint %v is past now", got.Through)
	}
}

// A time far ahead in the transcript must not move the checkpoint past now.
func TestSpendIgnoresTheFuture(t *testing.T) {
	l := &ledger{rows: []fakeRow{{"a", spendNow.Add(-time.Minute), 1}}}
	srv := httptest.NewServer(l)
	defer srv.Close()
	store := spendStore{dir: t.TempDir()}
	var active spans
	active = active.add(spendNow.Add(-time.Minute)).add(spendNow.AddDate(1, 0, 0))
	for i := 0; i < 2; i++ {
		usd, _, err := fetchGatewaySpend(newGatewayClient(""), store, srv.URL, "k", "s", spendNow.Add(-time.Hour), spendNow, active)
		if err != nil || usd != 1 {
			t.Fatalf("usd = %v err = %v", usd, err)
		}
		if got := store.load("s", srv.URL); got.Through.After(spendNow) {
			t.Fatalf("checkpoint %v is past now", got.Through)
		}
	}
}

func TestCounting(t *testing.T) {
	var g gatewayState
	now := at(0)
	const base = "https://gw.example.test"
	g.configure(base, "k", "")
	if g.snapshotAt(now).Counting {
		t.Error("nothing running yet")
	}
	g.inFlight, g.lastStart = true, now
	if !g.snapshotAt(now).Counting {
		t.Error("a first count must show")
	}
	g.finish(base, "k", "s", 1, 1, nil, now)
	g.inFlight, g.lastStart = true, now
	if g.snapshotAt(now.Add(time.Second)).Counting {
		t.Error("an ordinary refresh must not show")
	}
	if !g.snapshotAt(now.Add(gwSlowLookup)).Counting {
		t.Error("a catch-up must show")
	}
}
