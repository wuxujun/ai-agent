package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/store"
	"github.com/wuxujun/ai-agent/internal/wiki"
)

func TestWikiPrincipalStrictSpacePolicy(t *testing.T) {
	for _, strict := range []bool{false, true} {
		cfg := &config.Config{}
		cfg.API.Auth.RequireTenantWikiSpace = strict
		cfg.Wiki.DefaultSpace = "shared"
		cfg.API.Tenants = map[string]config.APITenantConfig{"known": {}, "mapped": {WikiSpace: "private"}}
		for _, id := range []string{"known", "unknown", "default", "", "mapped"} {
			space, ok := wikiSpaceForPrincipal(cfg, Principal{TenantID: id})
			denied := strict && (id == "known" || id == "unknown")
			if ok == denied {
				t.Fatalf("strict=%v tenant=%q space=%q allowed=%v", strict, id, space, ok)
			}
			if !denied {
				want := "shared"
				if id == "mapped" {
					want = "private"
				}
				if space != want {
					t.Fatalf("tenant=%q space=%q want=%q", id, space, want)
				}
			}
		}
		cfg.Wiki.DefaultSpace = ""
		for _, id := range []string{"default", ""} {
			if space, ok := wikiSpaceForPrincipal(cfg, Principal{TenantID: id}); !ok || space != "local" {
				t.Fatalf("default compatibility: space=%q allowed=%v", space, ok)
			}
		}
	}
}

func TestGetWikiPageStrictOrdinaryAndBrainAuthorization(t *testing.T) {
	t.Cleanup(config.OverrideForTesting(func(c *config.Config) {
		c.API.Auth.Mode = "api_key"
		c.API.Auth.RequireTenantWikiSpace = true
		c.API.APIKey = ""
		c.Wiki.DefaultSpace = "shared"
		c.Brain.Enabled = true
		c.API.Tenants = map[string]config.APITenantConfig{
			"brain-only": {APIKey: "brain-only-key", BrainProjects: map[string]config.BrainProjectConfig{"atlas": {WikiSpace: "brain-atlas"}}},
			"mapped":     {APIKey: "mapped-key", WikiSpace: "private"},
		}
	}))
	gin.SetMode(gin.TestMode)
	t.Cleanup(EnableTestPrincipal())
	router := gin.New()
	h := RegisterRoutes(router, store.NewMemoryStore(), nil, nil)
	ordinary := &fakeWikiPageRuntime{document: wiki.Document{Content: "ordinary"}}
	brain := &fakeBrainPageReader{}
	h.SetWikiReadinessChecker(ordinary)
	h.SetBrainPageReader(brain)
	for _, tc := range []struct {
		key, path string
		status    int
	}{
		{"brain-only-key", "/api/wiki/pages/shared/page", http.StatusForbidden},
		{"brain-only-key", "/api/wiki/pages/brain-atlas/page?brain_project_id=atlas&brain_snapshot_id=snap", http.StatusOK},
		{"brain-only-key", "/api/wiki/pages/brain-other/page?brain_snapshot_id=snap", http.StatusForbidden},
		{"mapped-key", "/api/wiki/pages/private/page", http.StatusOK},
		{"mapped-key", "/api/wiki/pages/shared/page", http.StatusForbidden},
	} {
		request := httptest.NewRequest(http.MethodGet, tc.path, nil)
		request.Header.Set("X-API-Key", tc.key)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != tc.status {
			t.Fatalf("%s status=%d body=%s", tc.path, response.Code, response.Body.String())
		}
	}
	if ordinary.reads != 1 || brain.reads != 1 {
		t.Fatalf("ordinary=%d Brain=%d", ordinary.reads, brain.reads)
	}
}
