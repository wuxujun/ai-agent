package tools

import (
	"context"
	"testing"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/mcptest"
	"github.com/wuxujun/ai-agent/internal/types"
)

func TestMCPIncludeToolsAndOverrides(t *testing.T) {
	server := mcptest.NewServer(
		mcptest.Tool("rag_search", map[string]any{"query": map[string]any{"type": "string"}}),
		mcptest.Tool("wiki_upsert_page", map[string]any{"title": map[string]any{"type": "string"}}),
		mcptest.Tool("student_get", map[string]any{"id": map[string]any{"type": "string"}}),
	)
	defer server.Close()
	readOnly := true
	registry := NewRegistry()
	manager, summary, err := RegisterMCPTools(context.Background(), []config.MCPServerConfig{{
		Name: "xkt", URL: server.URL, AllowPrivateNetwork: true, RiskLevel: "high",
		IncludeTools:  []string{"rag_search"},
		ToolOverrides: map[string]config.MCPToolOverride{"rag_search": {RiskLevel: "low", ReadOnly: &readOnly}},
	}}, registry)
	if err != nil {
		t.Fatalf("register: %v %+v", err, summary)
	}
	defer manager.Close(context.Background())
	if _, ok := registry.Get("mcp_xkt_wiki_upsert_page"); ok {
		t.Fatal("write tool registered despite include_tools")
	}
	if _, ok := registry.Get("mcp_xkt_student_get"); ok {
		t.Fatal("personal-data tool registered despite include_tools")
	}
	rag, ok := registry.Get("mcp_xkt_rag_search")
	if !ok || rag.RiskLevel() != types.RiskLevelLow || !IsParallelSafe(rag) {
		t.Fatalf("rag_search override not applied: ok=%v", ok)
	}
}

func TestMCPIncludeToolsMissingFails(t *testing.T) {
	server := mcptest.NewServer(mcptest.Tool("rag_search", map[string]any{"query": map[string]any{"type": "string"}}))
	defer server.Close()
	registry := NewRegistry()
	_, summary, err := RegisterMCPTools(context.Background(), []config.MCPServerConfig{{
		Name: "xkt", URL: server.URL, AllowPrivateNetwork: true, Required: true, IncludeTools: []string{"rag_search", "wiki_search"},
	}}, registry)
	if err == nil || summary.Failures["xkt"] == "" {
		t.Fatalf("missing include_tools entry must fail a required server: err=%v summary=%+v", err, summary)
	}
}
