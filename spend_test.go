package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"
)

type fakeRow struct {
	id    string
	at    time.Time
	spend float64
}

// ledger answers /spend/logs/v2 like the gateway: filtered by start time, newest first, paged.
type ledger struct {
	mu      sync.Mutex
	rows    []fakeRow
	spans   []time.Duration // requested range of each first page
	starts  []time.Time
	failAt  int // fail this query (1-based), 0 never
	queries int
}

func (l *ledger) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	const layout = "2006-01-02 15:04:05"
	q := r.URL.Query()
	from, _ := time.Parse(layout, q.Get("start_date"))
	to, _ := time.Parse(layout, q.Get("end_date"))
	size, _ := strconv.Atoi(q.Get("page_size"))
	page, _ := strconv.Atoi(q.Get("page"))
	if page == 1 {
		l.queries++
		l.spans, l.starts = append(l.spans, to.Sub(from)), append(l.starts, from)
	}
	if l.failAt == l.queries {
		http.Error(w, "timeout", http.StatusGatewayTimeout)
		return
	}
	var hit []fakeRow
	for _, row := range l.rows {
		if !row.at.Before(from) && !row.at.After(to.Add(time.Second-1)) {
			hit = append(hit, row)
		}
	}
	sort.Slice(hit, func(i, j int) bool { return hit[i].at.After(hit[j].at) })
	out := []map[string]any{}
	for i := (page - 1) * size; i < len(hit) && i < page*size; i++ {
		out = append(out, map[string]any{"session_id": "s", "request_id": hit[i].id,
			"startTime": hit[i].at.Format(time.RFC3339Nano), "spend": hit[i].spend})
	}
	json.NewEncoder(w).Encode(map[string]any{"data": out, "total_pages": (len(hit) + size - 1) / size})
}

var spendNow = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

// longSession has a row every 6 hours for 40 days, one dollar each.
func longSession() (*ledger, time.Time) {
	l := &ledger{}
	start := spendNow.AddDate(0, 0, -40)
	for i := 0; i < 160; i++ {
		l.rows = append(l.rows, fakeRow{fmt.Sprint("r", i), start.Add(time.Duration(i)*6*time.Hour + time.Millisecond), 1})
	}
	return l, start
}

func TestSpendIncremental(t *testing.T) {
	l, start := longSession()
	srv := httptest.NewServer(l)
	defer srv.Close()
	store := spendStore{dir: filepath.Join(t.TempDir(), "spend")}
	ask := func(now time.Time) (float64, int) {
		t.Helper()
		usd, rows, err := fetchGatewaySpend(newGatewayClient(""), store, srv.URL, "sk-secret", "s", start, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		return usd, rows
	}

	if usd, rows := ask(spendNow); usd != 160 || rows != 160 {
		t.Fatalf("first count = %v in %d rows, want 160", usd, rows)
	}
	for i, span := range l.spans[:len(l.spans)-1] {
		if span != spendStep {
			t.Fatalf("query %d spans %v, want one step", i, span)
		}
	}
	saved := store.load("s", srv.URL)
	if saved.Through.Before(spendNow.Add(-26*time.Hour)) || saved.Rows < 150 {
		t.Errorf("checkpoint = %+v, want close behind the newest row", saved)
	}
	raw, _ := os.ReadFile(store.file("s"))
	info, _ := os.Stat(store.file("s"))
	if string(raw) == "" || info.Mode().Perm() != 0o600 {
		t.Errorf("checkpoint file mode %v", info.Mode().Perm())
	}
	if jsonHas(raw, "sk-secret") {
		t.Errorf("checkpoint holds a key: %s", raw)
	}

	// Later: new rows, and one that started earlier but was written late.
	l.mu.Lock()
	l.queries, l.spans, l.starts = 0, nil, nil
	l.rows = append(l.rows,
		fakeRow{"new", spendNow.Add(time.Hour), 2},
		fakeRow{"late", saved.Through.Add(time.Second), 4})
	l.mu.Unlock()
	if usd, rows := ask(spendNow.Add(time.Hour + time.Minute)); usd != 166 || rows != 162 {
		t.Errorf("second count = %v in %d rows, want 166 in 162", usd, rows)
	}
	if l.queries != 1 || l.starts[0].Before(saved.Through.Add(-time.Second)) {
		t.Errorf("queries = %d from %v, want one, from the checkpoint %v", l.queries, l.starts, saved.Through)
	}
	// Asking again counts nothing twice.
	if usd, _ := ask(spendNow.Add(time.Hour + 2*time.Minute)); usd != 166 {
		t.Errorf("third count = %v, want 166", usd)
	}
}

func jsonHas(raw []byte, s string) bool {
	var m map[string]any
	json.Unmarshal(raw, &m)
	for _, v := range m {
		if v == s {
			return true
		}
	}
	return false
}

func TestSpendResumesAfterFailure(t *testing.T) {
	l, start := longSession()
	l.failAt = 20
	srv := httptest.NewServer(l)
	defer srv.Close()
	store := spendStore{dir: t.TempDir()}
	fetch := func() (float64, error) {
		usd, _, err := fetchGatewaySpend(newGatewayClient(""), store, srv.URL, "k", "s", start, spendNow, nil)
		return usd, err
	}
	if usd, err := fetch(); err == nil || usd != 0 {
		t.Fatalf("usd = %v err = %v, want an error and no partial figure", usd, err)
	}
	l.mu.Lock()
	l.failAt, l.queries = 0, 0
	l.mu.Unlock()
	if usd, err := fetch(); err != nil || usd != 160 {
		t.Fatalf("resumed = %v, %v; want 160", usd, err)
	}
	if l.queries > 25 {
		t.Errorf("queries after the failure = %d, want to carry on where it stopped", l.queries)
	}
}

func TestSpendPagingCountsOnce(t *testing.T) {
	// the same row on two pages, as when newer rows arrive while paging
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		row := `{"session_id":"s","request_id":"a","startTime":"2026-12-29T11:00:00Z","spend":1}`
		fmt.Fprintf(w, `{"data":[%s],"total_pages":2}`, row)
	}))
	defer srv.Close()
	usd, rows, err := fetchGatewaySpend(newGatewayClient(""), spendStore{}, srv.URL, "k", "s", spendNow.Add(-2*time.Hour), spendNow, nil)
	if err != nil || usd != 1 || rows != 1 {
		t.Errorf("usd = %v rows = %d err = %v, want 1 once", usd, rows, err)
	}
}

func TestSpendStore(t *testing.T) {
	dir := t.TempDir()
	store := spendStore{dir: dir}
	store.save("s", checkpoint{Base: "https://a.example.test", Through: spendNow, USD: 5, Rows: 2, Oldest: spendNow})
	if got := store.load("s", "https://a.example.test"); got.USD != 5 {
		t.Errorf("load = %+v", got)
	}
	if got := store.load("s", "https://b.example.test"); got.USD != 0 || !got.Through.IsZero() {
		t.Errorf("another gateway got %+v", got)
	}
	for _, id := range []string{"", "../x", "a/b", ".hidden"} {
		if store.file(id) != "" {
			t.Errorf("session id %q must not name a file", id)
		}
	}
	if spendDir("/h/.claude/token-tracker.pid") != "/h/.claude/token-tracker-spend" || spendDir("") != "" {
		t.Error("spendDir")
	}
	store.prune(time.Now())
	if _, err := os.Stat(store.file("s")); err != nil {
		t.Error("a fresh checkpoint was removed")
	}
	store.prune(time.Now().Add(spendStateMaxAge + time.Hour))
	if _, err := os.Stat(store.file("s")); err == nil {
		t.Error("an old checkpoint was kept")
	}
}
