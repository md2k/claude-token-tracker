package main

import (
	"encoding/hex"
	"testing"
)

func TestClassifyModel(t *testing.T) {
	router := func(name, suffix string) string {
		return "claude-router-" + hex.EncodeToString([]byte(name)) + suffix
	}
	tests := []struct {
		name string
		raw  string
		want ModelInfo
	}{
		{"claude direct", "claude-sonnet-5-5", ModelInfo{Raw: "claude-sonnet-5-5", Real: "claude-sonnet-5-5", Anthropic: true}},
		{"claude with context suffix", "claude-opus-5-5[1m]", ModelInfo{Raw: "claude-opus-5-5[1m]", Real: "claude-opus-5-5[1m]", Anthropic: true}},
		{"claude behind a cloud prefix", "us.anthropic.claude-sonnet-4-6", ModelInfo{Raw: "us.anthropic.claude-sonnet-4-6", Real: "us.anthropic.claude-sonnet-4-6", Anthropic: true}},
		{"router id from the real gateway", "claude-router-646565707365656b2d76342d70726f", ModelInfo{Raw: "claude-router-646565707365656b2d76342d70726f", Real: "deepseek-v4-pro", ViaRouter: true}},
		{"router id with context suffix", router("deepinfra/Kimi-K3.1-Pro", "[1m]"), ModelInfo{Raw: router("deepinfra/Kimi-K3.1-Pro", "[1m]"), Real: "deepinfra/Kimi-K3.1-Pro", ViaRouter: true}},
		{"router id, upper-case prefix", "CLAUDE-ROUTER-" + hex.EncodeToString([]byte("gpt-6-luna")), ModelInfo{Raw: "CLAUDE-ROUTER-" + hex.EncodeToString([]byte("gpt-6-luna")), Real: "gpt-6-luna", ViaRouter: true}},
		{"router id whose hex is broken is still not Claude", "claude-router-zz", ModelInfo{Raw: "claude-router-zz", Real: "claude-router-zz", ViaRouter: true}},
		{"router id that decodes to control bytes", "claude-router-0001", ModelInfo{Raw: "claude-router-0001", Real: "claude-router-0001", ViaRouter: true}},
		{"empty router payload", "claude-router-", ModelInfo{Raw: "claude-router-", Real: "claude-router-", ViaRouter: true}},
		{"non-Claude model", "gpt-6-luna", ModelInfo{Raw: "gpt-6-luna", Real: "gpt-6-luna"}},
		{"empty", "", ModelInfo{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyModel(tt.raw); got != tt.want {
				t.Errorf("classifyModel(%q) = %+v, want %+v", tt.raw, got, tt.want)
			}
		})
	}
}
