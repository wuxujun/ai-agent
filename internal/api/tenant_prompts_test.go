package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/orchestrator"
	"github.com/wuxujun/ai-agent/internal/store"
)

func TestTenantPromptManagementLifecycle(t *testing.T) {
	const planner = "teams/wiki/planner"
	const writer = "teams/wiki/writer"
	var mu sync.Mutex
	failWriter := true
	copies := make(map[string]bool)
	requests := 0
	langfuse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests++
		query := r.URL.Query()
		if r.Method == http.MethodPost {
			var body struct{ Name, Prompt string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || copies[body.Name] {
				t.Errorf("duplicate or invalid initialization: %s", body.Name)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			copies[body.Name] = true
			_ = json.NewEncoder(w).Encode(map[string]any{"name": body.Name, "prompt": body.Prompt, "version": 1, "labels": []string{"production"}})
			return
		}
		if r.URL.Path == "/api/public/v2/prompts" {
			name := query.Get("name")
			data := []map[string]any{{"name": "tenants/other/" + planner, "versions": []int{99}, "labels": []string{"other"}}}
			if copies[name] {
				data = append(data, map[string]any{"name": name, "versions": []int{1, 2}, "labels": []string{"production", "latest"}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "meta": map[string]int{"totalPages": 1}})
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/api/public/v2/prompts/")
		if failWriter && name == "tenants/tenant-a/"+writer {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if strings.HasPrefix(name, "tenants/") && !copies[name] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if query.Get("resolve") == "false" {
			if !strings.Contains(r.URL.RawPath, "%2F") {
				t.Error("Langfuse prompt name was not escaped as one path parameter")
			}
			if query.Get("version") == "1" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name": name, "version": 1, "labels": []string{"production"},
					"type": "chat", "prompt": []map[string]string{
						{"type": "placeholder", "name": "prior_messages"},
						{"type": "message", "role": "user", "content": "Historical message"},
					},
				})
				return
			}
			if query.Get("label") != "latest" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"name": name, "version": 2, "labels": []string{"latest"}, "type": "text", "prompt": "Raw @@reference@@"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"name": name, "version": 1, "labels": []string{"production"}, "prompt": "Seed"})
	}))
	t.Cleanup(langfuse.Close)
	t.Cleanup(config.OverrideForTesting(func(cfg *config.Config) {
		cfg.API.Auth.Mode = "api_key"
		cfg.API.APIKey = "system-key"
		cfg.API.Tenants = map[string]config.APITenantConfig{
			"tenant-a": {APIKey: "key-a", AllowedMultiAgentTeams: []string{"wiki"}},
			"tenant-b": {APIKey: "key-b", AllowedMultiAgentTeams: []string{"software"}},
			"tenant-c": {APIKey: "key-c", AllowedMultiAgentTeams: []string{"nonexistent-team"}},
		}
		cfg.Langfuse = config.LangfuseConfig{
			Enabled: true, Host: langfuse.URL, PublicKey: "lc-public", SecretKey: "lc-secret", AllowPrivateNetwork: true,
		}
	}))
	path := filepath.Join(t.TempDir(), "agent.db")
	st, err := store.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	router := setupTestRouter(t, st, &orchestrator.Engine{})
	call := func(method, key, path string, want int, fragments ...string) string {
		t.Helper()
		request := httptest.NewRequest(method, "/api/tenant/"+path, nil)
		request.Header.Set("X-API-Key", key)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		body := response.Body.String()
		if response.Code != want || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, response.Code, want, body)
		}
		for _, fragment := range fragments {
			if !strings.Contains(body, fragment) {
				t.Fatalf("%s missing %s: %s", path, fragment, body)
			}
		}
		return body
	}
	detail := "prompts/detail?name=" + url.QueryEscape(planner)
	call("GET", "key-a", "prompt/status", 200, `"state":"not_initialized"`)
	call("GET", "key-a", detail, 403, "prompt_management_not_initialized")
	call("POST", "key-c", "prompt/init", 200, `"processed":0`)
	call("GET", "key-c", "prompt/status", 200, `"state":"no_team_prompts"`)
	call("POST", "key-a", "prompt/init", 502, `"processed":1`)
	call("GET", "key-a", "prompt/status", 200, `"enabled":false`)
	mu.Lock()
	failWriter = false
	mu.Unlock()
	call("POST", "key-a", "prompt/init", 200, `"processed":2`, `"existing":1`, `"created":1`)

	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	router = setupTestRouter(t, reopened, &orchestrator.Engine{})
	call("GET", "key-a", "prompt/status", 200, `"state":"enabled"`, `"initialized_at"`, `"processed":2`)
	call("GET", "key-b", "prompts", 403, "prompt_management_not_initialized")
	list := call("GET", "key-a", "prompts?team=wiki&q=planner&limit=1", 200, planner, `"latest_version":2`, `"total":1`)
	if strings.Contains(list, "tenants/") || strings.Contains(list, "other") {
		t.Fatalf("list exposed an upstream namespace: %s", list)
	}
	call("GET", "key-a", detail, 200, `"versions":[2,1]`, "Raw @@reference@@", `"label":"production"`)
	call("GET", "key-a", detail+"&version=1", 200, `"type":"chat"`, "Historical message", "prior_messages")
	call("GET", "key-a", detail+"&version=", 400)
	call("GET", "key-a", detail+"&version=99", 404)
	mu.Lock()
	before := requests
	mu.Unlock()
	call("GET", "key-a", "prompts/detail?name="+url.QueryEscape("tenants/other/"+planner), 404)
	call("GET", "key-a", "prompts/detail?name=teams%2Fsoftware%2Fplanner", 404)
	mu.Lock()
	after := requests
	mu.Unlock()
	if before != after {
		t.Fatal("denied requests reached Langfuse")
	}
	mu.Lock()
	failWriter = true
	mu.Unlock()
	call("POST", "key-a", "prompt/init", 502, `"processed":1`)
	call("GET", "key-a", "prompt/status", 200, `"enabled":true`)

	restore := config.OverrideForTesting(func(cfg *config.Config) { cfg.Langfuse.SecretKey = "rotated-secret" })
	call("GET", "key-a", "prompt/status", 200, `"enabled":true`)
	restore()
	restore = config.OverrideForTesting(func(cfg *config.Config) { cfg.Langfuse.PublicKey = "new-project-key" })
	call("GET", "key-a", "prompt/status", 200, `"state":"not_initialized"`)
	restore()
	t.Cleanup(config.OverrideForTesting(func(cfg *config.Config) {
		cfg.API.Tenants = map[string]config.APITenantConfig{
			"tenant-a": {APIKey: "key-a", AllowedMultiAgentTeams: []string{"software"}},
		}
	}))
	call("GET", "key-a", detail, 404)
	call("GET", "key-a", "prompts?limit=1", 200, `"missing":true`)
}
