package tools

import (
	"testing"

	"github.com/wuxujun/ai-agent/internal/types"
)

func TestMCPSchemaIsOpen(t *testing.T) {
	for name, tc := range map[string]struct {
		schema map[string]any
		want   bool
	}{
		"closed":           {map[string]any{"properties": map[string]any{"q": map[string]any{}}}, false},
		"no properties":    {map[string]any{"type": "object"}, true},
		"oneOf":            {map[string]any{"properties": map[string]any{"q": map[string]any{}}, "oneOf": []any{}}, true},
		"additional true":  {map[string]any{"properties": map[string]any{"q": map[string]any{}}, "additionalProperties": true}, true},
		"additional false": {map[string]any{"properties": map[string]any{"q": map[string]any{}}, "additionalProperties": false}, false},
	} {
		if got := mcpSchemaIsOpen(tc.schema); got != tc.want {
			t.Errorf("%s: open=%v want %v", name, got, tc.want)
		}
	}
}

func TestMCPParallelRequiresReadOnly(t *testing.T) {
	for _, tc := range []struct {
		risk     types.RiskLevel
		readOnly bool
		want     bool
	}{
		{types.RiskLevelLow, true, true},
		{types.RiskLevelLow, false, false},
		{types.RiskLevelHigh, true, false},
	} {
		tool := &mcpRemoteTool{localName: "x", risk: tc.risk, readOnly: tc.readOnly}
		if got := IsParallelSafe(tool); got != tc.want {
			t.Errorf("risk=%s read_only=%v parallel=%v want %v", tc.risk, tc.readOnly, got, tc.want)
		}
	}
	if IsParallelSafe(nil) {
		t.Error("nil tool must not be parallel-safe")
	}
}

func TestMCPParametersDeepCopy(t *testing.T) {
	tool := &mcpRemoteTool{properties: map[string]any{"q": map[string]any{"type": "string"}}}
	tool.Parameters()["q"].(map[string]any)["type"] = "number"
	if tool.properties["q"].(map[string]any)["type"] != "string" {
		t.Fatal("Parameters() leaked a mutable nested schema")
	}
}
