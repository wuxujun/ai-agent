package main

import (
	"testing"

	"github.com/wuxujun/ai-agent/internal/config"
)

func TestMCPConfigWarnings(t *testing.T) {
	warnings := mcpConfigWarnings([]config.MCPServerConfig{
		{Name: "shared", RiskLevel: "low"},
		{Name: "scoped", RiskLevel: "low", ReadOnly: true, AllowedTenants: []string{"a"}},
		{Name: "useless-ro", RiskLevel: "high", ReadOnly: true, AllowedTenants: []string{"a"}},
		{Name: "off", Disabled: true},
	})
	got := map[string][]string{}
	for _, w := range warnings {
		got[w.server] = append(got[w.server], w.message)
	}
	if len(got["shared"]) != 1 || got["shared"][0] != mcpWarnSharedTenants {
		t.Errorf("shared: %v", got["shared"])
	}
	if len(got["scoped"]) != 0 {
		t.Errorf("scoped server must not warn: %v", got["scoped"])
	}
	if len(got["useless-ro"]) != 1 || got["useless-ro"][0] != mcpWarnReadOnlyNoEffect {
		t.Errorf("useless-ro: %v", got["useless-ro"])
	}
	if len(got["off"]) != 0 {
		t.Errorf("disabled server must not warn: %v", got["off"])
	}
}
