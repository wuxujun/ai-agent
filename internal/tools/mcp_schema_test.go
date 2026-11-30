package tools

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/mcptest"
)

func nestedMCPSchema(depth int) map[string]any {
	schema := map[string]any{"type": "string", "description": "leaf"}
	for range depth {
		schema = map[string]any{"type": "object", "properties": map[string]any{"child": schema}}
	}
	return schema
}

func TestSanitizeMCPSchemaCopiesAnnotationsAndPreservesValues(t *testing.T) {
	literal := "keep\x00\nvalue"
	property := map[string]any{"type": "string", "enum": []any{literal}, "const": literal}
	for _, key := range []string{"description", "title", "default", "$comment"} {
		property[key] = "\x00\n" + strings.Repeat("中", 2048)
	}
	property["examples"] = []any{strings.Repeat("中", 2048) + "\x00"}
	source := map[string]any{"type": "object", "properties": map[string]any{"query": property}}
	cleaned, err := sanitizeMCPSchema(source)
	if err != nil {
		t.Fatal(err)
	}
	got := cleaned["properties"].(map[string]any)["query"].(map[string]any)
	for _, key := range []string{"description", "title", "default", "$comment"} {
		if got[key] != strings.Repeat("中", 200) {
			t.Fatalf("%s was not rune-truncated and cleaned", key)
		}
	}
	if got["examples"].([]any)[0] != strings.Repeat("中", 200) || got["const"] != literal || !reflect.DeepEqual(got["enum"], []any{literal}) {
		t.Fatalf("examples/literals = %#v", got)
	}
	got["enum"].([]any)[0] = "changed"
	got["description"] = "changed"
	if property["enum"].([]any)[0] != literal || property["description"] != "\x00\n"+strings.Repeat("中", 2048) {
		t.Fatal("sanitizing or mutating the copy changed the original schema")
	}
}

func TestSanitizeMCPSchemaLimits(t *testing.T) {
	properties := map[string]any{}
	for i := range 33 {
		properties[strings.Repeat("x", i+1)] = map[string]any{"type": "string"}
	}
	boundaryProperties := map[string]any{}
	for i := range 32 {
		boundaryProperties[strings.Repeat("x", i+1)] = map[string]any{"type": "string"}
	}
	for _, tc := range []struct {
		name   string
		schema map[string]any
		want   string
	}{
		{"depth four", nestedMCPSchema(4), ""},
		{"depth five", nestedMCPSchema(5), "depth"},
		{"properties", map[string]any{"properties": properties}, "properties"},
		{"properties boundary", map[string]any{"properties": boundaryProperties}, ""},
		{"cumulative properties", map[string]any{"properties": map[string]any{"nested": map[string]any{"properties": boundaryProperties}}}, "properties"},
		{"enum count", map[string]any{"enum": make([]any, 33)}, "enum"},
		{"enum boundary", map[string]any{"enum": make([]any, 32)}, ""},
		{"enum long", map[string]any{"enum": []any{strings.Repeat("中", 201)}}, "enum"},
		{"const long", map[string]any{"const": strings.Repeat("中", 201)}, "const"},
		{"const array", map[string]any{"const": make([]any, 33)}, "const"},
		{"literal boundary", map[string]any{"const": strings.Repeat("中", 200)}, ""},
		{"nested arrays", map[string]any{"anyOf": []any{[]any{map[string]any{}}}}, "entries"},
		{"items depth", map[string]any{"items": nestedMCPSchema(4)}, "depth"},
		{"composition depth", map[string]any{"anyOf": []any{nestedMCPSchema(4)}}, "depth"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := sanitizeMCPSchema(tc.schema)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestSanitizeMCPSchemaNestedAnnotations(t *testing.T) {
	for _, keyword := range []string{"items", "additionalProperties", "contentSchema", "anyOf", "$defs", "dependencies"} {
		t.Run(keyword, func(t *testing.T) {
			leaf := map[string]any{"type": "string", "description": "before\x00after"}
			var value any = leaf
			if keyword == "anyOf" {
				value = []any{leaf}
			} else if keyword == "$defs" || keyword == "dependencies" {
				value = map[string]any{"query": leaf}
			}
			cleaned, err := sanitizeMCPSchema(map[string]any{keyword: value})
			if err != nil {
				t.Fatal(err)
			}
			got := cleaned[keyword]
			if keyword == "anyOf" {
				got = got.([]any)[0]
			} else if keyword == "$defs" || keyword == "dependencies" {
				got = got.(map[string]any)["query"]
			}
			if got.(map[string]any)["description"] != "beforeafter" || leaf["description"] != "before\x00after" {
				t.Fatal("nested annotation was not cleaned independently of the original")
			}
		})
	}
}

func TestRegisterMCPToolsSanitizesAndIsolatesInvalidSchemas(t *testing.T) {
	for _, required := range []bool{false, true} {
		t.Run(map[bool]string{false: "optional", true: "required"}[required], func(t *testing.T) {
			deep := mcptest.Tool("deep", nil)
			deep["inputSchema"] = nestedMCPSchema(5)
			badEnum := mcptest.Tool("enum", map[string]any{"query": map[string]any{"type": "string", "enum": make([]any, 33)}})
			server := mcptest.NewServer(deep, badEnum, mcptest.Tool("good", mcptest.AnnotatedProperties()))
			defer server.Close()
			registry := NewRegistry()
			manager, summary, err := RegisterMCPTools(t.Context(), []config.MCPServerConfig{{Name: "schema", URL: server.URL, AllowPrivateNetwork: true, Required: required}}, registry)
			defer manager.Close(context.Background())
			if (err != nil) != required || (required && !strings.Contains(err.Error(), "required MCP server")) {
				t.Fatalf("required=%v error=%v", required, err)
			}
			failure := summary.Failures["schema"]
			if !strings.Contains(failure, "mcp_schema_deep") || !strings.Contains(failure, "depth") || !strings.Contains(failure, "mcp_schema_enum") || !strings.Contains(failure, "32") {
				t.Fatalf("failure = %q", failure)
			}
			if summary.ToolsRegistered != 1 || len(registry.Names()) != 1 {
				t.Fatalf("summary=%+v tools=%v", summary, registry.Names())
			}
			good, ok := registry.Get("mcp_schema_good")
			if !ok || good.Parameters()["query"].(map[string]any)["description"] != strings.Repeat("x", 200) {
				t.Fatal("healthy tool was not registered with truncated description")
			}
		})
	}
}
