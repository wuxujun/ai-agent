package api_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/store"
)

func postTask(t *testing.T, r http.Handler, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(body))
	req.Header.Set("X-API-Key", key)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// A-1: with several tenants, a tenant without workspace_root must not be able
// to pick an arbitrary workspace (e.g. another tenant's project).
func TestCreateTaskMultiTenantRequiresWorkspaceRoot(t *testing.T) {
	t.Cleanup(config.OverrideForTesting(func(cfg *config.Config) {
		cfg.API.Auth.Mode = "api_key"
		cfg.API.APIKey = ""
		cfg.API.Auth.RequireTenantWorkspaceRoot = false
		cfg.API.Tenants = map[string]config.APITenantConfig{
			"tenant-a": {APIKey: "key-a", WorkspaceRoot: "./testdata"},
			"tenant-b": {APIKey: "key-b"},
		}
	}))
	r := setupTestRouter(t, store.NewMemoryStore(), nil)
	if w := postTask(t, r, "key-b", `{"goal":"x","workspace":"./testdata"}`); w.Code != http.StatusForbidden {
		t.Fatalf("tenant without workspace_root: %d %s", w.Code, w.Body.String())
	}
	if w := postTask(t, r, "key-a", `{"goal":"x","workspace":"./testdata"}`); w.Code != http.StatusCreated {
		t.Fatalf("tenant with workspace_root: %d %s", w.Code, w.Body.String())
	}
}

// A-2: caller IDs are format-checked and can be disabled for non-admins.
func TestCreateTaskClientIDValidation(t *testing.T) {
	t.Cleanup(config.OverrideForTesting(func(cfg *config.Config) {
		cfg.API.Auth.Mode = "api_key"
		cfg.API.APIKey = ""
		cfg.API.Auth.DisallowClientTaskID = false
		cfg.API.Tenants = map[string]config.APITenantConfig{
			"tenant-a": {APIKey: "key-a", WorkspaceRoot: "./testdata"},
		}
	}))
	r := setupTestRouter(t, store.NewMemoryStore(), nil)
	if w := postTask(t, r, "key-a", `{"id":"bad id/../x","goal":"x","workspace":"./testdata"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("malformed id accepted: %d %s", w.Code, w.Body.String())
	}
	if w := postTask(t, r, "key-a", `{"id":"ok-id_1","goal":"x","workspace":"./testdata"}`); w.Code != http.StatusCreated {
		t.Fatalf("valid id rejected: %d %s", w.Code, w.Body.String())
	}
}

func TestCreateTaskDisallowClientTaskID(t *testing.T) {
	t.Cleanup(config.OverrideForTesting(func(cfg *config.Config) {
		cfg.API.Auth.Mode = "api_key"
		cfg.API.APIKey = ""
		cfg.API.Auth.DisallowClientTaskID = true
		cfg.API.Tenants = map[string]config.APITenantConfig{
			"tenant-a": {APIKey: "key-a", WorkspaceRoot: "./testdata"},
			"admin":    {APIKey: "key-admin", Admin: true},
		}
	}))
	r := setupTestRouter(t, store.NewMemoryStore(), nil)
	if w := postTask(t, r, "key-a", `{"id":"chosen","goal":"x","workspace":"./testdata"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("non-admin custom id accepted: %d %s", w.Code, w.Body.String())
	}
	if w := postTask(t, r, "key-a", `{"goal":"x","workspace":"./testdata"}`); w.Code != http.StatusCreated {
		t.Fatalf("generated id rejected: %d %s", w.Code, w.Body.String())
	}
	if w := postTask(t, r, "key-admin", `{"id":"admin-chosen","goal":"x","workspace":"./testdata"}`); w.Code != http.StatusCreated {
		t.Fatalf("admin custom id rejected: %d %s", w.Code, w.Body.String())
	}
}
