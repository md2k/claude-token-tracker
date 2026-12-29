#!/bin/sh
# Usage: token-tracker-key-tap.sh <your apiKeyHelper> [args...]
#
# Runs the helper itself and prints its key, so Claude Code gets it even when
# the tracker is missing or broken. The tracker is only handed a copy afterwards,
# through stdin, never on a command line.
key=$("$@") || exit $?
printf '%s\n' "$key"
# $PPID is the Claude Code process: the key is filed under it, and the status
# line of the same instance asks by it.
printf '%s' "$key" | TOKEN_TRACKER_CLAUDE_PID=$PPID "$HOME/.claude/token-tracker" key-tap -- cat >/dev/null 2>&1
exit 0
