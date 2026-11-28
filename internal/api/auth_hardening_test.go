package api

import (
	"crypto/sha256"
	"github.com/gin-gonic/gin"
	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/orchestrator"
	"github.com/wuxujun/ai-agent/internal/store"
	"github.com/wuxujun/ai-agent/internal/types"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAuthTestModeFailsClosed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Cleanup(config.OverrideForTesting(func(c *config.Config) { c.API.APIKey = ""; c.API.Tenants = nil; c.API.Auth.Mode = "api_key" }))
	r := gin.New()
	r.Use(AuthMiddleware())
	r.GET("/", func(c *gin.Context) { c.Status(200) })
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != 503 {
		t.Fatalf("status=%d, want 503", w.Code)
	}
}

func TestApprovalMalformedJSONRemainsPending(t *testing.T) {
	installSelfApprovalIdentity(t, false)
	st := store.NewMemoryStore()
	task := &types.Task{ID: "malformed-approval", TenantID: "project_a", Status: types.StatusAwaitingApproval}
	if err := st.CreateTask(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	id, ch := orchestrator.RegisterApproval(task.ID, &types.ApprovalRequest{TaskID: task.ID, Action: "write_file", RiskLevel: types.RiskLevelHigh})
	defer orchestrator.ResolveApprovalByID(id, types.ApprovalResult{Approved: false})
	r := gin.New()
	RegisterRoutes(r, st, nil, nil)
	for _, body := range []string{"{", " ", `{"approval_id":123}`, `{} {}`, `null`} {
		w := selfApprovalRequest(r, "POST", "/api/tasks/"+task.ID+"/approve", "reviewer-token", body)
		if w.Code != 400 {
			t.Fatalf("body=%q status=%d", body, w.Code)
		}
		select {
		case <-ch:
			t.Fatal("malformed request resolved approval")
		default:
		}
		if len(orchestrator.ListPendingApprovals(task.ID)) != 1 {
			t.Fatal("approval no longer pending")
		}
	}
}

func TestIntrospectionNegativeCache(t *testing.T) {
	cfg := testIntrospectionConfig()
	cfg.CacheTTLSeconds = 0
	var calls atomic.Int32
	installTestIntrospector(t, cfg, &calls, func(*http.Request) (int, string) { return 200, `{"data":{"active":false}}` })
	v := introspectorFor(cfg)
	for i := 0; i < 2; i++ {
		if _, err := v.verify(t.Context(), "invalid"); err == nil {
			t.Fatal("accepted invalid token")
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("calls=%d, want 1", calls.Load())
	}
}

func TestAuthFailureRateLimitSharedWithConsole(t *testing.T) {
	cfg := testIntrospectionConfig()
	t.Cleanup(config.OverrideForTesting(func(c *config.Config) {
		c.API.APIKey = ""
		c.API.Auth = config.APIAuthConfig{Mode: "introspection", Introspection: cfg}
	}))
	var calls atomic.Int32
	installTestIntrospector(t, cfg, &calls, func(*http.Request) (int, string) { return 200, `{"data":{"active":false}}` })
	r := gin.New()
	r.GET("/api/test", AuthMiddleware(), func(c *gin.Context) { c.Status(200) })
	r.POST("/console/session", createConsoleSession)
	for i := 0; i < 61; i++ {
		req := httptest.NewRequest("GET", "/api/test", nil)
		req.RemoteAddr = "198.51.100.179:1234"
		req.Header.Set("Authorization", "Bearer invalid")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		want := 401
		if i == 60 {
			want = 429
		}
		if w.Code != want {
			t.Fatalf("attempt=%d status=%d want=%d", i, w.Code, want)
		}
	}
	req := httptest.NewRequest("POST", "/console/session", strings.NewReader(`{"token":"other-invalid"}`))
	req.RemoteAddr = "198.51.100.179:1234"
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 429 {
		t.Fatalf("console status=%d", w.Code)
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls=%d", calls.Load())
	}
}

func TestConsoleTokenCookieDisabledByDefault(t *testing.T) {
	t.Cleanup(config.OverrideForTesting(func(c *config.Config) { c.API.Auth.Mode = "introspection" }))
	req := httptest.NewRequest("POST", "/console/session", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "UA_TOKEN", Value: "cookie-token"})
	r := gin.New()
	r.POST("/console/session", createConsoleSession)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 400 {
		t.Fatalf("status=%d, cookie should be ignored", w.Code)
	}
}

func TestIntrospectionNegativeCacheExpiryAndBound(t *testing.T) {
	cfg := testIntrospectionConfig()
	cfg.CacheTTLSeconds = 0
	var calls atomic.Int32
	installTestIntrospector(t, cfg, &calls, func(*http.Request) (int, string) { return 200, `{"data":{"active":false}}` })
	v := introspectorFor(cfg)
	_, _ = v.verify(t.Context(), "invalid")
	hash := sha256.Sum256([]byte("invalid"))
	v.mu.Lock()
	entry := v.cache[hash]
	entry.expires = time.Now().Add(-time.Second)
	v.cache[hash] = entry
	v.mu.Unlock()
	_, _ = v.verify(t.Context(), "invalid")
	if calls.Load() != 2 {
		t.Fatal("expired negative entry was reused")
	}
	for i := 0; i < maxIntrospectionCacheEntries+2; i++ {
		_, _ = v.verify(t.Context(), string(rune(i))+"invalid")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.cache) > maxIntrospectionCacheEntries {
		t.Fatalf("cache entries=%d", len(v.cache))
	}
}

func TestApprovalEmptyBodyStillResolvesUnique(t *testing.T) {
	for _, unknownLength := range []bool{false, true} {
		installSelfApprovalIdentity(t, false)
		st := store.NewMemoryStore()
		task := &types.Task{ID: "empty-body", TenantID: "project_a", Status: types.StatusAwaitingApproval}
		if err := st.CreateTask(t.Context(), task); err != nil {
			t.Fatal(err)
		}
		id, ch := orchestrator.RegisterApproval(task.ID, &types.ApprovalRequest{TaskID: task.ID, Action: "write_file", RiskLevel: types.RiskLevelHigh})
		r := gin.New()
		RegisterRoutes(r, st, nil, nil)
		req := httptest.NewRequest("POST", "/api/tasks/"+task.ID+"/approve", nil)
		if unknownLength {
			req = httptest.NewRequest("POST", "/api/tasks/"+task.ID+"/approve", strings.NewReader(""))
			req.ContentLength = -1
		}
		req.Header.Set("Authorization", "Bearer reviewer-token")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != 200 {
			orchestrator.ResolveApprovalByID(id, types.ApprovalResult{})
			t.Fatalf("empty body status=%d", w.Code)
		}
		select {
		case res := <-ch:
			if !res.Approved {
				t.Fatal("empty body rejected")
			}
		default:
			t.Fatal("approval not resolved")
		}
	}
}
