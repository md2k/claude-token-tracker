# Claude Token Counter

A lightweight Go daemon and status line for Claude Code: live token and cache figures, what lost cache cost you, subagent usage, and, if you turn it on, the real session cost behind a LiteLLM gateway.

<img width="1386" height="39" alt="Claude Token Counter statusline" src="docs/statusline-v2.png" />

## Features

- **Token and cache figures** from the transcript, subagents included
- **Subagents** running/total, with their own share of the tokens
- **Cache misses** - how often the cache was lost, how much was sent again, and why (model switch, idle)
- **Cache TTL countdown** - follows the 5-minute or 1-hour lifetime the session actually uses
- **Real cost behind a LiteLLM gateway**, read from its spend records (opt-in)
- **Incremental parsing** and in-memory state; the status line queries the daemon
- **Auto-start and auto-stop** of the daemon
- **HTTP API** and a **transcript analyzer** script

## What is supported

| Setup | Tokens and cache | Cost shown |
|---|---|---|
| Anthropic API or subscription | yes | Claude Code's figure |
| LiteLLM gateway, key in `ANTHROPIC_AUTH_TOKEN` or `ANTHROPIC_API_KEY` | yes | the gateway's record, `ᵍʷ`, [when turned on](#gateway-access-is-opt-in) |
| LiteLLM gateway, key from `apiKeyHelper` wrapped with `key-tap` | yes | the gateway's record, `ᵍʷ`, [when turned on](#gateway-access-is-opt-in) |
| LiteLLM gateway, key from a plain `apiKeyHelper` | yes | Claude Code's figure; `~…ᵉ` with non-Claude models |
| Other gateways | yes | Claude Code's figure; `~…ᵉ` with non-Claude models |

Developed on macOS; other systems are untested. Gateway cost was tested with LiteLLM 1.115.1 and needs its database spend logs.

## Requirements

- Go 1.25+ (for building)
- Node.js 18+ (the statusline queries the daemon with built-in `fetch`)
- Claude Code CLI
- A Nerd Font for proper icon display (recommended: [MesloLGS NF](https://github.com/romkatv/powerlevel10k#meslo-nerd-font-patched-for-powerlevel10k))

## Installation

### Quick Install (Recommended)

```bash
# Clone the repository
git clone https://github.com/md2k/claude-token-tracker.git
cd claude-token-tracker

# Build and install (automatically detects ~/.claude directory)
make install
```

The `make install` command will:
- Build the `token-tracker` binary for your OS
- Install to `~/.claude/` if the directory exists
- Make scripts executable
- Show next steps

### Manual Installation

```bash
# Clone the repository
git clone https://github.com/md2k/claude-token-tracker.git
cd claude-token-tracker

# Build the daemon
make build
# or: go build -o token-tracker .

# Install daemon and statusline script to ~/.claude directory
mkdir -p ~/.claude
# copy, then rename: writing over a binary that is running breaks it on macOS
for f in token-tracker:token-tracker statusline.mjs:statusline.mjs key-tap.sh:token-tracker-key-tap.sh; do
  cp "${f%:*}" ~/.claude/"${f#*:}".new && mv -f ~/.claude/"${f#*:}".new ~/.claude/"${f#*:}"
done
```

### Makefile Targets

```bash
make help     # Show available commands
make build    # Build the binary only
make install  # Build and install to ~/.claude
make clean    # Remove built binary
```

### Configure Claude Code Settings

Add the `statusLine` key to `~/.claude/settings.json`. If you already have the file, put the key **inside** the existing top-level braces, next to your other settings:

```json
{
  "statusLine": {
    "type": "command",
    "command": "~/.claude/statusline.mjs",
    "refreshInterval": 10
  }
}
```

Only if the file does not exist yet can you copy the example instead:

```bash
cp -n settings.example.json ~/.claude/settings.json
```

Do not append it to an existing file: that makes the JSON invalid.

With a gateway key from `apiKeyHelper`, see [Keys from `apiKeyHelper`](#keys-from-apikeyhelper) for one more line.

### Updating

```bash
git pull
make install
curl http://localhost:7777/shutdown   # stop the old daemon; the status line starts the new one
```

The daemon keeps running the old version until it is stopped. It may answer `connection refused`, which only means it was not running. After a restart, a key that came from `apiKeyHelper` is handed over again the next time Claude Code runs the helper.

## Usage

The daemon **auto-starts** when needed by the statusline script. You don't need to start it manually.

### Manual Daemon Control

```bash
# Start with default settings (auto-started by statusline)
~/.claude/token-tracker

# Custom configuration
~/.claude/token-tracker --port 8888 --timeout 10m --idle-timeout 30m

# Never auto-stop sessions
~/.claude/token-tracker --timeout never

# Never shutdown daemon when idle
~/.claude/token-tracker --idle-timeout never

# Run in background with custom settings
~/.claude/token-tracker --log-level silent > /dev/null 2>&1 &

# Graceful shutdown via API
curl http://localhost:7777/shutdown
```

### Command-line Options

```
--port <port>                  HTTP server port (default: 7777)
--timeout <duration>           Session inactivity timeout (default: 5m)
                              Examples: 5m, 1h, never
--idle-timeout <duration>      Daemon idle shutdown timeout (default: 10m)
                              Daemon stops if no requests for this duration
                              Examples: 10m, 1h, never
--cache-rebuild-alert <duration> How long /tokens reports cache_rebuilding after an
                              invalidation (default: 60s); the bundled statusline does not use it
                              Examples: 30s, 60s, 90s
--cache-ttl-offset <duration>  Safety margin for cache TTL countdown (default: 10s)
                              Subtracted from the cache lifetime (5m or 1h) for conservative countdown
                              Examples: 10s, 20s, 30s
--cache-drop-threshold <tokens> Token count drop to detect cache invalidation (default: 10000)
                              Detects checkpoint-based cache expiration
--max-scan-buffer <MB>        Max scanner buffer size in MB for parsing large JSONL lines
                              (default: 100). Handles transcript lines containing browser
                              snapshots, base64 screenshots, or large tool results.
                              Starts at 64KB and grows on demand up to this limit.
--log-level <level>            Log level: info, silent (default: info)
--pid-file <path>              PID file path (default: ~/.claude/token-tracker.pid)
--cost <gateway|estimate>      For sessions that say nothing: gateway reads their spend
                              records (default: estimate)
--prices                       For sessions that say nothing: read the gateway's price
                              list (default: not read)
```

## API

### Endpoints

- **`GET /health`** - Health check
  ```bash
  curl http://localhost:7777/health
  # {"status":"ok"}
  ```

- **`GET /tokens?path=<file>`** - Get token counts for a transcript file
  ```bash
  curl "http://localhost:7777/tokens?path=/path/to/transcript.jsonl"
  # {
  #   "input_tokens": 27814,
  #   "output_tokens": 70997,
  #   "cache_read_tokens": 17891893,
  #   "cache_create_tokens": 1582021,
  #   "cache_tier_5m_tokens": 1580000,
  #   "cache_tier_1h_tokens": 2021,
  #   "web_search_count": 3,
  #   "web_fetch_count": 2,
  #   "last_cache_create_tokens": 1523,
  #   "last_cache_tier_5m_tokens": 1523,
  #   "last_cache_tier_1h_tokens": 0,
  #   "cache_event": "📈 GREW (+1.3k)",
  #   "cache_rebuilding": false,
  #   "cache_last_read_timestamp": 1770640116,
  #   "cache_ttl_offset_seconds": 10,
  #   "invalidation_count": 4,
  #   "total_tokens_invalidated": 284900
  # }
  ```

  Response fields:
  - `input_tokens`: Fresh input tokens (not from cache)
  - `output_tokens`: Claude's response tokens
  - `cache_read_tokens`: Tokens retrieved from cache (savings)
  - `cache_create_tokens`: Total cumulative tokens written to cache
  - `cache_tier_5m_tokens`: Cumulative tokens written to the 5-minute ephemeral cache tier
  - `cache_tier_1h_tokens`: Cumulative tokens written to the 1-hour ephemeral cache tier
  - `web_search_count`: Cumulative web search requests made by server tools
  - `web_fetch_count`: Cumulative web fetch requests made by server tools
  - `last_cache_create_tokens`: Tokens written in the most recent message
  - `last_cache_tier_5m_tokens`: Last message's tokens written to 5-minute tier
  - `last_cache_tier_1h_tokens`: Last message's tokens written to 1-hour tier
  - `cache_event`: Latest cache lifecycle event (`🆕 CACHE START`, `⚡ CACHE READ`, `🔄 INVALIDATION (↓Xk)`, `📈 GREW (+Xk)`, or empty)
  - `cache_rebuilding`: Boolean indicating if cache is currently rebuilding
  - `cache_last_read_timestamp`: Unix timestamp of last cache read, sourced from transcript timestamps for accuracy (0 if no active cache)
  - `cache_ttl_offset_seconds`: Configured safety margin for TTL countdown (default: 10s)
  - `miss_rewritten_tokens`, `last_miss_tokens`, `last_miss_cause`, `last_miss_timestamp`: tokens sent again after lost cache, and why
  - `cache_ttl_seconds`: Lifetime of the latest cache write (300 or 3600, 0 if none)
  - `subagents_running`, `subagents_total`: Subagents of this session
  - `model`, `model_anthropic`: Model of the latest main-conversation message
  - `gateway_cost`: `{state, usd, rows, as_of, claude_cost_at, counting, oldest, incomplete, estimated_usd}`, state one of `none`, `pending`, `ok`, `stale`, `unavailable`, `off`. Filled only through the private socket
  - `estimate`: `{state, usd}`, the transcript priced at the gateway's rates; `ok` or `none`
  - `subagents_input_tokens`, `subagents_output_tokens`, `subagents_cache_read`, `subagents_cache_create`: the subagents' share of the totals
  - `invalidation_count`: Number of cache invalidations detected (drops ≥ 10k tokens)
  - `total_tokens_invalidated`: Sum of all cache_read drops across invalidations

- **`GET /status`** - Daemon status and active sessions
  ```bash
  curl http://localhost:7777/status | jq
  # {
  #   "active_sessions": 1,
  #   "timeout": "5m0s",
  #   "sessions": [...]
  # }
  ```

- **`GET /metrics`** - Detailed tracking metrics
  ```bash
  curl http://localhost:7777/metrics | jq
  # {
  #   "active_sessions": 1,
  #   "session_timeout": "5m0s",
  #   "idle_timeout": "10m0s",
  #   "last_request": "2025-10-17T15:42:00+02:00",
  #   "idle_for": "2s",
  #   "sessions": [
  #     {
  #       "path": "/path/to/transcript.jsonl",
  #       "file_size": 819200,
  #       "parse_count": 42,
  #       "avg_parse_time": "1.2ms",
  #       "tracking_duration": "5m30s",
  #       ...
  #     }
  #   ]
  # }
  ```

- **`POST /shutdown`** - Graceful shutdown
  ```bash
  curl http://localhost:7777/shutdown
  # {"status":"shutting down"}
  ```

## Statusline Layout

Two lines. Line 1 says who and where, line 2 what the session is doing.

```
Sonnet 5.6     │ 1m ctx   │ 🤖 0/2: ⚡5.1m 299.5k↓ 56.3k↑ᵈ │ $18.9052ᵍʷ │ 01fe6720-f91b-4cb6-80d5-81f9016365a7 │ /projects/go/claude-token-tracker │  feat/gateway-aware-cost
▓▓▓▓▓▓▓▓▓░░░░░░░░░░░  47% │ 1.4m↓ 478.8k↑ᵈ │ ⚡ 71.5m (98.1%)ᵈ │ 🗂  +497 (1h) / 1.4mᵈ │ 📈 GREW (+12.6k)ᵈ │ 💥 3× 538.4kᵈ │ ⏱ 59mᵈ │ 21h23m (API: 1h03m) │ +1174 -14 │ ⚠200k
```

### Markers: where a value comes from

| Marker | Meaning |
|---|---|
| `ᵈ` | Read from the transcript by the daemon |
| `⏳` | The gateway total is still being counted |
| `ᵍʷ` | Cost recorded by the gateway (fetched by the daemon) |
| `~…ᵉ` | **Estimate**: there is no current gateway figure. See [Estimates](#estimates) |
| none | Passed on from Claude Code as is |

### Line 1

| Section | Example | Source | Description |
|---------|---------|--------|-------------|
| Model | `Sonnet 5.6` | Claude Code | Active model |
| Context | `1m ctx` | Claude Code | Context window size |
| Subagents | `🤖 1/3: ⚡5.1m 300k↓ 56k↑ᵈ` | daemon | Running/total, then their cache read, input and output. Already counted in the figures on line 2. Purple while one runs. Absent with none |
| Agent | `🤖 name` | Claude Code | Only in `--agent` sessions |
| Cost | `$18.9052ᵍʷ`, `~$6.1900ᵉ`, `$6.1900` | see markers | Session cost in USD |
| Session ID | `01fe6720-…` | Claude Code | Full session ID |
| Path | `/projects/go/app` | Claude Code | Folder name at the project root, else the relative path, shortened when long |
| Git | ` main ✚2` | `git` | Branch (middle cut out over 32 characters) and status. Absent outside a repository |

### Line 2

| Section | Example | Source | Description |
|---------|---------|--------|-------------|
| Context used | `▓▓▓▓░░░░ 47%` | Claude Code | Size of the current conversation against the window |
| Tokens | `1.4m↓ 478.8k↑ᵈ` | daemon | Session totals. `↓` is input not served from cache (uncached plus cache writes), `↑` is output |
| Cache read | `⚡ 71.5m (98.1%)ᵈ` | daemon | Tokens read from cache, and net efficiency |
| Cache write | `🗂 +497 (1h) / 1.4mᵈ` | daemon | Last request's write, the lifetime in use, and the total |
| Cache event | `📈 GREW (+12.6k)ᵈ` | daemon | Latest cache event, see below |
| Cache misses | `💥 3× 538.4kᵈ` | daemon | Times the cache was lost, and the tokens sent again because of it. For 5 minutes after one, in red with its cause: `💥 244k model switch` (or `idle 100m`, `unknown`). Absent with none. `/compact` is not told apart yet |
| Countdown | `⏱ 59mᵈ` | daemon | Time until the cache expires, 5m or 1h as the session uses. Green, then yellow below 40% of it, red below 20%, then `EXPIRED`. `⏱ —` for non-Claude models |
| Web tools | `🔍 2  📥 5` | daemon | Web searches and fetches. Absent with none |
| Duration | `21h23m (API: 1h03m)` | Claude Code | Wall clock and time spent in API calls |
| Lines | `+1174 -14` | Claude Code | Lines added and removed |
| Long prompt | `⚠200k` | Claude Code | The last request was over 200k tokens; some models price that differently |

`⏳ starting...` shows while the daemon starts, `[tokens N/A]` when it cannot be reached.

### Icons

| Icon | Meaning |
|------|---------|
| `↓` / `↑` | Input not served from cache / output |
| `⚡` | Cache read |
| `🗂` | Cache write |
| `📈` `🆕` `🔄` | Cache grew / started / invalidated |
| `💥` | Cache misses |
| `⏱` | Time left in the cache |
| `🤖` | Subagents, or the agent name |
| `🔍` / `📥` | Web search / web fetch |
| `✚` `✘` `?` | Staged / modified / untracked files |
| `⚠200k` | Prompt over 200k tokens |

### Context Bar Colors

0-19% cyan, 20-39% green, 40-59% yellow, 60-79% orange, 80-100% red.

### Cache Events

| Event | Color | Trigger |
|-------|-------|---------|
| `🆕 CACHE START` | Yellow | First cache write |
| `⚡ CACHE READ` | Green | First cache read |
| `🔄 INVALIDATION (↓109k)` | Red | Cache read drops by 10k tokens or more |
| `📈 GREW (+12.5k)` | Cyan | Cache read grows by 1k tokens or more |

Net efficiency is `(cache_read - cache_create) / (input + cache_read) * 100`. Unlike a hit rate it subtracts the writes, so a session that keeps rebuilding its cache does not show a misleading 99.99%.

## Cost behind an LLM gateway

With a LiteLLM gateway, and [only when you turn it on](#gateway-access-is-opt-in), the daemon reads the session's own spend from `/spend/logs/v2`, using the key the session already uses; an ordinary virtual key may read its own rows. With a key in `ANTHROPIC_AUTH_TOKEN` or `ANTHROPIC_API_KEY` nothing else is needed.

- The status line hands the gateway URL, key and proxy to the daemon over a private socket (`~/.claude/token-tracker.sock`, mode 0600), never over the TCP port. The key is kept in memory only.
- If lookups fail for 3 minutes (an expired key, no network), the cost becomes `~…ᵉ`: the last record plus what Claude Code has added since. It returns to `ᵍʷ` at the next successful lookup.
- The daemon is started with `HOME`, `PATH` and the `SSL_CERT_*` variables only.
- The figure lags by up to half a minute.
- Long sessions stay cheap to look up. The daemon saves the total up to a checkpoint in `~/.claude/token-tracker-spend/` (no key is stored) and asks only for newer rows, going back a few minutes because a row is written when its request ends (twice the session's longest request, between 5 minutes and an hour). A first count, or catching up after a pause, asks only about the times the transcripts show work, so idle days cost nothing. A file is removed once its session's transcript is gone, so a session you can still resume keeps it; deleting the folder just makes the next count start over.
- The gateway is shared, so the daemon is gentle with it: at most 60 requests a minute per gateway, sessions spread a few seconds apart, and after a failed or timed-out lookup the wait doubles, from 30 seconds up to 10 minutes.
- Claude Code's figure can also be wrong for a Claude model newer than the installed version; the gateway's is not affected.

`⏳` after the cost means a first count or a catch-up is still running; the figure beside it is not the gateway's total yet.

### Gateway access is opt-in

The tracker asks the gateway for nothing until you say so. To turn it on for every session, either add the flags to the status line command in `~/.claude/settings.json`:

```json
{ "statusLine": { "type": "command", "command": "~/.claude/statusline.mjs --cost gateway --prices", "refreshInterval": 10 } }
```

or create `~/.claude/token-tracker.json`:

```json
{ "cost": "gateway", "prices": true }
```

If both are there, the command's flags win over the file.

| What it allows | In the file | For one session (environment) |
|---|---|---|
| Reading the session's spend records, for the `ᵍʷ` figure | `"cost": "gateway"` (default `"estimate"`) | `TOKEN_TRACKER_COST=gateway` or `estimate` |
| Reading the gateway's price list, for priced estimates | `"prices": true` (default `false`) | `TOKEN_TRACKER_PRICES=true` or `false` |

- The session's variable wins over the command's flags and the file, so one session can opt out, or in:
  ```bash
  TOKEN_TRACKER_COST=estimate TOKEN_TRACKER_PRICES=false claude
  ```
- With both off the daemon makes no request to the gateway for that session.
- A file that is not valid JSON, or a value that is not understood, counts as off.
- Set the variables in the shell that starts Claude Code. A value under `env` in Claude Code's `settings.json` overrides the shell, so use the file for a choice you want to override per session.
- Without the price list nothing is priced: a session with non-Claude models shows Claude Code's figure as `~…ᵉ`, and a session the gateway has only part of is marked but not filled.
- The daemon itself also takes `--cost gateway` and `--prices`, for sessions that say nothing. The status line starts the daemon without them, so they only last as long as a daemon you started yourself; use the command or the file for a lasting choice.

### Estimates

| When | What `~…ᵉ` is |
|---|---|
| Lookups have failed for 3 minutes | the last gateway figure plus what Claude Code has added since |
| The gateway has only part of the session: replies in the transcript are more than an hour older than its oldest record | the gateway's records plus those replies priced at its rates. This happens when the gateway has deleted old spend logs, when a key can only see its own requests, or when the session started on another endpoint. It is closer than the records alone, but still low |
| No gateway figure and a non-Claude model was used (not turned on, or the key cannot read spend), and the price list may be read | the transcript's tokens priced at the gateway's own rates from `/model/info`, including cache lifetimes, long-prompt tiers and off-peak hours. Read about hourly |
| Same, but the rates are not available | Claude Code's figure, which can be several times too high |

A priced estimate **reads low**: some calls Claude Code makes are billed but not written to the transcript, such as the model call behind a web search, background calls and the auto-mode classifier for non-Claude models. In test sessions that was 5% to 20% of the cost.

A session with Claude models only shows Claude Code's own figure without a marker: it includes those calls, and is wrong only if your Claude Code version does not know a model's price.

### Keys from `apiKeyHelper`

Such a key is not in the status line's environment, so the tracker needs a copy of it. Put the `key-tap` script in front of the helper:

```json
{ "apiKeyHelper": "~/.claude/token-tracker-key-tap.sh /path/to/your-helper.sh" }
```

How it works:

1. Claude Code needs a key and runs the command above, as it would run the helper.
2. The script runs your helper and prints the key for Claude Code, with the helper's error output and exit status. The tracker is not involved in this step, so a missing or broken tracker cannot cost you the key.
3. It then gives `token-tracker` a copy, which goes to the daemon over the private socket, filed under that Claude Code instance and its gateway URL. It starts the daemon if needed.
4. The status line asks the daemon for the cost, naming its own instance, and the daemon reads the session's spend with that instance's key.

Good to know:

- The helper runs only when Claude Code asks for it. The tracker never runs it, so it causes no extra logins.
- Several instances with different gateways and helpers stay apart.
- The daemon stays running while an instance that handed over a key is alive. After a daemon restart the gateway cost returns when Claude Code next runs the helper (`CLAUDE_CODE_API_KEY_HELPER_TTL_MS`, 5 minutes by default).

If you manage Claude Code through managed settings, its `modelPricing` setting is another option: it applies your own rates and needs no tracker.

## Customization

You can customize the statusline by editing `~/.claude/statusline.mjs`. Configuration options at the top of the file:

```javascript
// Path Truncation Configuration
const PATH_MAX_LENGTH = 40;           // Maximum path length before truncation
const PATH_SHORTEN_STRATEGY = true;   // Enable intelligent path shortening

// Cache TTL Countdown Configuration
const CACHE_TTL_COUNTDOWN = true;     // Set to false to hide the countdown

// Progress Bar Configuration
const BAR_WIDTH = 20;                 // Width of the context window progress bar
```

### Path Truncation

The statusline intelligently truncates long directory paths (inspired by Powerlevel10k):

**Strategy:**
- Keeps project/workspace name full
- Truncates parent directories to first letter
- Keeps current directory (last segment) full
- If still too long, truncates project name with ellipsis

**Examples:**
```
~/git/user/claude-token-counter                 → ~/git/user/claude-token-counter
~/git/user/claude-token-counter/src/components  → ~/g/u/claude-token-counter/s/components
~/git/user/my-very-long-project-name/src/...    → ~/g/u/my-very-long-project-…/s/c/buttons
```

**Configuration:**
- `PATH_MAX_LENGTH`: Maximum characters (default: 40)
- `PATH_SHORTEN_STRATEGY`: Enable/disable truncation (default: true)

## Font Requirements

The statusline uses special Unicode characters including superscripts. For best display, install a Nerd Font:

**Recommended: MesloLGS NF** (used with Powerlevel10k)
- Download: https://github.com/romkatv/powerlevel10k#meslo-nerd-font-patched-for-powerlevel10k
- Or install from [Nerd Fonts](https://www.nerdfonts.com/)

Configure your terminal to use the installed Nerd Font.

## How It Works

1. **Auto-start**: Statusline script checks if daemon is running, starts it only when the port refuses connections (a slow reply means busy, not dead)
2. **File watching**: Daemon uses `fsnotify` to watch transcript files for changes
3. **Incremental parsing**: Only new lines since last read are parsed
4. **In-memory cache**: Token counts stored in memory for instant API responses
5. **Cache misses**: a drop in cache reads of 10k tokens or more; the tokens sent again and the likely cause are kept
6. **Subagents**: their transcripts under `<session>/subagents/` are added to the totals
7. **Auto-cleanup**: Inactive sessions cleaned up after timeout (default: 5m)
8. **Idle shutdown**: Daemon stops after the idle timeout (default: 10m)
9. **One daemon**: the TCP port (loopback only) is the lock, so several status lines starting it at once are safe

## Performance

- **Status line update**: ~75ms with the daemon queried in-process
- **API response time**: ~1-2ms (cached data)
- **Memory usage**: Minimal (~few MB for typical usage)

## Troubleshooting

### Daemon not starting

```bash
# Check if port is already in use
lsof -i :7777

# Check logs if running manually
~/.claude/token-tracker --log-level info
```

### Daemon returns stale/frozen data

If token counts stop updating mid-session, it may be caused by a large JSONL line exceeding the scanner buffer (e.g., browser snapshots, base64 screenshots). Check the daemon logs or test directly:

```bash
# Check for scanner errors
curl "http://localhost:7777/tokens?path=/path/to/transcript.jsonl"
# If you see "bufio.Scanner: token too long", increase the buffer:
~/.claude/token-tracker --max-scan-buffer 200  # 200MB max
```

### Statusline not showing tokens

```bash
# Test statusline manually
echo '{"model":{"display_name":"Test"},"transcript_path":"/path/to/transcript.jsonl","cost":{},"workspace":{"current_dir":"~"}}' | ~/.claude/statusline.mjs

# Check if daemon is running
curl http://localhost:7777/health

# Check daemon status
curl http://localhost:7777/status | jq
```

### View detailed metrics

```bash
# Get comprehensive tracking statistics
curl http://localhost:7777/metrics | jq

# Monitor idle timeout
watch -n 1 'curl -s http://localhost:7777/metrics | jq ".idle_for"'
```

## Transcript Analyzer

The `analyze_transcript.py` script provides detailed analysis of Claude Code transcript files, showing per-message token usage, cache events, and cost breakdowns.

### Features

- **Per-message token tracking** - Single-line table format showing usage per message
- **Cache event detection** - Identifies cache start, reads, invalidations, and growth
- **Per-model breakdown** - Tracks usage across different models (Sonnet, Haiku, Opus)
- **Cost calculation** - Estimated at 5-minute cache write rates, only for the older models listed in the script
- **Cache efficiency** - Shows savings from prompt caching
- **Mixed-model support** - Handles sessions using multiple models

### Usage

```bash
# Basic usage
python3 analyze_transcript.py ~/.claude/transcripts/session-123.jsonl

# Or using the installed script
./analyze_transcript.py ~/.claude/transcripts/session-123.jsonl
```

### Example Output

```
Analyzing: ~/.claude/transcripts/session-123.jsonl

 Msg#    Input   Output   CacheR   CacheC      Ctx    Eff% Event
==================================================================================================================================
    1      552      216        0        0      552       -
    2        4        1        0    15.6k      556       - 🆕 CACHE START
    3        8      423    15.6k    16.1k      564   99.95 ⚡ CACHE READ
  ...
  804        8        6   109.0k   109.8k    31.7k   99.99
  805       10        6        0   109.8k   31.7k       - 🔄 INVALIDATION (↓109.0k)
  ...
==================================================================================================================================

SUMMARY:
Total Messages: 1172

Input Tokens:
  Fresh (non-cached): 37.5k
  From Cache:         146.7m
  TOTAL INPUT:        146.7m

Output Tokens:        97.2k
Cache Written:        1.6m

Note: 'Ctx' column shows cumulative fresh input tokens (running total)

CACHE ANALYSIS:
  Hit Rate:             99.97%  (cache_read / total_input)
  Net Efficiency:       98.9%   (cache_read - cache_create) / total_input
  Write Overhead:       1.1%    (cache_create / cache_read)
  Invalidations:        1       (total drops >= 10k tokens)
  Tokens Invalidated:   109.0k  (sum of all drops)
  Avg per Invalidation: 109.0k
  Cache Writes:         1.6m    (total cache_create)
  Cache Reads:          146.7m  (total cache_read)

==================================================================================================================================

PER-MODEL BREAKDOWN & COSTS:

claude-3-5-haiku-20250110:
  Messages: 368
  Input:    298.4k
  Output:   5.0k
  Cache R:  0
  Cache W:  2.1k
  Cost:     $0.2609

claude-sonnet-4-5-20250929:
  Messages: 804
  Input:    2.0k
  Output:   88.9k
  Cache R:  14.6m
  Cache W:  1.4m
  Cost:     $10.97

TOTAL COST:         $11.23
=                   $11.23

Cost without cache:  $54.76
Savings from cache:  $43.53 (79.5%)
```

### Column Descriptions

- **Msg#** - Message number in session
- **Input** - Fresh input tokens (non-cached)
- **Output** - Output tokens from Claude's response
- **CacheR** - Cache read tokens (retrieved from cache)
- **CacheC** - Cache creation tokens (written to cache)
- **Ctx** - Cumulative fresh input tokens
- **Eff%** - Net cache efficiency for this message (accounts for cache write overhead)
- **Event** - Cache events (🆕 START, ⚡ READ, 🔄 INVALIDATION, 📈 GROWTH)

### Use Cases

- **Debug cache invalidation** - See exactly when and why cache expires
- **Analyze token usage patterns** - Understand how tokens accumulate
- **Cost tracking** - Compare actual costs vs without caching
- **Mixed-model analysis** - Track usage across Haiku and Sonnet
- **Session auditing** - Review complete token usage history

## Integration

The statusline script integrates seamlessly with Claude Code:
- Updates on each assistant message + every `refreshInterval` seconds (default: 10s)
- Auto-starts daemon on first request
- Shows `[tokens N/A]` when the daemon cannot be reached
- Daemon auto-stops when Claude sessions end

## License

MIT

## Contributing

Contributions welcome! Please open an issue or pull request.

## Acknowledgments

- Built for [Claude Code](https://github.com/anthropics/claude-code)
- Font icons from [Nerd Fonts](https://www.nerdfonts.com/)
- Inspired by [Powerlevel10k](https://github.com/romkatv/powerlevel10k)
