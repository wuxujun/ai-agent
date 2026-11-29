package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/policy"
	"github.com/wuxujun/ai-agent/internal/store"
)

func TestCreateTaskRejectsProtectedWorkspace(t *testing.T) {
	workspace := "./testdata/protected-workspace"
	service := filepath.Join(workspace, "service-data")
	if err := policy.SetProtectedPaths([]string{service}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = policy.SetProtectedPaths(nil) })
	t.Cleanup(config.OverrideForTesting(func(cfg *config.Config) {
		cfg.API.Auth.Mode = "api_key"
		cfg.API.APIKey = "protected-fixture"
		cfg.API.Tenants = nil
	}))
	st := store.NewMemoryStore()
	router := setupTestRouter(t, st, nil)
	for i, root := range []string{workspace, service, filepath.Join(service, "child")} {
		body, _ := json.Marshal(map[string]any{"id": string(rune('a' + i)), "goal": "fixture", "workspace": root})
		request := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(string(body)))
		request.Header.Set("X-API-Key", "protected-fixture")
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code < 400 {
			t.Fatalf("accepted protected workspace: %s status=%d", root, response.Code)
		}
		if _, err := st.GetTask(t.Context(), string(rune('a'+i))); err == nil {
			t.Fatal("rejected task persisted")
		}
	}
}
