#!/usr/bin/env node
import { readFileSync } from 'fs';
import { execSync, spawn } from 'child_process';
import { existsSync } from 'fs';
import { homedir } from 'os';
import { basename, join } from 'path';
import http from 'http';

// Read JSON from stdin
const input = JSON.parse(readFileSync(0, 'utf-8'));

const {
  model: { display_name: model = 'unknown' } = {},
  output_style: { name: style = 'default' } = {},
  workspace: { current_dir: cwd = '~', project_dir: project = '' } = {},
  transcript_path: transcriptPath = '',
  context_window: {
    used_percentage: usedPct = 0,
    context_window_size: ctxSize = 200000
  } = {},
  cost: {
    total_cost_usd: cost = 0,
    total_duration_ms: durationMs = 0,
    total_api_duration_ms: apiDurationMs = 0,
    total_lines_added: linesAdded = 0,
    total_lines_removed: linesRemoved = 0
  } = {},
  session_id: sessionId = '',
  agent: { name: agentName = '' } = {},
  exceeds_200k_tokens: exceeds200k = false
} = input;

// Configuration
const DAEMON_PORT = 7777;
const DAEMON_PATH = join(homedir(), '.claude', 'token-tracker');
const SOCKET_PATH = join(homedir(), '.claude', 'token-tracker.sock'); // private: gateway keys go only here
const DAEMON_TIMEOUT = '5m';
const DAEMON_LOG_LEVEL = 'silent';
const HEALTH_TIMEOUT = 200;
const TOKENS_TIMEOUT = 1000;
const STARTUP_WAIT = 250;
const STARTUP_POLL = 25;
const MAX_RETRIES = 3;
const RETRY_DELAY = 100;

// Path Truncation Configuration
const PATH_MAX_LENGTH = 40;
const PATH_SHORTEN_STRATEGY = true;
const BRANCH_MAX_LENGTH = 32;    // longer branch names keep their start and end

// Settings for every session: { "cost": "gateway", "prices": true }
const CONFIG_PATH = join(homedir(), '.claude', 'token-tracker.json');

// Cache TTL Countdown Configuration
const CACHE_TTL_COUNTDOWN = true;  // set to false to hide the countdown

// Progress Bar Configuration
const BAR_WIDTH = 20;

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

// Query the daemon in-process. Spawning sh+curl per request costs 50-300ms when
// many sessions refresh at once, which blew the health timeout and made a
// running daemon look dead.
async function daemonGet(path, timeoutMs) {
  try {
    const res = await fetch(`http://127.0.0.1:${DAEMON_PORT}${path}`, { signal: AbortSignal.timeout(timeoutMs) });
    return res.ok ? { state: 'ok', data: await res.json() } : { state: 'error' };
  } catch (err) {
    // Only a refused connection means nothing is listening; a timeout means busy
    return { state: err?.cause?.code === 'ECONNREFUSED' ? 'down' : 'error' };
  }
}

// Returns 'ok', 'down' (nothing listening) or 'error' (listening, but slow or bad reply)
async function checkDaemonHealth() {
  const { state, data } = await daemonGet('/health', HEALTH_TIMEOUT);
  return state === 'ok' && data?.status !== 'ok' ? 'error' : state;
}

// Helper function to start daemon
function startDaemon() {
  if (!existsSync(DAEMON_PATH)) {
    return false;
  }

  try {
    spawn(DAEMON_PATH, [
      '--port', DAEMON_PORT.toString(),
      '--timeout', DAEMON_TIMEOUT,
      '--log-level', DAEMON_LOG_LEVEL
    ], {
      detached: true,
      stdio: 'ignore',
      // The daemon serves every session, so this one's tokens stay out of it
      env: Object.fromEntries(['HOME', 'PATH', 'SSL_CERT_FILE', 'SSL_CERT_DIR']
        .filter((name) => process.env[name])
        .map((name) => [name, process.env[name]]))
    }).unref();
    return true;
  } catch {
    return false;
  }
}

// The proxy this instance would use for the gateway, honouring NO_PROXY
function proxyFor(url) {
  const env = process.env;
  const host = url.hostname.toLowerCase();
  const bypass = (env.NO_PROXY || env.no_proxy || '').split(',')
    .map((entry) => entry.trim().toLowerCase().replace(/:\d+$/, '').replace(/^\*?\./, ''))
    .filter(Boolean)
    .some((entry) => entry === '*' || host === entry || host.endsWith(`.${entry}`));
  if (bypass) return '';
  return url.protocol === 'https:'
    ? env.HTTPS_PROXY || env.https_proxy || ''
    : env.HTTP_PROXY || env.http_proxy || '';
}

// Which gateway and key this instance uses, for the daemon to ask it for the
// session's spend. With apiKeyHelper the key is not in the environment: the
// daemon then has it from key-tap, filed under this Claude Code process.
// Nothing for a direct Anthropic connection.
// The same settings as arguments of the statusLine command: --cost gateway --prices
function commandSettings(argv) {
  const out = {};
  for (let i = 0; i < argv.length; i++) {
    const [name, inline] = argv[i].split(/=(.*)/s);
    if (name === '--cost') out.cost = inline ?? argv[++i] ?? '';
    else if (name === '--prices') {
      out.prices = inline ?? (/^(true|false|on|off|1|0)$/i.test(argv[i + 1] ?? '') ? argv[++i] : 'true');
    }
  }
  return out;
}

// What this session, or else the command's arguments, or else the file, says the
// tracker may ask the gateway for.
// Undefined when none of them says anything: the daemon then decides, and it reads
// nothing unless it was started with flags. A file that is not valid JSON, or a
// word that is not understood, counts as "no".
function gatewaySettings() {
  let file = {};
  if (existsSync(CONFIG_PATH)) {
    try {
      file = JSON.parse(readFileSync(CONFIG_PATH, 'utf-8')) ?? {};
    } catch {
      file = { cost: 'estimate', prices: false };
    }
  }
  const choose = (yes, ...values) => {
    const value = values.find((v) => v !== undefined && v !== null && String(v).trim() !== '');
    return value === undefined ? undefined : yes.includes(String(value).trim().toLowerCase());
  };
  const args = commandSettings(process.argv.slice(2));
  return {
    spend: choose(['gateway'], process.env.TOKEN_TRACKER_COST, args.cost, file.cost),
    prices: choose(['true', '1', 'on'], process.env.TOKEN_TRACKER_PRICES, args.prices, file.prices)
  };
}

function gatewayHeaders() {
  const base = process.env.ANTHROPIC_BASE_URL || '';
  const key = process.env.ANTHROPIC_AUTH_TOKEN || process.env.ANTHROPIC_API_KEY || '';
  try {
    const url = new URL(base);
    if (url.hostname === 'api.anthropic.com') return {};
    const proxy = proxyFor(url);
    const may = gatewaySettings();
    return {
      'X-Gateway-Base-Url': base,
      'X-Claude-Cost': String(cost),
      ...(may.spend !== undefined && { 'X-Cost-Mode': may.spend ? 'gateway' : 'estimate' }),
      ...(may.prices !== undefined && { 'X-Price-List': may.prices ? 'on' : 'off' }),
      ...(key && { 'X-Gateway-Key': key }),
      ...(process.env.CLAUDE_PID && { 'X-Claude-Pid': process.env.CLAUDE_PID }),
      ...(proxy && { 'X-Gateway-Proxy': proxy })
    };
  } catch {
    return {};
  }
}

function socketGet(path, headers, timeoutMs) {
  return new Promise((resolve) => {
    try {
      const req = http.request({ socketPath: SOCKET_PATH, path, headers, timeout: timeoutMs }, (res) => {
        let body = '';
        res.setEncoding('utf-8');
        res.on('data', (chunk) => { body += chunk; });
        res.on('error', () => resolve(null));
        res.on('end', () => {
          try { resolve(res.statusCode === 200 ? JSON.parse(body) : null); } catch { resolve(null); }
        });
      });
      req.on('timeout', () => { req.destroy(); resolve(null); });
      req.on('error', () => resolve(null));
      req.end();
    } catch {
      resolve(null);
    }
  });
}

// Helper function to fetch tokens from daemon
async function fetchTokensFromDaemon(path) {
  const query = `/tokens?path=${encodeURIComponent(path)}`;
  const viaSocket = await socketGet(query, gatewayHeaders(), TOKENS_TIMEOUT);
  if (viaSocket) return viaSocket;
  // No private socket (an older daemon): the local port never gets a key
  const { state, data } = await daemonGet(query, TOKENS_TIMEOUT);
  return state === 'ok' ? data : null;
}

// Get token usage with daemon integration
let totalInput = 0, totalOutput = 0, totalCacheRead = 0, totalCacheCreate = 0, lastCacheCreate = 0;
let cacheTier5m = 0, cacheTier1h = 0, lastTier5m = 0, lastTier1h = 0;
let webSearchCount = 0, webFetchCount = 0;
let invalidationCount = 0;
let tokenStatus = 'ok'; // 'ok', 'starting', 'unavailable'
let cacheEvent = '';
let gatewayUsd = null;        // what the gateway recorded for this session, when it can say
let gatewayEstimate = null;   // last recorded figure plus what Claude Code added since
let pricedEstimate = null;    // the transcript priced at the gateway's rates
let gatewayCounting = false;  // a first count or a catch-up is still running
let nonAnthropicSeen = false; // Claude Code has no price for other providers' models
let cacheLastReadTimestamp = 0;
let cacheTTLOffset = 20;
let cacheTTL = 300;          // seconds; the daemon reports 3600 once the session writes 1h entries
let cacheTTLApplies = true;  // Anthropic lifetimes say nothing about other providers' caches
let subagentsRunning = 0, subagentsTotal = 0;
let subagentsInput = 0, subagentsOutput = 0, subagentsCacheRead = 0;
let cacheTier = 0;           // lifetime of the latest cache write, 0 when the provider reports none
let missRewritten = 0, lastMissTokens = 0, lastMissCause = '', lastMissAt = 0;
const MISS_ALERT_SECONDS = 300;  // how long the latest miss and its cause stay on show

if (transcriptPath) {
  let tokens = null;
  let health = await checkDaemonHealth();

  // Start the daemon only when nothing is listening; a second one would just fail to bind
  if (health === 'down') {
    if (startDaemon()) {
      tokenStatus = 'starting';
      const startTime = Date.now();
      while (Date.now() - startTime < STARTUP_WAIT) {
        await sleep(STARTUP_POLL);
        if ((await checkDaemonHealth()) === 'ok') {
          health = 'ok';
          tokenStatus = 'ok';
          break;
        }
      }
    }
  }

  // A slow health check still gets a chance to answer /tokens
  if (health !== 'down') {
    for (let i = 0; i < MAX_RETRIES && !tokens; i++) {
      tokens = await fetchTokensFromDaemon(transcriptPath);
      if (!tokens && i < MAX_RETRIES - 1) {
        await sleep(RETRY_DELAY);
      }
    }
  }

  if (!tokens && tokenStatus !== 'starting') {
    tokenStatus = 'unavailable';
  }

  if (tokens) {
    totalInput = tokens.input_tokens || 0;
    totalOutput = tokens.output_tokens || 0;
    totalCacheRead = tokens.cache_read_tokens || 0;
    totalCacheCreate = tokens.cache_create_tokens || 0;
    lastCacheCreate = tokens.last_cache_create_tokens || 0;
    cacheTier5m = tokens.cache_tier_5m_tokens || 0;
    cacheTier1h = tokens.cache_tier_1h_tokens || 0;
    lastTier5m = tokens.last_cache_tier_5m_tokens || 0;
    lastTier1h = tokens.last_cache_tier_1h_tokens || 0;
    webSearchCount = tokens.web_search_count || 0;
    webFetchCount = tokens.web_fetch_count || 0;
    cacheEvent = tokens.cache_event || '';
    const gatewayCost = tokens.gateway_cost;
    gatewayCounting = gatewayCost?.counting || false;
    if (gatewayCost?.rows > 0) {
      // estimated_usd covers replies older than anything the gateway still has
      const total = gatewayCost.usd + (gatewayCost.estimated_usd || 0);
      if (gatewayCost.state === 'ok') {
        if (gatewayCost.incomplete) gatewayEstimate = total;
        else gatewayUsd = total;
      }
      // Lookups have failed for a while: estimate rather than show an old figure as current
      if (gatewayCost.state === 'stale') {
        gatewayEstimate = total + Math.max(0, cost - (gatewayCost.claude_cost_at ?? cost));
      }
    }
    nonAnthropicSeen = tokens.non_anthropic_seen || false;
    if (tokens.estimate?.state === 'ok') pricedEstimate = tokens.estimate.usd;
    invalidationCount = tokens.invalidation_count || 0;
    cacheLastReadTimestamp = tokens.cache_last_read_timestamp || 0;
    cacheTTLOffset = tokens.cache_ttl_offset_seconds || 20;
    cacheTTL = tokens.cache_ttl_seconds || 300;
    cacheTTLApplies = !tokens.model || tokens.model_anthropic !== false;
    subagentsRunning = tokens.subagents_running || 0;
    subagentsTotal = tokens.subagents_total || 0;
    subagentsInput = (tokens.subagents_input_tokens || 0) + (tokens.subagents_cache_create || 0);
    subagentsOutput = tokens.subagents_output_tokens || 0;
    subagentsCacheRead = tokens.subagents_cache_read || 0;
    cacheTier = tokens.cache_ttl_seconds || 0;
    missRewritten = tokens.miss_rewritten_tokens || 0;
    lastMissTokens = tokens.last_miss_tokens || 0;
    lastMissCause = tokens.last_miss_cause || '';
    lastMissAt = tokens.last_miss_timestamp || 0;
  } else if (tokenStatus === 'starting') {
    // Keep starting status
  } else {
    tokenStatus = 'unavailable';
  }
}

// ── Format helpers ──────────────────────────────────────────────────────────
const fmt = (n) => n >= 1e6 ? `${(n/1e6).toFixed(1)}m` : n >= 1e3 ? `${(n/1e3).toFixed(1)}k` : String(n);
const esc = (code) => `\x1b[${code}m`;
const dim = esc('2');
const reset = esc('0');
const sep = ` ${dim}│${reset} `;

// Intelligent path truncation (Powerlevel10k style)
function truncatePath(path, maxLength) {
  if (!PATH_SHORTEN_STRATEGY || path.length <= maxLength) return path;

  const segments = path.split('/').filter(s => s !== '');
  if (segments.length <= 2) return path;

  let importantIndex = 1;
  let maxLen = 0;

  for (let i = 1; i < Math.min(segments.length - 1, 4); i++) {
    if (segments[i].length > maxLen) {
      maxLen = segments[i].length;
      importantIndex = i;
    }
  }

  const truncated = segments.map((seg, i) => {
    if (i === 0) return seg;
    if (i === importantIndex) return seg;
    if (i === segments.length - 1) return seg;
    return seg[0] || seg;
  });

  let result = truncated.join('/');

  if (result.length > maxLength && importantIndex < segments.length) {
    const important = segments[importantIndex];
    if (important.length > 10) {
      const maxImportantLen = Math.max(8, maxLength - (result.length - important.length) - 1);
      truncated[importantIndex] = important.substring(0, maxImportantLen) + '…';
      result = truncated.join('/');
    }
  }

  return result;
}

// Calculate relative path
let relPath = cwd.replace(project, '');
if (relPath === cwd) relPath = cwd.replace(process.env.HOME, '~');
if (relPath === cwd) relPath = '.';
relPath = truncatePath(relPath, PATH_MAX_LENGTH);

// Get git info
let gitBranch = '', gitStatus = '';
try {
  gitBranch = execSync('git branch --show-current 2>/dev/null', { cwd, encoding: 'utf-8' }).trim();
  const status = execSync('git status --porcelain 2>/dev/null', { cwd, encoding: 'utf-8' });

  const staged = (status.match(/^[MADRC]/gm) || []).length;
  const modified = (status.match(/^ [MD]/gm) || []).length;
  const untracked = (status.match(/^\?\?/gm) || []).length;

  if (staged) gitStatus += `✚${staged}`;
  if (modified) gitStatus += `✘${modified}`;
  if (untracked) gitStatus += `?${untracked}`;
  if (gitStatus) gitStatus = ' ' + gitStatus;
} catch {}

// Format durations
function formatDuration(ms) {
  const sec = Math.floor(ms / 1000);
  const m = Math.floor(sec / 60);
  const s = sec % 60;
  if (m >= 60) return `${Math.floor(m / 60)}h${(m % 60).toString().padStart(2, '0')}m`;
  return `${m}m${s.toString().padStart(2, '0')}s`;
}

const durationStr = formatDuration(durationMs);
const apiDurationStr = formatDuration(apiDurationMs);

// Format context window size (compact: 200k, 1m — no decimals for round numbers)
const ctxLabel = ctxSize >= 1e6
  ? (ctxSize % 1e6 === 0 ? `${ctxSize/1e6}m` : `${(ctxSize/1e6).toFixed(1)}m`)
  : `${Math.round(ctxSize/1e3)}k`;

// Cache net efficiency (accounts for cache write overhead)
const cacheNetEff = totalCacheRead > 0
  ? (((totalCacheRead - totalCacheCreate) / (totalInput + totalCacheRead)) * 100).toFixed(1)
  : '0.0';

// ── Progress bar ────────────────────────────────────────────────────────────
function progressBar(pct) {
  const filled = Math.round((pct / 100) * BAR_WIDTH);
  const empty = BAR_WIDTH - filled;

  // Color based on 20% bands
  let colorCode;
  if (pct < 20)       colorCode = '38;5;51';   // cyan
  else if (pct < 40)  colorCode = '38;5;82';   // green
  else if (pct < 60)  colorCode = '38;5;226';  // yellow
  else if (pct < 80)  colorCode = '38;5;208';  // orange
  else                colorCode = '38;5;196';  // red

  const bar = esc(colorCode)
    + '▓'.repeat(filled) + '░'.repeat(empty)
    + ` ${String(Math.round(pct)).padStart(3)}%`
    + reset;
  return bar;
}

// ── Dim placeholder helper ──────────────────────────────────────────────────
const na = (label) => `${dim}${label}${reset}`;

// Token indicator — only show source marker when we actually fetched data
const indicator = !transcriptPath ? '' : tokenStatus === 'ok' ? 'ᵈ' : '';

// ── Build Line 1 ───────────────────────────────────────────────────────────
// model │ ctx size │ subagents │ agent (--agent only) │ cost │ session_id │ folder │ git
const line1Parts = [];

// Model name — padded to 14 chars so model(14) + sep(3) + ctx(8) = 25 = progress bar width
line1Parts.push(`${dim}${model.padEnd(14)}${reset}`);

// Context window size
line1Parts.push(`${esc('38;5;245')}${`${ctxLabel} ctx`.padEnd(8)}${reset}`);

// Subagents: running/total, then their share of the token figures below. It sits
// here so that it starts in the same column as those figures on line 2.
if (subagentsTotal > 0) {
  const share = `⚡${fmt(subagentsCacheRead)} ${fmt(subagentsInput)}↓ ${fmt(subagentsOutput)}↑${indicator}`;
  const head = `🤖 ${subagentsRunning}/${subagentsTotal}:`;
  line1Parts.push(subagentsRunning > 0
    ? `${esc('38;5;141')}${head} ${share}${reset}`
    : na(`${head} ${share}`));
}

// Agent name, only in --agent sessions; subagents have their own block on line 2
if (agentName) line1Parts.push(`${esc('38;5;141')}🤖 ${agentName}${reset}`);

// Cost: the gateway's own record when it can say. If it stopped answering, that
// record plus Claude Code's growth since. With non-Claude models and no record,
// the transcript priced at the gateway's rates. Otherwise Claude Code's figure,
// marked "~…ᵉ" once a non-Claude model was used, since it can be several times off.
const counting = gatewayCounting ? ' ⏳' : '';
line1Parts.push((gatewayUsd !== null
  ? `${esc('38;5;226')}$${gatewayUsd.toFixed(4)}ᵍʷ${reset}`
  : gatewayEstimate !== null || (nonAnthropicSeen && pricedEstimate !== null)
    ? `${esc('38;5;226')}~$${(gatewayEstimate ?? pricedEstimate).toFixed(4)}ᵉ${reset}`
    : `${esc('38;5;226')}${nonAnthropicSeen ? `~$${cost.toFixed(4)}ᵉ` : `$${cost.toFixed(4)}`}${reset}`) + counting);

// Session ID — always present, full length
line1Parts.push(sessionId
  ? `${dim}${sessionId}${reset}`
  : na('no session'));

// Path — the folder name when at the project root
const folder = !relPath || relPath === '.' ? basename(cwd) || '.' : relPath;
line1Parts.push(`${esc('38;5;39')}${folder}${reset}`);

// Git branch — only inside a repository
if (gitBranch) {
  const branch = gitBranch.length <= BRANCH_MAX_LENGTH
    ? gitBranch
    : `${gitBranch.slice(0, BRANCH_MAX_LENGTH - 13)}…${gitBranch.slice(-12)}`;
  line1Parts.push(`${esc('38;5;214')} ${branch}${reset}${esc('38;5;196')}${gitStatus}${reset}`);
}

const line1 = line1Parts.join(sep);

// ── Build Line 2 ───────────────────────────────────────────────────────────
// progress bar │ input↓ output↑ │ cache efficiency │ cache tiers │ web │ lines
const line2Parts = [];

// Progress bar — always present
line2Parts.push(progressBar(usedPct));


// Input/Output tokens — always present
if (tokenStatus === 'starting') {
  line2Parts.push(`${esc('38;5;226')}⏳ starting...${reset}`);
  line2Parts.push(na('⚡ —'));
  line2Parts.push(na('🗂  —'));
  line2Parts.push(na('—'));
} else if (tokenStatus === 'unavailable') {
  line2Parts.push(`${esc('38;5;196')}[tokens N/A]${reset}`);
  line2Parts.push(na('⚡ —'));
  line2Parts.push(na('🗂  —'));
  line2Parts.push(na('—'));
} else {
  // Input/Output — always show (0 if no data). Input is everything sent that was
  // not already cached: uncached input plus cache writes. Reads are under ⚡.
  line2Parts.push(
    `${esc('38;5;33')}${fmt(totalInput + totalCacheCreate)}↓${reset} ${esc('38;5;213')}${fmt(totalOutput)}↑${indicator}${reset}`
  );

  // Cache net efficiency — always present
  line2Parts.push(totalCacheRead > 0
    ? `${esc('38;5;99')}⚡ ${fmt(totalCacheRead)} (${cacheNetEff}%)${indicator}${reset}`
    : na(`⚡ — (—%)${indicator}`));

  // Cache write: last request (with the lifetime this session uses) + total
  if (totalCacheCreate > 0) {
    const last = lastCacheCreate > 0 ? `+${fmt(lastCacheCreate)}` : '0';
    const tier = cacheTier && cacheTTLApplies ? ` ${dim}(${cacheTier >= 3600 ? '1h' : '5m'})${reset}` : '';
    line2Parts.push(
      `${esc('38;5;147')}🗂  ${last}${reset}${tier} ${dim}/${reset} ${esc('38;5;147')}${fmt(totalCacheCreate)}${indicator}${reset}`
    );
  } else {
    line2Parts.push(na(`🗂  0 / 0${indicator}`));
  }

  // Cache event — always present
  if (cacheEvent) {
    // Color based on event type
    let evtColor = '38;5;245'; // default dim
    if (cacheEvent.startsWith('🔄')) evtColor = '38;5;196';      // red for invalidation
    else if (cacheEvent.startsWith('🆕')) evtColor = '38;5;226';  // yellow for start
    else if (cacheEvent.startsWith('⚡')) evtColor = '38;5;82';   // green for read
    else if (cacheEvent.startsWith('📈')) evtColor = '38;5;51';   // cyan for growth
    line2Parts.push(`${esc(evtColor)}${cacheEvent}${indicator}${reset}`);
  } else {
    line2Parts.push(na('no event'));
  }

  // Cache misses — only once there was one. Just after it: what was sent again
  // and why, in red. Later: how many, and the total sent again.
  if (invalidationCount > 0) {
    const recent = lastMissAt > 0 && Math.floor(Date.now() / 1000) - lastMissAt < MISS_ALERT_SECONDS;
    line2Parts.push(recent
      ? `${esc('38;5;196')}💥 ${fmt(lastMissTokens)} ${lastMissCause}${indicator}${reset}`
      : na(`💥 ${invalidationCount}× ${fmt(missRewritten)}${indicator}`));
  }

  // Cache TTL countdown — optional, toggle via CACHE_TTL_COUNTDOWN
  if (CACHE_TTL_COUNTDOWN) {
    if (cacheTTLApplies && cacheLastReadTimestamp > 0) {
      const nowSec = Math.floor(Date.now() / 1000);
      const age = nowSec - cacheLastReadTimestamp;
      const ttl = cacheTTL - cacheTTLOffset;
      const remaining = ttl - age;

      let ttlColor, ttlText;
      if (remaining <= 0) {
        ttlColor = '2';           // dim for expired
        ttlText = '⏱ EXPIRED';
      } else {
        const mins = Math.floor(remaining / 60);
        const secs = remaining % 60;
        ttlText = remaining >= 600
          ? `⏱ ${mins}m`
          : `⏱ ${mins}m${secs.toString().padStart(2, '0')}s`;

        // Same shares of the lifetime for 5m (2min, 1min) and 1h (24min, 12min)
        if (remaining > cacheTTL * 0.4)       ttlColor = '38;5;82';   // green
        else if (remaining > cacheTTL * 0.2)  ttlColor = '38;5;226';  // yellow
        else                                  ttlColor = '38;5;196';  // red
      }
      line2Parts.push(`${esc(ttlColor)}${ttlText}${indicator}${reset}`);
    } else {
      line2Parts.push(na('⏱ —'));
    }
  }
}

// Web search/fetch — only when used
if (webSearchCount > 0 || webFetchCount > 0) {
  line2Parts.push(`${esc('38;5;117')}🔍 ${webSearchCount}  📥 ${webFetchCount}${reset}`);
}

// Duration with API duration — a session total, like the lines changed beside it
line2Parts.push(apiDurationMs > 0
  ? `${esc('38;5;141')}${durationStr} ${dim}(API: ${apiDurationStr})${reset}`
  : `${esc('38;5;141')}${durationStr} ${dim}(API: —)${reset}`);

// Lines added/removed — always present
if (linesAdded > 0 || linesRemoved > 0) {
  line2Parts.push(`${esc('38;5;82')}+${linesAdded}${reset} ${esc('38;5;196')}-${linesRemoved}${reset}`);
} else {
  line2Parts.push(na('+0 -0'));
}

// 200k warning — only shown when active (some models price longer prompts differently)
if (exceeds200k) {
  line2Parts.push(`${esc('38;5;196')}⚠200k${reset}`);
}

const line2 = line2Parts.join(sep);

// ── Output ──────────────────────────────────────────────────────────────────
console.log(line1);
console.log(line2);
