package orchestrator

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/mcptest"
	"github.com/wuxujun/ai-agent/internal/tools"
	"google.golang.org/genai"
)

func TestADKUsesRegisteredSanitizedMCPSchema(t *testing.T) {
	server := mcptest.NewServer(mcptest.Tool("lookup", mcptest.AnnotatedProperties()))
	defer server.Close()
	const name = "mcp_adk_schema_lookup"
	manager, summary, err := tools.RegisterMCPTools(t.Context(), []config.MCPServerConfig{{Name: "adk_schema", URL: server.URL, AllowPrivateNetwork: true}}, tools.DefaultRegistry)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close(context.Background())
	defer tools.Unregister(name)
	if summary.ToolsRegistered != 1 {
		t.Fatalf("summary = %+v", summary)
	}
	registered, _ := tools.Get(name)
	before, _ := json.Marshal(registered.Parameters())
	dynamic, err := buildADKMCPTools()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, candidate := range dynamic {
		if candidate.Name() != name {
			continue
		}
		found = true
		declaration := candidate.(interface {
			Declaration() *genai.FunctionDeclaration
		}).Declaration()
		encoded, err := json.Marshal(declaration.ParametersJsonSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Properties map[string]struct {
				Description string   `json:"description"`
				Title       string   `json:"title"`
				Enum        []string `json:"enum"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(encoded, &schema); err != nil {
			t.Fatal(err)
		}
		query := schema.Properties["query"]
		if query.Description != strings.Repeat("x", 200) || query.Title != "beforeafter" || strings.Join(query.Enum, ",") != "one,two" {
			t.Fatalf("ADK schema = %s", encoded)
		}
	}
	if !found {
		t.Fatal("registered MCP tool missing from ADK")
	}
	after, _ := json.Marshal(registered.Parameters())
	if string(before) != string(after) {
		t.Fatal("ADK mutated authoritative MCP schema")
	}
}
