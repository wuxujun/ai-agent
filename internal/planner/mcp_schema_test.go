package planner

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/wuxujun/ai-agent/internal/config"
	llmcore "github.com/wuxujun/ai-agent/internal/llm"
	"github.com/wuxujun/ai-agent/internal/mcptest"
	"github.com/wuxujun/ai-agent/internal/tools"
)

func TestRegisteredMCPSchemaReachesAllPlannerConsumers(t *testing.T) {
	server := mcptest.NewServer(mcptest.Tool("lookup", mcptest.AnnotatedProperties()))
	defer server.Close()
	const action = "mcp_planner_schema_lookup"
	manager, summary, err := tools.RegisterMCPTools(t.Context(), []config.MCPServerConfig{{Name: "planner_schema", URL: server.URL, AllowPrivateNetwork: true}}, tools.DefaultRegistry)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close(context.Background())
	defer tools.Unregister(action)
	if summary.ToolsRegistered != 1 {
		t.Fatalf("summary = %+v", summary)
	}
	registered, _ := tools.Get(action)
	before, _ := json.Marshal(registered.Parameters())
	assertClean := func(t *testing.T, properties map[string]any) {
		t.Helper()
		query := properties["query"].(map[string]any)
		if query["description"] != strings.Repeat("x", 200) || query["title"] != "beforeafter" || !reflect.DeepEqual(query["enum"], []any{"one", "two"}) {
			t.Fatalf("unclean schema = %+v", query)
		}
	}
	for _, tc := range []struct {
		name   string
		schema func() map[string]any
	}{{"main", PlannerDecisionSchema}, {"openai", PlannerDecisionOpenAISchema}} {
		t.Run(tc.name, func(t *testing.T) {
			variant := openAIActionVariant(t, tc.schema(), action)
			assertClean(t, variant["properties"].(map[string]any)["parameters"].(map[string]any)["properties"].(map[string]any))
		})
	}
	t.Run("gemini", func(t *testing.T) {
		query := genaiVariantForAction(t, PlannerDecisionGenAISchema(), action).Properties["parameters"].Properties["query"]
		if query.Description != strings.Repeat("x", 200) || len(query.Enum) != 0 {
			t.Fatalf("Gemini schema = %+v", query)
		}
	})
	t.Run("argument repair", func(t *testing.T) {
		caller := &argumentRepairCaller{parameters: map[string]any{"query": "one"}}
		ctx := llmcore.WithRuntime(t.Context(), llmcore.NewRuntime(caller, nil))
		_, _, err := NewLLMToolArgumentRepairer(config.LLMSceneToolArgumentRepair).Repair(ctx, "lookup", action, nil, errors.New("query missing"))
		if err != nil {
			t.Fatal(err)
		}
		assertClean(t, caller.schema["properties"].(map[string]any)["parameters"].(map[string]any)["properties"].(map[string]any))
		if strings.Contains(caller.prompt, strings.Repeat("x", 201)) || !strings.Contains(caller.prompt, strings.Repeat("x", 200)) || strings.Contains(caller.prompt, `\u0000`) {
			t.Fatal("repair prompt did not use cleaned schema")
		}
	})
	after, _ := json.Marshal(registered.Parameters())
	if string(before) != string(after) {
		t.Fatal("planner consumers mutated authoritative MCP schema")
	}
}
