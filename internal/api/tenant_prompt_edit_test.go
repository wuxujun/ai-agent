package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/orchestrator"
	"github.com/wuxujun/ai-agent/internal/store"
)

func TestTenantPromptEditCreatesVersionAndProtectsTenantScope(t *testing.T) {
	const planner = "teams/wiki/planner"
	const writer = "teams/wiki/writer"
	const tenantPrefix = "tenants/tenant-a/"
	type remotePrompt struct {
		Name    string          `json:"name"`
		Type    string          `json:"type"`
		Prompt  json.RawMessage `json:"prompt"`
		Labels  []string        `json:"labels"`
		Config  json.RawMessage `json:"config"`
		Version int             `json:"version"`
	}
	makePrompt := func(name, kind, body string) remotePrompt {
		return remotePrompt{
			Name: tenantPrefix + name, Type: kind, Version: 1, Prompt: json.RawMessage(body),
			Labels: []string{"latest", "production"}, Config: json.RawMessage(`{"model":"fixture"}`),
		}
	}
	history := map[string][]remotePrompt{
		tenantPrefix + planner: {makePrompt(planner, "text", `"original body"`)},
		tenantPrefix + writer: {makePrompt(writer, "chat",
			`[{"role":"system","content":"system instructions"},{"type":"placeholder","name":"history"},{"type":"message","role":"user","content":""}]`)},
	}
	var mu sync.Mutex
	var writes int
	langfuse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		const collection = "/api/public/v2/prompts"
		switch {
		case r.Method == http.MethodPost && r.URL.Path == collection:
			var input remotePrompt
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error("invalid create request")
				w.WriteHeader(400)
				return
			}
			versions := history[input.Name]
			if len(versions) == 0 || input.Type != versions[0].Type || input.Labels == nil ||
				len(input.Labels) != 0 || string(input.Config) != string(versions[0].Config) {
				t.Errorf("create request changed the prompt scope, type, config or deployment labels")
				w.WriteHeader(400)
				return
			}
			for i := range versions {
				versions[i].Labels = slices.DeleteFunc(versions[i].Labels, func(label string) bool { return label == "latest" })
			}
			input.Version = len(versions) + 1
			input.Labels = []string{"latest"}
			history[input.Name] = append(versions, input)
			writes++
			w.WriteHeader(201)
			_ = json.NewEncoder(w).Encode(input)
		case r.Method == http.MethodGet && r.URL.Path == collection:
			name := r.URL.Query().Get("name")
			versions := make([]int, len(history[name]))
			for i := range versions {
				versions[i] = i + 1
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"name": name, "versions": versions}}})
		case r.Method == http.MethodGet:
			name := strings.TrimPrefix(r.URL.Path, collection+"/")
			versions := history[name]
			version := len(versions)
			if value := r.URL.Query().Get("version"); value != "" {
				version, _ = strconv.Atoi(value)
			}
			if version < 1 || version > len(versions) {
				w.WriteHeader(404)
				return
			}
			_ = json.NewEncoder(w).Encode(versions[version-1])
		default:
			w.WriteHeader(405)
		}
	}))
	t.Cleanup(langfuse.Close)
	t.Cleanup(config.OverrideForTesting(func(cfg *config.Config) {
		cfg.API.Auth.Mode = "api_key"
		cfg.API.APIKey = "system-key"
		cfg.API.Tenants = map[string]config.APITenantConfig{
			"tenant-a": {APIKey: "key-a", AllowedMultiAgentTeams: []string{"wiki"}},
			"tenant-b": {APIKey: "key-b", AllowedMultiAgentTeams: []string{"wiki"}},
		}
		cfg.Langfuse = config.LangfuseConfig{
			Enabled: true, Host: langfuse.URL, PublicKey: "edit-public", SecretKey: "edit-secret", AllowPrivateNetwork: true,
		}
	}))
	st := store.NewMemoryStore()
	t.Cleanup(func() { _ = st.Close() })
	router := setupTestRouter(t, st, &orchestrator.Engine{})
	call := func(method, key, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, "/api/tenant/"+path, strings.NewReader(body))
		request.Header.Set("X-API-Key", key)
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}
	expect := func(response *httptest.ResponseRecorder, status int, fragments ...string) {
		t.Helper()
		if response.Code != status {
			t.Fatalf("status=%d, want %d: %s", response.Code, status, response.Body.String())
		}
		for _, fragment := range fragments {
			if !strings.Contains(response.Body.String(), fragment) {
				t.Fatalf("missing %q in %s", fragment, response.Body.String())
			}
		}
	}
	detail := func(name string) string { return "prompts/detail?name=" + url.QueryEscape(name) }
	update := `{"base_version":1,"prompt":"edited body"}`
	expect(call("PATCH", "key-a", detail(planner), update), 403, "prompt_management_not_initialized")
	expect(call("POST", "key-a", "prompt/init", "{}"), 200, `"existing":2`)
	expect(call("PATCH", "key-b", detail(planner), update), 403)
	expect(call("PATCH", "key-a", detail("tenants/tenant-b/"+planner), update), 404)
	expect(call("PATCH", "key-a", detail(planner), `{"base_version":1,"prompt":"hello","labels":["production"]}`), 400)
	expect(call("PATCH", "key-a", detail(planner), `{"base_version":1,"prompt":"  "}`), 422, "prompt_empty_body")
	expect(call("PATCH", "key-a", detail(planner),
		`{"base_version":1,"prompt":"@@@langfusePrompt:name=tenants/tenant-b/secret|version=1@@@"}`), 422, "prompt_reference_edit")
	expect(call("PATCH", "key-a", detail(planner), `{"base_version":1,"prompt":"original body"}`), 200, `"created":false`)

	// Both edits use v1. The shared management lease allows exactly one write.
	results := make(chan int, 2)
	for _, edit := range []string{update, `{"base_version":1,"prompt":"different draft"}`} {
		go func() { results <- call("PATCH", "key-a", detail(planner), edit).Code }()
	}
	codes := []int{<-results, <-results}
	slices.Sort(codes)
	if !slices.Equal(codes, []int{201, 409}) {
		t.Fatalf("concurrent edit statuses: %v", codes)
	}
	expect(call("PATCH", "key-a", detail(planner), update), 409, "prompt_version_conflict")
	expect(call("GET", "key-a", detail(planner)+"&version=1", ""), 200, "original body", `"labels":["production"]`)
	expect(call("GET", "key-a", detail(planner), ""), 200, `"version":2`, `"labels":["latest"]`)
	expect(call("PATCH", "key-a", detail(writer), `{"base_version":1,"prompt":["only one message"]}`), 400)
	expect(call("PATCH", "key-a", detail(writer), `{"base_version":1,"prompt":["updated system","updated user"]}`), 201,
		`"version":2`, `"type":"placeholder"`, `"name":"history"`, `"role":"system"`, "updated system", `"role":"user"`, "updated user")

	mu.Lock()
	defer mu.Unlock()
	if writes != 2 {
		t.Fatalf("Langfuse create requests = %d, want 2", writes)
	}
}
