package api

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wuxujun/ai-agent/internal/config"
)

func TestCreateConsoleSession_UATokenCookie(t *testing.T) {
	t.Setenv("AI_AGENT_CONSOLE_SESSION_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x67}, 32)))
	introspection := testIntrospectionConfig()
	introspection.CacheTTLSeconds = 0
	t.Cleanup(config.OverrideForTesting(func(cfg *config.Config) {
		cfg.API.Console.TokenCookieName = "UA_TOKEN"
		cfg.API.Auth = config.APIAuthConfig{Mode: "introspection", Introspection: introspection}
		cfg.API.Tenants = map[string]config.APITenantConfig{"tenant-a": {}}
	}))
	installTestIntrospector(t, introspection, nil, func(req *http.Request) (int, string) {
		if req.Header.Get("Authorization") != "Bearer cookie-fixture-token" {
			return http.StatusUnauthorized, `{}`
		}
		return http.StatusOK, `{"iss":"https://issuer.example","data":{"active":true,"userid":"tenant-a","aud":"ai-agent","exp":` + expirationAfter(time.Hour) + `}}`
	})
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/console/session", createConsoleSession)
	for _, tc := range []struct {
		name, body, cookie, origin string
		want                       int
	}{
		{name: "cookie", body: `{}`, cookie: "cookie-fixture-token", want: http.StatusOK},
		{name: "empty body token", body: `{"token":" "}`, cookie: "cookie-fixture-token", want: http.StatusOK},
		{name: "encoded cookie", body: `{}`, cookie: "cookie-fixture%2Dtoken", want: http.StatusOK},
		{name: "manual takes precedence", body: `{"token":"cookie-fixture-token"}`, cookie: "invalid", want: http.StatusOK},
		{name: "invalid manual does not fall back", body: `{"token":"invalid"}`, cookie: "cookie-fixture-token", want: http.StatusUnauthorized},
		{name: "invalid cookie", body: `{}`, cookie: "invalid", want: http.StatusUnauthorized},
		{name: "missing cookie", body: `{}`, want: http.StatusBadRequest},
		{name: "empty cookie", body: `{}`, cookie: " ", want: http.StatusBadRequest},
		{name: "oversized cookie", body: `{}`, cookie: strings.Repeat("a", 2501), want: http.StatusBadRequest},
		{name: "foreign origin", body: `{}`, cookie: "cookie-fixture-token", origin: "https://foreign.invalid", want: http.StatusForbidden},
		{name: "malformed body", body: `{`, cookie: "cookie-fixture-token", want: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://example.test/console/session", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			if tc.cookie != "" {
				req.AddCookie(&http.Cookie{Name: "UA_TOKEN", Value: tc.cookie})
			}
			req.Header.Set("Origin", tc.origin)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, req)
			if response.Code != tc.want {
				t.Fatalf("status = %d, want %d", response.Code, tc.want)
			}
			if tc.want == http.StatusOK {
				cookies := response.Result().Cookies()
				if len(cookies) != 1 || cookies[0].Name != consoleCookieName || !cookies[0].HttpOnly {
					t.Fatal("expected encrypted HttpOnly console session")
				}
				check := httptest.NewRequest(http.MethodGet, "/", nil)
				check.AddCookie(cookies[0])
				ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
				ctx.Request = check
				session, err := readConsoleSession(ctx)
				if err != nil || session.Token != "cookie-fixture-token" || session.TenantID != "tenant-a" {
					t.Fatal("session did not retain the verified credential and tenant")
				}
			} else if len(response.Result().Cookies()) != 0 {
				t.Fatal("failed authentication created a session cookie")
			}
		})
	}
}

func TestConsoleSessionMiddleware_EncryptedCookieAndCSRF(t *testing.T) {
	t.Setenv("AI_AGENT_CONSOLE_SESSION_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x67}, 32)))
	encoded, err := encryptConsoleSession(consoleSession{
		Token: "bearer-secret-credential", TenantID: "tenant-a", CSRFToken: "csrf-fixture",
		ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(encoded, "bearer-secret-credential") {
		t.Fatal("session cookie contains plaintext credential")
	}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(ConsoleSessionMiddleware())
	router.POST("/api/write", func(c *gin.Context) { c.String(http.StatusOK, c.GetHeader("Authorization")) })
	request := func(origin, csrf string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://example.test/api/write", nil)
		req.AddCookie(&http.Cookie{Name: consoleCookieName, Value: encoded})
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if csrf != "" {
			req.Header.Set("X-Console-CSRF", csrf)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}
	if result := request("http://example.test", ""); result.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF status = %d", result.Code)
	}
	if result := request("https://attacker.test", "csrf-fixture"); result.Code != http.StatusForbidden {
		t.Fatalf("foreign origin status = %d", result.Code)
	}
	if result := request("http://example.test", "csrf-fixture"); result.Code != http.StatusOK || result.Body.String() != "Bearer bearer-secret-credential" {
		t.Fatalf("valid session = %d %q", result.Code, result.Body.String())
	}
}

func TestConsoleAssets_SecurityHeadersAndKnownFiles(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/console", serveConsoleIndex)
	router.GET("/assets/console/:name", serveConsoleAsset)
	for _, fixture := range []struct {
		path, contentType string
	}{
		{"/console", "text/html; charset=utf-8"},
		{"/assets/console/app.js", "text/javascript; charset=utf-8"},
		{"/assets/console/style.css", "text/css; charset=utf-8"},
	} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, fixture.path, nil))
		if response.Code != http.StatusOK || response.Header().Get("Content-Type") != fixture.contentType {
			t.Fatalf("%s: status=%d content-type=%q", fixture.path, response.Code, response.Header().Get("Content-Type"))
		}
		if fixture.path == "/console" {
			csp := response.Header().Get("Content-Security-Policy")
			if !strings.Contains(csp, "script-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
				t.Fatalf("console index lacks expected CSP: %q", csp)
			}
			if got := response.Header().Get("X-Frame-Options"); got != "DENY" {
				t.Fatalf("console index X-Frame-Options = %q, want DENY", got)
			}
		}
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/assets/console/unknown.js", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("unknown asset status = %d", response.Code)
	}
}

func TestDeleteConsoleSessionRequiresNonemptyCSRF(t *testing.T) {
	t.Setenv("AI_AGENT_CONSOLE_SESSION_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x67}, 32)))
	encoded, err := encryptConsoleSession(consoleSession{Token: "token", TenantID: "tenant-a", CSRFToken: "csrf", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.DELETE("/console/session", deleteConsoleSession)
	for _, csrf := range []string{"", "wrong", "csrf"} {
		req := httptest.NewRequest("DELETE", "/console/session", nil)
		req.AddCookie(&http.Cookie{Name: consoleCookieName, Value: encoded})
		req.Header.Set("X-Console-CSRF", csrf)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		want := 403
		if csrf == "csrf" {
			want = 204
		}
		if w.Code != want {
			t.Fatalf("status=%d want=%d", w.Code, want)
		}
		if want == 403 && len(w.Result().Cookies()) != 0 {
			t.Fatal("CSRF failure cleared session")
		}
	}
	if validConsoleCSRF("", "") {
		t.Fatal("empty CSRF values accepted")
	}
}

func resetConsoleRevocationsForTest(t *testing.T) {
	t.Helper()
	revokedConsoleSessions = newConsoleRevocationStore()
	t.Cleanup(func() {
		revokedConsoleSessions = newConsoleRevocationStore()
	})
}

func TestConsoleSession_RevocationOnLogoutAndBeforeLogout(t *testing.T) {
	resetConsoleRevocationsForTest(t)
	t.Setenv("AI_AGENT_CONSOLE_SESSION_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x67}, 32)))
	t.Setenv("AI_AGENT_CONSOLE_SESSION_PREVIOUS_KEYS", "")

	introspection := testIntrospectionConfig()
	introspection.CacheTTLSeconds = 0
	t.Cleanup(config.OverrideForTesting(func(cfg *config.Config) {
		cfg.API.Auth = config.APIAuthConfig{Mode: "introspection", Introspection: introspection}
		cfg.API.Tenants = map[string]config.APITenantConfig{"tenant-a": {}}
	}))
	installTestIntrospector(t, introspection, nil, func(req *http.Request) (int, string) {
		if req.Header.Get("Authorization") != "Bearer session-token" {
			return http.StatusUnauthorized, `{}`
		}
		return http.StatusOK, `{"iss":"https://issuer.example","data":{"active":true,"userid":"tenant-a","aud":"ai-agent","exp":` + expirationAfter(time.Hour) + `}}`
	})

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/console/session", getConsoleSession)
	router.POST("/console/session", createConsoleSession)
	router.DELETE("/console/session", deleteConsoleSession)
	api := router.Group("/api")
	api.Use(ConsoleSessionMiddleware())
	api.Use(AuthMiddleware())
	api.GET("/ping-auth", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"tenant_id": principalFromGin(c).TenantID})
	})

	// 1. Login to obtain encrypted console cookie and CSRF token.
	loginReq := httptest.NewRequest(http.MethodPost, "http://example.test/console/session", strings.NewReader(`{"token":"session-token"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginResp := httptest.NewRecorder()
	router.ServeHTTP(loginResp, loginReq)
	if loginResp.Code != http.StatusOK {
		t.Fatalf("login status = %d, want 200", loginResp.Code)
	}
	cookies := loginResp.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != consoleCookieName {
		t.Fatalf("expected console cookie, got %+v", cookies)
	}
	sessionCookie := cookies[0]

	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	ctx.Request.AddCookie(sessionCookie)
	parsed, err := readConsoleSession(ctx)
	if err != nil || parsed.SessionID == "" {
		t.Fatalf("expected non-empty SessionID, err=%v", err)
	}

	// 2. Before logout, the cookie works for both /console/session and /api/*.
	getSessBefore := httptest.NewRequest(http.MethodGet, "http://example.test/console/session", nil)
	getSessBefore.AddCookie(sessionCookie)
	wSessBefore := httptest.NewRecorder()
	router.ServeHTTP(wSessBefore, getSessBefore)
	if wSessBefore.Code != http.StatusOK {
		t.Fatalf("/console/session before logout = %d, want 200", wSessBefore.Code)
	}

	apiBefore := httptest.NewRequest(http.MethodGet, "http://example.test/api/ping-auth", nil)
	apiBefore.AddCookie(sessionCookie)
	wAPIBefore := httptest.NewRecorder()
	router.ServeHTTP(wAPIBefore, apiBefore)
	if wAPIBefore.Code != http.StatusOK {
		t.Fatalf("/api/ping-auth before logout = %d, want 200", wAPIBefore.Code)
	}

	// 3. Logout revokes the session ID on the server.
	logoutReq := httptest.NewRequest(http.MethodDelete, "http://example.test/console/session", nil)
	logoutReq.AddCookie(sessionCookie)
	logoutReq.Header.Set("X-Console-CSRF", parsed.CSRFToken)
	wLogout := httptest.NewRecorder()
	router.ServeHTTP(wLogout, logoutReq)
	if wLogout.Code != http.StatusNoContent {
		t.Fatalf("logout status = %d, want 204", wLogout.Code)
	}

	// 4. Replaying the stolen cookie after logout is rejected on both /console/session and /api/*.
	getSessAfter := httptest.NewRequest(http.MethodGet, "http://example.test/console/session", nil)
	getSessAfter.AddCookie(sessionCookie)
	wSessAfter := httptest.NewRecorder()
	router.ServeHTTP(wSessAfter, getSessAfter)
	if wSessAfter.Code != http.StatusUnauthorized {
		t.Fatalf("/console/session after logout = %d, want 401", wSessAfter.Code)
	}

	apiAfter := httptest.NewRequest(http.MethodGet, "http://example.test/api/ping-auth", nil)
	apiAfter.AddCookie(sessionCookie)
	wAPIAfter := httptest.NewRecorder()
	router.ServeHTTP(wAPIAfter, apiAfter)
	if wAPIAfter.Code != http.StatusUnauthorized {
		t.Fatalf("/api/ping-auth after logout = %d, want 401", wAPIAfter.Code)
	}
}

func TestConsoleRevocationStore_CleansExpiredEntries(t *testing.T) {
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	store := &consoleRevocationStore{
		entries: make(map[string]time.Time),
		now:     func() time.Time { return now },
	}

	store.revoke("expired-1", now.Add(5*time.Minute))
	store.revoke("active-1", now.Add(2*time.Hour))
	if !store.isRevoked("expired-1") || !store.isRevoked("active-1") {
		t.Fatal("expected both sessions to be revoked initially")
	}

	// Advance time past expired-1's expiry; triggering another revoke prunes expired-1.
	now = now.Add(10 * time.Minute)
	store.revoke("active-2", now.Add(time.Hour))

	store.mu.Lock()
	_, expiredStillPresent := store.entries["expired-1"]
	_, active1Present := store.entries["active-1"]
	_, active2Present := store.entries["active-2"]
	store.mu.Unlock()

	if expiredStillPresent {
		t.Fatal("expected expired revocation entry to be pruned")
	}
	if !active1Present || !active2Present {
		t.Fatal("expected non-expired revocation entries to remain")
	}
}

func TestConsoleSession_KeyRotationAndMalformedPreviousKeys(t *testing.T) {
	resetConsoleRevocationsForTest(t)
	oldKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x11}, 32))
	newKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x22}, 32))

	// 1. Primary key only: encrypt and decrypt works as before.
	t.Setenv("AI_AGENT_CONSOLE_SESSION_KEY", oldKey)
	t.Setenv("AI_AGENT_CONSOLE_SESSION_PREVIOUS_KEYS", "")
	oldCookie, err := encryptConsoleSession(consoleSession{
		SessionID: "sess-old",
		Token:     "old-token",
		TenantID:  "tenant-a",
		CSRFToken: "csrf-old",
		ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("encrypt with primary key failed: %v", err)
	}

	// 2. Rotate primary key without previous key: old cookie fails to decrypt.
	t.Setenv("AI_AGENT_CONSOLE_SESSION_KEY", newKey)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	ctx.Request.AddCookie(&http.Cookie{Name: consoleCookieName, Value: oldCookie})
	if _, err := readConsoleSession(ctx); err == nil {
		t.Fatal("expected old cookie to fail without previous keys configured")
	}

	// 3. Configure previous keys: old cookie decrypts, and new sessions encrypt with new primary key.
	t.Setenv("AI_AGENT_CONSOLE_SESSION_PREVIOUS_KEYS", oldKey)
	gotOld, err := readConsoleSession(ctx)
	if err != nil || gotOld.SessionID != "sess-old" || gotOld.Token != "old-token" {
		t.Fatalf("expected old cookie to decrypt with previous key, got %+v err=%v", gotOld, err)
	}

	newCookie, err := encryptConsoleSession(consoleSession{
		SessionID: "sess-new",
		Token:     "new-token",
		TenantID:  "tenant-a",
		CSRFToken: "csrf-new",
		ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("encrypt with rotated primary key failed: %v", err)
	}
	ctxNew, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctxNew.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	ctxNew.Request.AddCookie(&http.Cookie{Name: consoleCookieName, Value: newCookie})
	gotNew, err := readConsoleSession(ctxNew)
	if err != nil || gotNew.SessionID != "sess-new" || gotNew.Token != "new-token" {
		t.Fatalf("expected new cookie to decrypt with primary key, got %+v err=%v", gotNew, err)
	}
	// Verify new cookie was encrypted with newKey (not oldKey).
	t.Setenv("AI_AGENT_CONSOLE_SESSION_KEY", oldKey)
	t.Setenv("AI_AGENT_CONSOLE_SESSION_PREVIOUS_KEYS", "")
	if _, err := readConsoleSession(ctxNew); err == nil {
		t.Fatal("expected new cookie to be encrypted with newKey, not oldKey")
	}

	// 4. Malformed previous keys must fail closed (both encrypt and decrypt).
	t.Setenv("AI_AGENT_CONSOLE_SESSION_KEY", newKey)
	for _, bad := range []string{"not-valid-base64!!!", base64.StdEncoding.EncodeToString([]byte("too-short")), oldKey + ",invalid"} {
		t.Setenv("AI_AGENT_CONSOLE_SESSION_PREVIOUS_KEYS", bad)
		if _, err := encryptConsoleSession(consoleSession{SessionID: "x", Token: "t", TenantID: "a", CSRFToken: "c", ExpiresAt: time.Now().Add(time.Hour)}); err == nil {
			t.Fatalf("expected encrypt to fail closed for malformed previous keys %q", bad)
		}
		if _, err := readConsoleSession(ctxNew); err == nil {
			t.Fatalf("expected readConsoleSession to fail closed for malformed previous keys %q", bad)
		}
	}
}
