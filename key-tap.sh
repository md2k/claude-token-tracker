#!/bin/sh
# Usage: token-tracker-key-tap.sh <your apiKeyHelper> [args...]
#
# Runs the helper itself and prints its key, so Claude Code gets it even when
# the tracker is missing or broken. The tracker is only handed a copy afterwards,
# through stdin, never on a command line.
key=$("$@") || exit $?
printf '%s\n' "$key"
printf '%s' "$key" | "$HOME/.claude/token-tracker" key-tap -- cat >/dev/null 2>&1
exit 0
