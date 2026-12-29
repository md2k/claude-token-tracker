package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Claude Code prices a model it does not know (anything a LiteLLM gateway serves
// that is not Claude) with a default tier, and bills uncached input as cache
// writes, so its own cost figure can be several times too high. A gateway that
// records spend per session knows the real figure. This file asks for it.

const (
	gwNone        = "none"        // no gateway in use for this session
	gwPending     = "pending"     // gateway in use, no answer yet
	gwOK          = "ok"          // usd is what the gateway recorded
	gwUnavailable = "unavailable" // gateway in use, but it cannot report spend to this key
	gwStale       = "stale"       // usd was right once; lookups have failed since
	gwOff         = "off"         // the user turned spend lookups off

	gwMinInterval        = 30 * time.Second // between two fetches for one session
	gwSettle             = 10 * time.Second // spend rows land a few seconds after the reply
	gwUnavailableBackoff = 10 * time.Minute // after a refusal, and the longest wait after failures
	gwStaleAfter         = 3 * time.Minute  // of failed lookups before a figure counts as old
	gwSlowLookup         = 5 * time.Second  // a lookup running longer than this is catching up
	gwFetchTimeout       = 30 * time.Second // for one page
	gwMaxBody            = 64 << 20         // bytes read from one page of spend rows
	gwPageSize           = 500
	gwMaxPages           = 40
)

// GatewayCost is what the gateway recorded as spend for one session.
type GatewayCost struct {
	State string  `json:"state"`
	USD   float64 `json:"usd"`
	Rows  int     `json:"rows"`
	AsOf  int64   `json:"as_of"` // unix seconds of the last successful fetch
	// Claude Code's own figure when that fetch started: what it has added since
	// is the estimate of the spend that could not be looked up.
	ClaudeCostAt float64 `json:"claude_cost_at"`
	// A first count, or catching up after a pause, is still running.
	Counting bool `json:"counting,omitempty"`
	// When the oldest row found started. Replies well before it are not in USD:
	// Incomplete says there are some, EstimatedUSD what they cost at list rates.
	Oldest       int64   `json:"oldest,omitempty"`
	Incomplete   bool    `json:"incomplete,omitempty"`
	EstimatedUSD float64 `json:"estimated_usd,omitempty"`
}

// gatewayError means the gateway answered, but not with a spend listing.
type gatewayError struct {
	Status int
	Msg    string
}

func (e *gatewayError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("gateway answered HTTP %d: %s", e.Status, e.Msg)
	}
	return "gateway reply is not a spend listing: " + e.Msg
}

// refused reports an answer that will not change on its own soon: no access to
// the route, the route missing, or a reply that is not LiteLLM's spend listing.
func (e *gatewayError) refused() bool {
	switch e.Status {
	case 0, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed:
		return true
	}
	return e.Status >= 300 && e.Status < 400 // redirects are never followed, so it will not change by itself
}

// isGatewayBase is true for a base URL that is not Anthropic's own API.
func isGatewayBase(base string) bool {
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return false
	}
	return !strings.EqualFold(u.Hostname(), "api.anthropic.com")
}

func sessionIDFromPath(path string) string {
	return strings.TrimSuffix(filepath.Base(path), ".jsonl")
}

var errTooManyRows = errors.New("too many spend rows in one query")

type spendRow struct {
	SessionID string  `json:"session_id"`
	RequestID string  `json:"request_id"`
	StartTime string  `json:"startTime"`
	EndTime   string  `json:"endTime"`
	Spend     float64 `json:"spend"`
	started   time.Time
}

type spendPage struct {
	Data       *[]spendRow `json:"data"`
	TotalPages int         `json:"total_pages"`
}

func fetchSpendPage(client *http.Client, address, key string) (spendPage, error) {
	var listing spendPage
	ctx, cancel := context.WithTimeout(context.Background(), gwFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return listing, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return listing, errors.New("request failed") // the error text can carry the URL; keep it short
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return listing, &gatewayError{Status: resp.StatusCode, Msg: http.StatusText(resp.StatusCode)}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, gwMaxBody)).Decode(&listing); err != nil {
		return listing, &gatewayError{Msg: "bad JSON or listing too large"}
	}
	if listing.Data == nil {
		return listing, &gatewayError{Msg: "no data list"}
	}
	return listing, nil
}

// newGatewayClient never follows a redirect: the key must only go where the user
// pointed it. proxy is the one the session's own instance uses, empty for none;
// the daemon's environment is ignored, since it belongs to whichever session
// happened to start the daemon.
func newGatewayClient(proxy string) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if u, err := url.Parse(proxy); err == nil && u.Host != "" {
		transport.Proxy = http.ProxyURL(u)
	}
	return &http.Client{
		Transport: transport,
		Timeout:   gwFetchTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type spendFetcher func(base, key, proxy, sessionID string, from, to time.Time) (float64, int, error)

// gatewayState is one session's view of what its gateway recorded. The key is
// kept in memory only and is never logged or returned.
type gatewayState struct {
	mu         sync.Mutex
	base, key  string
	proxy      string // as this session's instance would use it
	cost       GatewayCost
	lastStart  time.Time
	retryAfter time.Time
	inFlight   bool

	claudeCost   float64   // Claude Code's figure, as the status line last reported it
	costAtStart  float64   // the same when the running fetch started
	failingSince time.Time // first failed lookup since the last good one
	failures     int       // failed lookups in a row
	spread       time.Duration
	off          bool      // spend lookups turned off for this session
	noPrices     bool      // the price list may not be read for this session
	oldest       time.Time // start of the oldest spend row found

	prices                modelPrices // for the estimate
	pricesAt, pricesRetry time.Time
	pricesFetching        bool
}

func (g *gatewayState) setOldest(base string, oldest time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.base == base {
		g.oldest = oldest
	}
}

func (g *gatewayState) setNoPrices(no bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.noPrices = no
}

// setOff turns spend lookups off or on, as the session's instance asks.
func (g *gatewayState) setOff(off bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.off = off
}

// failureBackoff doubles the wait with every failure in a row: a lookup that is
// too slow for the gateway must not be repeated at full pace.
func failureBackoff(failures int) time.Duration {
	d := gwMinInterval
	for i := 1; i < failures && d < gwUnavailableBackoff; i++ {
		d *= 2
	}
	return min(d, gwUnavailableBackoff)
}

func (g *gatewayState) reportClaudeCost(usd float64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.claudeCost = usd
}

// configure takes the gateway the session talks to, as the status line saw it.
func (g *gatewayState) configure(base, key, proxy string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	// Set fields one by one: the struct holds its own mutex, which must stay as is.
	if !isGatewayBase(base) || key == "" {
		g.base, g.key, g.proxy = "", "", ""
		g.cost = GatewayCost{}
		g.lastStart, g.retryAfter, g.failingSince = time.Time{}, time.Time{}, time.Time{}
		g.failures, g.prices, g.pricesAt, g.pricesRetry = 0, nil, time.Time{}, time.Time{}
		g.oldest = time.Time{}
		return
	}
	g.proxy = proxy
	switch {
	case g.base != base:
		// A different gateway: what the old one said no longer applies.
		g.base, g.key = base, key
		g.cost = GatewayCost{State: gwPending}
		g.lastStart, g.retryAfter, g.failingSince = time.Time{}, time.Time{}, time.Time{}
		g.failures, g.prices, g.pricesAt, g.pricesRetry = 0, nil, time.Time{}, time.Time{}
		g.oldest = time.Time{}
	case g.key != key:
		// A new key on the same gateway (temporary keys rotate): ask again at
		// once, and keep the figure until it answers.
		g.key = key
		g.lastStart, g.retryAfter, g.pricesRetry = time.Time{}, time.Time{}, time.Time{}
		g.failures = 0
		if g.cost.State != gwOK {
			g.cost = GatewayCost{State: gwPending}
		}
	}
}

func (g *gatewayState) snapshot() GatewayCost { return g.snapshotAt(time.Now()) }

func (g *gatewayState) snapshotAt(now time.Time) GatewayCost {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cost.State == "" {
		return GatewayCost{State: gwNone}
	}
	if g.off {
		return GatewayCost{State: gwOff}
	}
	c := g.cost
	if c.State == gwOK && !g.failingSince.IsZero() && now.Sub(g.failingSince) >= gwStaleAfter {
		c.State = gwStale
	}
	if !g.oldest.IsZero() && (c.State == gwOK || c.State == gwStale) {
		c.Oldest = g.oldest.Unix()
	}
	c.Counting = g.inFlight && (c.State == gwPending || now.Sub(g.lastStart) >= gwSlowLookup)
	return c
}

// needsRefresh decides whether to ask the gateway again. Work happens only while
// the session is active: a fetch is due once the transcript has changed after the
// last one had time to settle, and never more often than gwMinInterval.
func needsRefresh(now, lastStart, lastMod, retryAfter time.Time, inFlight bool) bool {
	if inFlight || now.Before(retryAfter) {
		return false
	}
	if lastStart.IsZero() {
		return true
	}
	if now.Sub(lastStart) < gwMinInterval {
		return false
	}
	return lastStart.Before(lastMod.Add(gwSettle))
}

// refreshAsync starts a fetch in the background when one is due; the caller
// reads the answer from snapshot and is never kept waiting.
func (g *gatewayState) refreshAsync(sessionID string, from, lastMod, now time.Time, fetch spendFetcher) {
	g.mu.Lock()
	if !g.failingSince.IsZero() {
		lastMod = now // keep trying while lookups fail, even with a still transcript
	}
	tooSoon := !g.lastStart.IsZero() && now.Sub(g.lastStart) < gwMinInterval+g.spread
	if g.base == "" || g.off || tooSoon || !needsRefresh(now, g.lastStart, lastMod, g.retryAfter, g.inFlight) {
		g.mu.Unlock()
		return
	}
	g.inFlight = true
	g.lastStart = now
	g.costAtStart = g.claudeCost
	g.spread = rand.N(gwJitter)
	base, key, proxy := g.base, g.key, g.proxy
	g.mu.Unlock()

	go func() {
		usd, rows, err := fetch(base, key, proxy, sessionID, from, now)
		g.finish(base, key, sessionID, usd, rows, err, time.Now())
	}()
}

func (g *gatewayState) finish(base, key, sessionID string, usd float64, rows int, err error, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.inFlight = false
	if g.base != base || g.key != key {
		return // the status line pointed the session elsewhere meanwhile
	}
	if err == nil {
		g.cost = GatewayCost{State: gwOK, USD: usd, Rows: rows, AsOf: now.Unix(), ClaudeCostAt: g.costAtStart}
		g.retryAfter, g.failingSince, g.failures = time.Time{}, time.Time{}, 0
		return
	}
	if g.failingSince.IsZero() {
		g.failingSince = now
	}
	var ge *gatewayError
	if errors.As(err, &ge) && ge.refused() {
		g.retryAfter = now.Add(gwUnavailableBackoff)
	} else {
		g.failures++
		g.retryAfter = now.Add(failureBackoff(g.failures))
	}
	if g.cost.State != gwOK { // keep the last good figure through a passing failure
		if g.cost.State != gwUnavailable && logger != nil {
			logger.Printf("Gateway spend unavailable for session %s: %v", sessionID, err)
		}
		g.cost = GatewayCost{State: gwUnavailable}
	}
}

type priceFetcher func(base, key, proxy string) (modelPrices, error)

// refreshPricesAsync reads the price list in the background, at most hourly.
func (g *gatewayState) refreshPricesAsync(now time.Time, fetch priceFetcher) {
	g.mu.Lock()
	if g.base == "" || g.noPrices || g.pricesFetching || now.Before(g.pricesRetry) || (g.prices != nil && now.Sub(g.pricesAt) < priceMaxAge) {
		g.mu.Unlock()
		return
	}
	g.pricesFetching = true
	base, key, proxy := g.base, g.key, g.proxy
	g.mu.Unlock()

	go func() {
		prices, err := fetch(base, key, proxy)
		g.mu.Lock()
		defer g.mu.Unlock()
		g.pricesFetching = false
		switch {
		case g.base != base:
		case err != nil:
			g.pricesRetry = time.Now().Add(priceBackoff)
		default:
			g.prices, g.pricesAt = prices, time.Now()
		}
	}()
}

func (g *gatewayState) priceList() modelPrices {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.noPrices {
		return nil
	}
	return g.prices // replaced as a whole, never changed in place
}
