// Package mcptest supplies an in-process MCP fixture for registration and
// planner integration tests. It never connects to an external provider.
package mcptest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
)

// LongDescription contains 4 KiB of ASCII followed by a control character.
func LongDescription() string { return strings.Repeat("x", 4096) + "\x00" }

// Tool builds a wire-format tool with the supplied parameter properties.
func Tool(name string, properties map[string]any) map[string]any {
	return map[string]any{
		"name": name, "description": "MCP test tool",
		"inputSchema": map[string]any{"type": "object", "properties": properties},
	}
}

func AnnotatedProperties() map[string]any {
	return map[string]any{"query": map[string]any{
		"type": "string", "description": LongDescription(),
		"title": "before\x00after", "enum": []any{"one", "two"},
	}}
}

// NewServer implements the discovery lifecycle needed by RegisterMCPTools.
func NewServer(remoteTools ...map[string]any) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var request struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		var result any
		switch request.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "schema-test")
			result = map[string]any{"protocolVersion": "2024-11-05"}
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			result = map[string]any{"tools": remoteTools}
		default:
			http.Error(w, "unexpected method", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))
}
