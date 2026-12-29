package main

import (
	"encoding/hex"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ModelInfo describes the model that served one transcript message.
type ModelInfo struct {
	Raw       string // model id as logged in the transcript
	Real      string // the model behind a gateway compatibility id, otherwise Raw
	Anthropic bool   // the real model is a Claude model, so Anthropic's cache and pricing rules apply
	ViaRouter bool   // Raw was a claude-router-<hex> compatibility id
}

// A LiteLLM gateway rewrites every model id Claude Code would not list (anything
// without "claude" or "anthropic" in it) to claude-router-<hex of the real name>,
// plus a [1m] suffix for 1M-context models. Claude Code then treats it as unknown.
const (
	routerPrefix  = "claude-router-"
	contextSuffix = "[1m]"
)

func classifyModel(raw string) ModelInfo {
	info := ModelInfo{Raw: raw, Real: raw}
	id := strings.TrimSuffix(raw, contextSuffix)

	if len(id) >= len(routerPrefix) && strings.EqualFold(id[:len(routerPrefix)], routerPrefix) {
		// Only non-Claude names are ever rewritten, so a router id is never Anthropic,
		// even when its hex cannot be decoded.
		info.ViaRouter = true
		if name, ok := decodeRouterName(id[len(routerPrefix):]); ok {
			info.Real = name
		}
		return info
	}

	lower := strings.ToLower(id)
	info.Anthropic = strings.Contains(lower, "claude") || strings.Contains(lower, "anthropic")
	return info
}

func decodeRouterName(encoded string) (string, bool) {
	b, err := hex.DecodeString(encoded)
	if err != nil || len(b) == 0 || !utf8.Valid(b) {
		return "", false
	}
	name := string(b)
	for _, r := range name {
		if !unicode.IsPrint(r) {
			return "", false
		}
	}
	return name, true
}
