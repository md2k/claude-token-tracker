package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

// TokenUsage holds cumulative token counts for a session
type TokenUsage struct {
	InputTokens       int64 `json:"input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	CacheReadTokens   int64 `json:"cache_read_tokens"`
	CacheCreateTokens int64 `json:"cache_create_tokens"`
	CacheTier5mTokens int64 `json:"cache_tier_5m_tokens"`
	CacheTier1hTokens int64 `json:"cache_tier_1h_tokens"`
	WebSearchCount    int64 `json:"web_search_count"`
	WebFetchCount     int64 `json:"web_fetch_count"`
}

// SessionTracker tracks a single transcript file
type SessionTracker struct {
	path                   string
	lastSize               int64
	lastModTime            time.Time
	lastAccess             time.Time
	startTime              time.Time
	usage                  TokenUsage
	mu                     sync.RWMutex
	watcher                *fsnotify.Watcher
	stopChan               chan struct{}
	stopped                bool
	parseCount             int64
	totalParseTime         time.Duration
	cacheInvalidatedAt     time.Time
	lastCacheReadTokens    int64
	lastCacheCreateTokens  int64
	lastCacheTier5mTokens  int64
	lastCacheTier1hTokens  int64
	lastCacheReadTime      time.Time
	lastCacheEvent         string
	prevCacheReadTokens    int64
	prevCacheCreateTokens  int64
	invalidationCount      int64
	totalTokensInvalidated int64
	seenMessageIDs         map[string]bool // dedupe: transcript logs each API message 2-3x; count each once
	firstTimestamp         time.Time       // earliest transcript timestamp, bounds the gateway spend query
	lastModel              ModelInfo       // model of the latest assistant message
	modelsSeen             map[string]bool // real model names used in this session
	nonAnthropicSeen       bool            // some message was served by a non-Claude model
	gw                     gatewayState    // what the session's gateway recorded as spend
	records                []usageRecord   // per reply, for pricing the session here
	active                 spans           // when the main and subagent transcripts show work
	readOffset             int64           // end of the last complete line read from the transcript
	cacheTTL               int             // seconds, from the latest cache write in the main transcript
	subMu                  sync.Mutex      // serializes subagent scans, guards subFiles
	subFiles               map[string]subagentFile
	subUsage               TokenUsage // the subagents' share of usage
	misses                 cacheMisses
	prevRequest            cacheRequest // last main-conversation request that reached a model
}

// Config holds daemon configuration
type Config struct {
	Port                      int
	Timeout                   time.Duration
	IdleTimeout               time.Duration
	CacheRebuildAlertDuration time.Duration
	CacheTTLOffset            time.Duration
	CacheDropThreshold        int64
	MaxScanBufferSize         int
	LogLevel                  string
	PIDFile                   string
	NeverTimeout              bool
	NeverIdleStop             bool
	Spend                     bool // --cost gateway: read spend records for sessions that say nothing
	Prices                    bool // --prices: the same for the gateway's price list
}

// Daemon manages all session trackers
type Daemon struct {
	config      Config
	sessions    map[string]*SessionTracker
	mu          sync.RWMutex
	cleanupCh   chan struct{}
	lastRequest time.Time
	requestMu   sync.RWMutex
	keys        keyring // gateway keys handed over by key-tap
}

var (
	daemon *Daemon
	logger *log.Logger
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "key-tap" {
		os.Exit(defaultKeyTap().run(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}

	// Parse command-line flags
	config := parseFlags()

	// Setup logger
	logger = log.New(os.Stdout, "", log.LstdFlags)
	if config.LogLevel == "silent" {
		logger.SetOutput(io.Discard)
	}

	// Claim the port first: it is what makes one daemon the only one. Several
	// status lines can start a daemon at once, and a loser must not touch the PID
	// file or the socket on its way out.
	// Loopback only: the API is unauthenticated.
	addr := fmt.Sprintf("127.0.0.1:%d", config.Port)
	tcp, err := net.Listen("tcp", addr)
	if err != nil {
		logger.Fatalf("Server failed: %v", err)
	}

	// Write PID file
	if err := writePIDFile(config.PIDFile); err != nil {
		logger.Fatalf("Failed to write PID file: %v", err)
	}
	defer os.Remove(config.PIDFile)

	// Initialize daemon
	daemon = &Daemon{
		config:      config,
		sessions:    make(map[string]*SessionTracker),
		cleanupCh:   make(chan struct{}),
		lastRequest: time.Now(),
	}

	// Start cleanup goroutine if timeout is enabled
	if !config.NeverTimeout {
		go daemon.cleanupLoop()
	}

	// Start idle shutdown goroutine if enabled
	if !config.NeverIdleStop {
		go daemon.idleShutdownLoop()
	}

	if listener, err := listenSocket(socketPath(config.PIDFile)); err != nil {
		logger.Printf("No private socket, so no gateway cost: %v", err)
	} else {
		go http.Serve(listener, socketHandler())
	}

	go spendStore{dir: spendDir(config.PIDFile)}.prune(time.Now())

	// Setup HTTP server
	http.HandleFunc("/health", healthHandler)
	http.HandleFunc("/tokens", tokensHandler)
	http.HandleFunc("/status", statusHandler)
	http.HandleFunc("/metrics", metricsHandler)
	http.HandleFunc("/shutdown", shutdownHandler)

	logger.Printf("Token tracker daemon starting on %s (timeout: %v)", addr, formatTimeout(config))

	if err := http.Serve(tcp, nil); err != nil {
		logger.Fatalf("Server failed: %v", err)
	}
}

func parseFlags() Config {
	port := flag.Int("port", 7777, "HTTP server port")
	timeoutStr := flag.String("timeout", "5m", "Session inactivity timeout (e.g., 5m, 1h, or 'never')")
	idleTimeoutStr := flag.String("idle-timeout", "10m", "Daemon idle shutdown timeout (e.g., 10m, 1h, or 'never')")
	cacheRebuildAlertStr := flag.String("cache-rebuild-alert", "60s", "Cache rebuild alert duration (e.g., 30s, 60s, 90s)")
	cacheDropThreshold := flag.Int64("cache-drop-threshold", 10000, "Cache drop threshold in tokens to detect invalidation (default: 10000)")
	maxScanBuffer := flag.Int("max-scan-buffer", 100, "Max scanner buffer size in MB for parsing large JSONL lines (default: 100)")
	cacheTTLOffsetStr := flag.String("cache-ttl-offset", "10s", "Safety margin subtracted from cache TTL countdown (e.g., 10s, 30s)")
	logLevel := flag.String("log-level", "info", "Log level (info, silent)")
	pidFile := flag.String("pid-file", "", "PID file path (default: ~/.claude/token-tracker.pid)")

	// Reading from the gateway is opt-in: by the session, the config file the
	// status line reads, or these flags.
	cost := flag.String("cost", "estimate", "for sessions that say nothing: estimate, or gateway to read their spend records")
	prices := flag.Bool("prices", false, "for sessions that say nothing: read the gateway's price list")

	flag.Parse()

	// A mistyped switch must not pass unnoticed. "--prices false" would leave
	// "false" over and switch the list on.
	if *cost != "gateway" && *cost != "estimate" {
		fmt.Fprintf(os.Stderr, "Invalid --cost %q: use gateway or estimate\n", *cost)
		os.Exit(2)
	}
	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "Unexpected argument %q (write --prices or --prices=false)\n", flag.Arg(0))
		os.Exit(2)
	}

	// Parse session timeout
	var timeout time.Duration
	var neverTimeout bool
	if *timeoutStr == "never" {
		neverTimeout = true
		timeout = 0
	} else {
		var err error
		timeout, err = time.ParseDuration(*timeoutStr)
		if err != nil {
			log.Fatalf("Invalid timeout format: %v", err)
		}
	}

	// Parse idle timeout
	var idleTimeout time.Duration
	var neverIdleStop bool
	if *idleTimeoutStr == "never" {
		neverIdleStop = true
		idleTimeout = 0
	} else {
		var err error
		idleTimeout, err = time.ParseDuration(*idleTimeoutStr)
		if err != nil {
			log.Fatalf("Invalid idle-timeout format: %v", err)
		}
	}

	// Parse cache rebuild alert duration
	cacheRebuildAlert, err := time.ParseDuration(*cacheRebuildAlertStr)
	if err != nil {
		log.Fatalf("Invalid cache-rebuild-alert format: %v", err)
	}

	// Parse cache TTL offset
	cacheTTLOffset, err := time.ParseDuration(*cacheTTLOffsetStr)
	if err != nil {
		log.Fatalf("Invalid cache-ttl-offset format: %v", err)
	}

	// Determine PID file path
	pidPath := *pidFile
	if pidPath == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			log.Fatalf("Cannot determine home directory: %v", err)
		}
		pidPath = filepath.Join(home, ".claude", "token-tracker.pid")
	}

	return Config{
		Port:                      *port,
		Timeout:                   timeout,
		IdleTimeout:               idleTimeout,
		CacheRebuildAlertDuration: cacheRebuildAlert,
		CacheTTLOffset:            cacheTTLOffset,
		CacheDropThreshold:        *cacheDropThreshold,
		MaxScanBufferSize:         *maxScanBuffer * 1024 * 1024,
		LogLevel:                  *logLevel,
		PIDFile:                   pidPath,
		NeverTimeout:              neverTimeout,
		NeverIdleStop:             neverIdleStop,
		Spend:                     *cost == "gateway",
		Prices:                    *prices,
	}
}

func formatTimeout(config Config) string {
	if config.NeverTimeout {
		return "never"
	}
	return config.Timeout.String()
}

func writePIDFile(path string) error {
	// Ensure directory exists
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create directory: %w", err)
	}

	// Write current PID
	pid := os.Getpid()
	return os.WriteFile(path, []byte(fmt.Sprintf("%d\n", pid)), 0644)
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	daemon.updateLastRequest()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func shutdownHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "shutting down"})

	logger.Printf("Shutdown requested via API")

	// Stop all session trackers and exit gracefully
	go func() {
		daemon.mu.Lock()
		for path, tracker := range daemon.sessions {
			tracker.stop()
			logger.Printf("Stopped tracking: %s", path)
		}
		daemon.mu.Unlock()

		// Give time for response to be sent
		time.Sleep(100 * time.Millisecond)

		// Exit gracefully (defer will clean up PID file)
		os.Exit(0)
	}()
}

func tokensHandler(w http.ResponseWriter, r *http.Request) {
	serveTokens(w, r, false)
}

// serveTokens answers /tokens. Only a request over the private socket may tell
// the daemon which gateway and key a session uses, or make it call the gateway.
func serveTokens(w http.ResponseWriter, r *http.Request, private bool) {
	daemon.updateLastRequest()

	path := r.URL.Query().Get("path")
	if path == "" {
		http.Error(w, "Missing 'path' parameter", http.StatusBadRequest)
		return
	}

	// Get or create session tracker
	tracker, err := daemon.getOrCreateTracker(path)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to track file: %v", err), http.StatusInternalServerError)
		return
	}

	// Update last access time
	tracker.mu.Lock()
	tracker.lastAccess = time.Now()
	tracker.mu.Unlock()

	subRunning, subTotal := tracker.scanSubagents(time.Now())

	// The status line says which gateway the session talks to; it is per request
	// because one daemon serves sessions that use different gateways and keys.
	if private {
		base, key, proxy := r.Header.Get("X-Gateway-Base-Url"), r.Header.Get("X-Gateway-Key"), r.Header.Get("X-Gateway-Proxy")
		if key == "" { // apiKeyHelper: key-tap handed it over for this instance
			if pid, err := strconv.Atoi(r.Header.Get("X-Claude-Pid")); err == nil {
				if m, ok := daemon.keys.get(pid, base); ok {
					key, proxy = m.Key, m.Proxy
				}
			}
		}
		tracker.gw.configure(base, key, proxy)
		// What the session says wins; the daemon's flags cover those that say nothing.
		spend, prices := daemon.config.Spend, daemon.config.Prices
		switch r.Header.Get("X-Cost-Mode") {
		case "gateway":
			spend = true
		case "estimate":
			spend = false
		}
		switch r.Header.Get("X-Price-List") {
		case "on":
			prices = true
		case "off":
			prices = false
		}
		tracker.gw.setOff(!spend)
		tracker.gw.setNoPrices(!prices)
		if usd, err := strconv.ParseFloat(r.Header.Get("X-Claude-Cost"), 64); err == nil {
			tracker.gw.reportClaudeCost(usd)
		}

		tracker.mu.RLock()
		firstTimestamp := tracker.firstTimestamp
		lastMod := tracker.lastModTime
		active := slices.Clone(tracker.active)
		tracker.mu.RUnlock()
		if mod := tracker.subagentsLastMod(); mod.After(lastMod) {
			lastMod = mod // a working subagent spends while the main transcript is still
		}
		// Without a first timestamp nothing was spent yet, and a saved total
		// counted from a guessed start would stay wrong.
		if !firstTimestamp.IsZero() {
			tracker.gw.refreshAsync(sessionIDFromPath(path), firstTimestamp, lastMod, time.Now(), gatewaySpendFor(path, active, &tracker.gw))
		}
	}
	gatewayCost := tracker.gw.snapshot()

	// Pricing is needed for the part of a session the gateway does not have, and,
	// without any gateway figure, for a session with non-Claude models: Claude
	// Code has no price for those.
	haveFigure := gatewayCost.State == gwOK || gatewayCost.State == gwStale
	var missing []usageRecord
	tracker.mu.RLock()
	if haveFigure && gatewayCost.Rows > 0 && gatewayCost.Oldest > 0 {
		missing = repliesBefore(tracker.records, time.Unix(gatewayCost.Oldest, 0))
	}
	needEstimate := tracker.nonAnthropicSeen && !haveFigure
	tracker.mu.RUnlock()
	gatewayCost.Incomplete = len(missing) > 0

	estimate := map[string]any{"state": gwNone, "usd": 0.0}
	if needEstimate || gatewayCost.Incomplete {
		if private {
			tracker.gw.refreshPricesAsync(time.Now(), gatewayPrices)
		}
		prices := tracker.gw.priceList()
		if usd, ok := estimateCost(prices, missing); ok {
			gatewayCost.EstimatedUSD = usd
		}
		if needEstimate {
			tracker.mu.RLock()
			usd, ok := estimateCost(prices, ownReplies(tracker.records))
			tracker.mu.RUnlock()
			if ok {
				estimate = map[string]any{"state": gwOK, "usd": usd}
			}
		}
	}

	tracker.mu.RLock()
	usage := tracker.usage
	cacheTTL := tracker.cacheTTL
	subUsage := tracker.subUsage
	misses := tracker.misses
	lastModel := tracker.lastModel
	nonAnthropicSeen := tracker.nonAnthropicSeen
	modelsSeen := make([]string, 0, len(tracker.modelsSeen))
	for name := range tracker.modelsSeen {
		modelsSeen = append(modelsSeen, name)
	}
	sort.Strings(modelsSeen)
	cacheInvalidatedAt := tracker.cacheInvalidatedAt
	lastCacheCreate := tracker.lastCacheCreateTokens
	lastTier5m := tracker.lastCacheTier5mTokens
	lastTier1h := tracker.lastCacheTier1hTokens
	lastCacheReadTime := tracker.lastCacheReadTime
	cacheEvent := tracker.lastCacheEvent
	invalidationCount := tracker.invalidationCount
	totalTokensInvalidated := tracker.totalTokensInvalidated
	tracker.mu.RUnlock()

	// Check if cache is currently rebuilding
	cacheRebuilding := !cacheInvalidatedAt.IsZero() &&
		time.Since(cacheInvalidatedAt) < daemon.config.CacheRebuildAlertDuration

	// Return timestamp of last cache read for client-side countdown calculation
	// TTL is refreshed when cache is read (when user sends message and Claude responds)
	var cacheLastReadTimestamp int64 = 0
	if !lastCacheReadTime.IsZero() {
		cacheLastReadTimestamp = lastCacheReadTime.Unix()
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"input_tokens":              usage.InputTokens,
		"output_tokens":             usage.OutputTokens,
		"cache_read_tokens":         usage.CacheReadTokens,
		"cache_create_tokens":       usage.CacheCreateTokens,
		"cache_tier_5m_tokens":      usage.CacheTier5mTokens,
		"cache_tier_1h_tokens":      usage.CacheTier1hTokens,
		"web_search_count":          usage.WebSearchCount,
		"web_fetch_count":           usage.WebFetchCount,
		"last_cache_create_tokens":  lastCacheCreate,
		"last_cache_tier_5m_tokens": lastTier5m,
		"last_cache_tier_1h_tokens": lastTier1h,
		"cache_event":               cacheEvent,
		"cache_rebuilding":          cacheRebuilding,
		"cache_last_read_timestamp": cacheLastReadTimestamp,
		"cache_ttl_offset_seconds":  int(daemon.config.CacheTTLOffset.Seconds()),
		"invalidation_count":        invalidationCount,
		"total_tokens_invalidated":  totalTokensInvalidated,
		"model":                     lastModel.Real,
		"model_anthropic":           lastModel.Anthropic,
		"model_via_router":          lastModel.ViaRouter,
		"non_anthropic_seen":        nonAnthropicSeen,
		"models_seen":               modelsSeen,
		"gateway_cost":              gatewayCost,
		"estimate":                  estimate,
		"cache_ttl_seconds":         cacheTTL,
		"subagents_running":         subRunning,
		"subagents_total":           subTotal,
		"miss_rewritten_tokens":     misses.rewritten,
		"last_miss_tokens":          misses.lastRewritten,
		"last_miss_cause":           misses.lastCause,
		"last_miss_timestamp":       unixOrZero(misses.lastAt),
		"subagents_input_tokens":    subUsage.InputTokens,
		"subagents_output_tokens":   subUsage.OutputTokens,
		"subagents_cache_read":      subUsage.CacheReadTokens,
		"subagents_cache_create":    subUsage.CacheCreateTokens,
	})
}

// gatewaySpendFor looks up the session whose transcript is at path.
func gatewaySpendFor(path string, active spans, gw *gatewayState) spendFetcher {
	return func(base, key, proxy, sessionID string, from, to time.Time) (float64, int, error) {
		client := newGatewayClient(proxy)
		defer client.CloseIdleConnections()
		store := spendStore{dir: spendDir(daemon.config.PIDFile), transcript: path,
			found: func(oldest time.Time) { gw.setOldest(base, oldest) }}
		return fetchGatewaySpend(client, store, base, key, sessionID, from, to, active)
	}
}

func gatewayPrices(base, key, proxy string) (modelPrices, error) {
	client := newGatewayClient(proxy)
	defer client.CloseIdleConnections()
	return fetchModelPrices(client, base, key)
}

func statusHandler(w http.ResponseWriter, r *http.Request) {
	daemon.updateLastRequest()

	daemon.mu.RLock()
	sessionCount := len(daemon.sessions)
	sessions := make([]map[string]interface{}, 0, sessionCount)

	for path, tracker := range daemon.sessions {
		tracker.mu.RLock()
		sessions = append(sessions, map[string]interface{}{
			"path":        path,
			"last_access": tracker.lastAccess.Format(time.RFC3339),
			"tokens":      tracker.usage,
		})
		tracker.mu.RUnlock()
	}
	daemon.mu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"active_sessions": sessionCount,
		"timeout":         formatTimeout(daemon.config),
		"sessions":        sessions,
	})
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	daemon.updateLastRequest()

	daemon.mu.RLock()
	sessionCount := len(daemon.sessions)
	sessions := make([]map[string]interface{}, 0, sessionCount)

	for path, tracker := range daemon.sessions {
		tracker.mu.RLock()

		avgParseTime := time.Duration(0)
		if tracker.parseCount > 0 {
			avgParseTime = tracker.totalParseTime / time.Duration(tracker.parseCount)
		}

		sessions = append(sessions, map[string]interface{}{
			"path":              path,
			"file_size":         tracker.lastSize,
			"last_modified":     tracker.lastModTime.Format(time.RFC3339),
			"last_access":       tracker.lastAccess.Format(time.RFC3339),
			"tracking_since":    tracker.startTime.Format(time.RFC3339),
			"tracking_duration": time.Since(tracker.startTime).Round(time.Second).String(),
			"parse_count":       tracker.parseCount,
			"total_parse_time":  tracker.totalParseTime.Round(time.Millisecond).String(),
			"avg_parse_time":    avgParseTime.Round(time.Millisecond).String(),
			"tokens":            tracker.usage,
		})
		tracker.mu.RUnlock()
	}
	daemon.mu.RUnlock()

	daemon.requestMu.RLock()
	lastReq := daemon.lastRequest
	daemon.requestMu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"active_sessions": sessionCount,
		"session_timeout": formatTimeout(daemon.config),
		"idle_timeout":    formatIdleTimeout(daemon.config),
		"last_request":    lastReq.Format(time.RFC3339),
		"idle_for":        time.Since(lastReq).Round(time.Second).String(),
		"sessions":        sessions,
	})
}

func formatTokens(n int64) string {
	if n >= 1000000 {
		return fmt.Sprintf("%.1fm", float64(n)/1000000)
	}
	if n >= 1000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%d", n)
}

func formatIdleTimeout(config Config) string {
	if config.NeverIdleStop {
		return "never"
	}
	return config.IdleTimeout.String()
}

func (d *Daemon) getOrCreateTracker(path string) (*SessionTracker, error) {
	// Check if tracker already exists
	d.mu.RLock()
	tracker, exists := d.sessions[path]
	d.mu.RUnlock()

	if exists {
		return tracker, nil
	}

	// Create new tracker
	d.mu.Lock()
	defer d.mu.Unlock()

	// Double-check (another goroutine might have created it)
	if tracker, exists = d.sessions[path]; exists {
		return tracker, nil
	}

	tracker, err := newSessionTracker(path)
	if err != nil {
		return nil, err
	}

	d.sessions[path] = tracker
	logger.Printf("Started tracking: %s", path)

	return tracker, nil
}

func newSessionTracker(path string) (*SessionTracker, error) {
	// Create file watcher
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("failed to create watcher: %w", err)
	}

	now := time.Now()
	tracker := &SessionTracker{
		path:           path,
		lastAccess:     now,
		startTime:      now,
		watcher:        watcher,
		stopChan:       make(chan struct{}),
		seenMessageIDs: make(map[string]bool),
		modelsSeen:     make(map[string]bool),
		subFiles:       make(map[string]subagentFile),
	}

	// Initial parse
	if err := tracker.parseFile(); err != nil {
		watcher.Close()
		return nil, fmt.Errorf("failed to parse file: %w", err)
	}

	// Start watching
	if err := watcher.Add(path); err != nil {
		watcher.Close()
		return nil, fmt.Errorf("failed to watch file: %w", err)
	}

	go tracker.watchLoop()

	return tracker, nil
}

func (t *SessionTracker) parseFile() error {
	startTime := time.Now()
	defer func() {
		t.mu.Lock()
		t.parseCount++
		t.totalParseTime += time.Since(startTime)
		t.mu.Unlock()
	}()

	info, err := os.Stat(t.path)
	if err != nil {
		return err
	}

	// Skip if file hasn't changed
	if t.lastSize == info.Size() && t.lastModTime.Equal(info.ModTime()) {
		return nil
	}

	offset, err := readCompleteLines(t.path, t.readOffset, daemon.config.MaxScanBufferSize, func(line string) {
		t.applyLine(line, false)
	})
	if err != nil {
		return err
	}
	t.readOffset = offset

	// Update tracking info (handlers read these under the lock)
	t.mu.Lock()
	t.lastSize = info.Size()
	t.lastModTime = info.ModTime()
	t.mu.Unlock()

	return nil
}

// applyLine adds one transcript line to the session. Subagent lines count towards
// the totals only: the cache events and countdown describe the main conversation.
func (t *SessionTracker) applyLine(line string, sub bool) {
	// A time ahead of this clock is not the session working (a tool result can
	// carry any date), and must not move a saved checkpoint past rows to come.
	if at, ok := lineTime(line); ok && at.Before(time.Now().Add(5*time.Minute)) {
		t.mu.Lock()
		t.active = t.active.add(at)
		t.mu.Unlock()
	}

	if !strings.Contains(line, `"usage"`) {
		return
	}

	var data map[string]interface{}
	if err := json.Unmarshal([]byte(line), &data); err != nil {
		return
	}

	// Extract timestamp from JSONL line (ISO 8601)
	var lineTimestamp time.Time
	if ts, ok := data["timestamp"].(string); ok {
		if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			lineTimestamp = parsed
		} else if parsed, err := time.Parse(time.RFC3339, ts); err == nil {
			lineTimestamp = parsed
		}
	}
	hasTimestamp := !lineTimestamp.IsZero()
	if !hasTimestamp {
		lineTimestamp = time.Now() // fallback if no timestamp in line
	}

	// Extract usage data
	var usage map[string]interface{}
	var msgID, model string
	if msg, ok := data["message"].(map[string]interface{}); ok {
		usage, _ = msg["usage"].(map[string]interface{})
		if id, ok := msg["id"].(string); ok {
			msgID = id
		}
		model, _ = msg["model"].(string)
	}
	if usage == nil {
		usage, _ = data["usage"].(map[string]interface{})
	}
	if usage == nil {
		return
	}

	// Dedupe by API message id: the transcript logs the same message
	// (msg_ id) 2-3x; without this, token totals inflate ~2-3x.
	if msgID != "" {
		t.mu.Lock()
		if t.seenMessageIDs[msgID] {
			t.mu.Unlock()
			return
		}
		t.seenMessageIDs[msgID] = true
		t.mu.Unlock()
	}

	// Extract token values
	var cacheRead, cacheCreate int64
	if val, ok := usage["cache_read_input_tokens"].(float64); ok {
		cacheRead = int64(val)
	}
	if val, ok := usage["cache_creation_input_tokens"].(float64); ok {
		cacheCreate = int64(val)
	}

	// Extract cache tier breakdown
	var tier5m, tier1h int64
	if cacheCreation, ok := usage["cache_creation"].(map[string]interface{}); ok {
		if val, ok := cacheCreation["ephemeral_5m_input_tokens"].(float64); ok {
			tier5m = int64(val)
		}
		if val, ok := cacheCreation["ephemeral_1h_input_tokens"].(float64); ok {
			tier1h = int64(val)
		}
	}

	// Extract web search/fetch counts
	var webSearch, webFetch int64
	if serverToolUse, ok := usage["server_tool_use"].(map[string]interface{}); ok {
		if val, ok := serverToolUse["web_search_requests"].(float64); ok {
			webSearch = int64(val)
		}
		if val, ok := serverToolUse["web_fetch_requests"].(float64); ok {
			webFetch = int64(val)
		}
	}

	// Update totals first
	t.mu.Lock()
	if model != "" && model != "<synthetic>" {
		info := classifyModel(model)
		if !sub {
			t.lastModel = info
		}
		t.modelsSeen[info.Real] = true
		count := func(key string) int64 {
			v, _ := usage[key].(float64)
			return int64(v)
		}
		if r := (usageRecord{model: strings.TrimSuffix(info.Real, contextSuffix), at: lineTimestamp,
			input: count("input_tokens"), output: count("output_tokens"), read: cacheRead,
			write5m: max(0, cacheCreate-tier1h), write1h: tier1h,
			copied: copiedLine(data, sessionIDFromPath(t.path))}); r.input+r.output+r.read+r.write5m+r.write1h > 0 {
			t.records = append(t.records, r)
		}
		if !info.Anthropic {
			t.nonAnthropicSeen = true
		}
	}
	if hasTimestamp && (t.firstTimestamp.IsZero() || lineTimestamp.Before(t.firstTimestamp)) {
		t.firstTimestamp = lineTimestamp
	}
	if val, ok := usage["input_tokens"].(float64); ok {
		t.usage.InputTokens += int64(val)
	}
	if val, ok := usage["output_tokens"].(float64); ok {
		t.usage.OutputTokens += int64(val)
	}

	// Update token counts
	t.usage.CacheReadTokens += cacheRead
	t.usage.CacheCreateTokens += cacheCreate
	t.usage.CacheTier5mTokens += tier5m
	t.usage.CacheTier1hTokens += tier1h
	t.usage.WebSearchCount += webSearch
	t.usage.WebFetchCount += webFetch

	if sub {
		if val, ok := usage["input_tokens"].(float64); ok {
			t.subUsage.InputTokens += int64(val)
		}
		if val, ok := usage["output_tokens"].(float64); ok {
			t.subUsage.OutputTokens += int64(val)
		}
		t.subUsage.CacheReadTokens += cacheRead
		t.subUsage.CacheCreateTokens += cacheCreate
		t.mu.Unlock()
		return
	}

	// A line with no prompt tokens (an error notice, say) reached no model: it
	// says nothing about the cache and must not look like a lost one.
	var input int64
	if val, ok := usage["input_tokens"].(float64); ok {
		input = int64(val)
	}
	prompt := input + cacheRead + cacheCreate
	if prompt == 0 || model == "<synthetic>" {
		t.mu.Unlock()
		return
	}
	served := ""
	if model != "" {
		served = classifyModel(model).Real
	}

	// Track the last individual cache create value (not cumulative)
	t.lastCacheCreateTokens = cacheCreate
	t.lastCacheTier5mTokens = tier5m
	t.lastCacheTier1hTokens = tier1h

	// Detect cache events (same logic as analyze_transcript.py)
	// Priority: INVALIDATION > START > READ > GREW
	if t.prevCacheReadTokens > 0 && cacheRead < t.prevCacheReadTokens {
		drop := t.prevCacheReadTokens - cacheRead
		if drop >= daemon.config.CacheDropThreshold {
			t.cacheInvalidatedAt = lineTimestamp
			t.lastCacheEvent = fmt.Sprintf("🔄 INVALIDATION (↓%s)", formatTokens(drop))
			t.invalidationCount++
			t.totalTokensInvalidated += drop
			t.misses.recordMiss(t.prevRequest, served, lineTimestamp, cacheRead, input+cacheCreate, t.cacheTTL)
			logger.Printf("Cache invalidation detected for %s: %d tokens dropped (was %d, now %d)",
				t.path, drop, t.prevCacheReadTokens, cacheRead)
		}
	} else if cacheCreate > 0 && t.prevCacheCreateTokens == 0 {
		t.lastCacheEvent = "🆕 CACHE START"
	} else if cacheRead > 0 && t.prevCacheReadTokens == 0 {
		t.lastCacheEvent = "⚡ CACHE READ"
	} else if cacheRead > t.prevCacheReadTokens && t.prevCacheReadTokens > 0 {
		increase := cacheRead - t.prevCacheReadTokens
		if increase >= 1000 {
			t.lastCacheEvent = fmt.Sprintf("📈 GREW (+%s)", formatTokens(increase))
		}
	}

	// Update previous values for next comparison
	t.prevRequest = cacheRequest{model: served, at: lineTimestamp, prompt: prompt}
	t.prevCacheReadTokens = cacheRead
	t.prevCacheCreateTokens = cacheCreate

	// The countdown restarts whenever an entry is written or read; the lifetime
	// comes from the latest write, because reads carry no tier.
	if cacheRead > 0 || cacheCreate > 0 {
		t.lastCacheReadTime = lineTimestamp
	}
	if tier1h > 0 {
		t.cacheTTL = 3600
	} else if tier5m > 0 {
		t.cacheTTL = 300
	}

	// Update last cache read value
	if cacheRead > 0 {
		t.lastCacheReadTokens = cacheRead
	}

	t.mu.Unlock()
}

func (t *SessionTracker) watchLoop() {
	for {
		select {
		case event, ok := <-t.watcher.Events:
			if !ok {
				return
			}
			if event.Op&fsnotify.Write == fsnotify.Write {
				if err := t.parseFile(); err != nil {
					logger.Printf("Error parsing %s: %v", t.path, err)
				}
			}
		case err, ok := <-t.watcher.Errors:
			if !ok {
				return
			}
			logger.Printf("Watcher error for %s: %v", t.path, err)
		case <-t.stopChan:
			return
		}
	}
}

func (t *SessionTracker) stop() {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.stopped {
		return
	}

	t.stopped = true
	close(t.stopChan)
	t.watcher.Close()
}

func (d *Daemon) cleanupLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			d.cleanupInactive()
		case <-d.cleanupCh:
			return
		}
	}
}

func (d *Daemon) cleanupInactive() {
	now := time.Now()

	d.mu.Lock()
	defer d.mu.Unlock()

	for path, tracker := range d.sessions {
		tracker.mu.RLock()
		lastAccess := tracker.lastAccess
		tracker.mu.RUnlock()

		if now.Sub(lastAccess) > d.config.Timeout {
			tracker.stop()
			delete(d.sessions, path)
			logger.Printf("Stopped tracking (inactive): %s", path)
		}
	}
}

func (d *Daemon) updateLastRequest() {
	d.requestMu.Lock()
	d.lastRequest = time.Now()
	d.requestMu.Unlock()
}

func (d *Daemon) idleShutdownLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			d.requestMu.RLock()
			lastReq := d.lastRequest
			d.requestMu.RUnlock()

			// Keys cannot be asked for again, so stay while an instance that handed one over runs.
			if time.Since(lastReq) > d.config.IdleTimeout && d.keys.prune(processAlive) == 0 {
				logger.Printf("No requests for %v, shutting down gracefully", d.config.IdleTimeout)

				// Stop all trackers
				d.mu.Lock()
				for path, tracker := range d.sessions {
					tracker.stop()
					logger.Printf("Stopped tracking: %s", path)
				}
				d.mu.Unlock()

				// Exit (defer will clean up PID file)
				os.Exit(0)
			}
		case <-d.cleanupCh:
			return
		}
	}
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}
