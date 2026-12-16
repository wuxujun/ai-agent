package mcpclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// fakeMCP echoes JSON-RPC ids and lets a test inject a one-off 404.
func fakeMCP(t *testing.T, callBody string, expireOnce *bool, inits *int) roundTripFunc {
	var mu sync.Mutex
	return func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodDelete {
			return response(http.StatusNoContent, "", nil), nil
		}
		var payload map[string]any
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Fatalf("decode: %v", err)
		}
		method, _ := payload["method"].(string)
		id, _ := json.Marshal(payload["id"])
		mu.Lock()
		defer mu.Unlock()
		switch method {
		case "initialize":
			*inits++
			return response(http.StatusOK, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2024-11-05"}}`, id),
				map[string]string{"Mcp-Session-Id": fmt.Sprintf("s%d", *inits)}), nil
		case "notifications/initialized":
			return response(http.StatusAccepted, "", nil), nil
		case "tools/call":
			if *expireOnce {
				*expireOnce = false
				return response(http.StatusNotFound, "session not found", nil), nil
			}
			return response(http.StatusOK, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, id, callBody), nil), nil
		}
		t.Fatalf("unexpected method %q", method)
		return nil, nil
	}
}

func TestCallToolReinitializesAfterSessionExpiry(t *testing.T) {
	expire, inits := true, 0
	client, err := NewWithHTTPClient(Config{Name: "t", URL: "https://mcp.test/mcp"},
		&http.Client{Transport: fakeMCP(t, `{"content":[{"type":"text","text":"ok"}]}`, &expire, &inits)})
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.CallTool(context.Background(), "lookup", map[string]any{})
	if err != nil {
		t.Fatalf("CallTool after expiry: %v", err)
	}
	if result.Text != "ok" || inits != 2 {
		t.Fatalf("text=%q initialize calls=%d, want ok/2", result.Text, inits)
	}
}

func TestCallToolOmitsBinaryContent(t *testing.T) {
	expire, inits := false, 0
	payload := strings.Repeat("A", 10000)
	client, _ := NewWithHTTPClient(Config{Name: "t", URL: "https://mcp.test/mcp"},
		&http.Client{Transport: fakeMCP(t, `{"content":[{"type":"image","data":"`+payload+`","mimeType":"image/png"}]}`, &expire, &inits)})
	result, err := client.CallTool(context.Background(), "shot", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(result.Text, payload) || !strings.Contains(result.Text, "image content omitted") {
		t.Fatalf("binary payload leaked into text: %.80q", result.Text)
	}
}
