package api

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wuxujun/ai-agent/internal/config"
)

const consoleCookieName = "ai_agent_console"
const consoleSessionLifetime = 8 * time.Hour
const maxRevokedConsoleSessions = 4096

type consoleSession struct {
	SessionID string    `json:"session_id"`
	Token     string    `json:"token"`
	TenantID  string    `json:"tenant_id"`
	CSRFToken string    `json:"csrf_token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// consoleRevocationStore tracks logged-out console session IDs until their
// original expiration time. It is a single-process in-memory structure; in a
// multi-instance deployment, revocations are not synchronized across instances
// (a known architectural limitation).
type consoleRevocationStore struct {
	mu      sync.Mutex
	entries map[string]time.Time
	now     func() time.Time
}

func newConsoleRevocationStore() *consoleRevocationStore {
	return &consoleRevocationStore{
		entries: make(map[string]time.Time),
		now:     time.Now,
	}
}

var revokedConsoleSessions = newConsoleRevocationStore()

func (s *consoleRevocationStore) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *consoleRevocationStore) revoke(sessionID string, expiresAt time.Time) {
	if sessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.currentTime()
	if !expiresAt.After(now) {
		return
	}
	s.pruneExpiredLocked(now)
	if len(s.entries) >= maxRevokedConsoleSessions {
		s.evictOldestLocked()
	}
	s.entries[sessionID] = expiresAt
}

func (s *consoleRevocationStore) isRevoked(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	expiresAt, ok := s.entries[sessionID]
	if !ok {
		return false
	}
	if !expiresAt.After(s.currentTime()) {
		delete(s.entries, sessionID)
		return false
	}
	return true
}

func (s *consoleRevocationStore) pruneExpiredLocked(now time.Time) {
	for id, expiresAt := range s.entries {
		if !expiresAt.After(now) {
			delete(s.entries, id)
		}
	}
}

func (s *consoleRevocationStore) evictOldestLocked() {
	var oldestID string
	var oldestExpiry time.Time
	hasOldest := false
	for id, expiresAt := range s.entries {
		if !hasOldest || expiresAt.Before(oldestExpiry) {
			oldestID, oldestExpiry, hasOldest = id, expiresAt, true
		}
	}
	if hasOldest {
		delete(s.entries, oldestID)
	}
}

type consoleKeyring struct {
	primary    cipher.AEAD
	decryptors []cipher.AEAD
}

func consoleAEADFromBase64(encoded string) (cipher.AEAD, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil || len(key) != 32 {
		return nil, errors.New("console session key is unavailable")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func consoleKeyringFromEnv() (consoleKeyring, error) {
	primary, err := consoleAEADFromBase64(os.Getenv("AI_AGENT_CONSOLE_SESSION_KEY"))
	if err != nil {
		return consoleKeyring{}, err
	}
	decryptors := []cipher.AEAD{primary}
	if rawPrevious := strings.TrimSpace(os.Getenv("AI_AGENT_CONSOLE_SESSION_PREVIOUS_KEYS")); rawPrevious != "" {
		for _, item := range strings.Split(rawPrevious, ",") {
			trimmed := strings.TrimSpace(item)
			if trimmed == "" {
				continue
			}
			aead, prevErr := consoleAEADFromBase64(trimmed)
			if prevErr != nil {
				return consoleKeyring{}, errors.New("previous console session key is invalid")
			}
			decryptors = append(decryptors, aead)
		}
	}
	return consoleKeyring{primary: primary, decryptors: decryptors}, nil
}

func encryptConsoleSession(session consoleSession) (string, error) {
	keyring, err := consoleKeyringFromEnv()
	if err != nil {
		return "", err
	}
	plain, err := json.Marshal(session)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, keyring.primary.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := keyring.primary.Seal(nonce, nonce, plain, nil)
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

func readConsoleSession(c *gin.Context) (consoleSession, error) {
	var session consoleSession
	cookie, err := c.Cookie(consoleCookieName)
	if err != nil || len(cookie) > 4096 {
		return session, errors.New("console session is missing")
	}
	keyring, err := consoleKeyringFromEnv()
	if err != nil {
		return session, err
	}
	sealed, err := base64.RawURLEncoding.DecodeString(cookie)
	if err != nil {
		return session, errors.New("console session is invalid")
	}
	var plain []byte
	decrypted := false
	for _, aead := range keyring.decryptors {
		if len(sealed) <= aead.NonceSize() {
			continue
		}
		opened, openErr := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], nil)
		if openErr == nil {
			plain = opened
			decrypted = true
			break
		}
	}
	if !decrypted || json.Unmarshal(plain, &session) != nil || session.Token == "" || session.TenantID == "" || session.CSRFToken == "" || !session.ExpiresAt.After(revokedConsoleSessions.currentTime()) {
		return consoleSession{}, errors.New("console session is invalid")
	}
	if session.SessionID != "" && revokedConsoleSessions.isRevoked(session.SessionID) {
		return consoleSession{}, errors.New("console session has been revoked")
	}
	return session, nil
}

func sameOriginRequest(c *gin.Context) bool {
	origin := c.GetHeader("Origin")
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	return err == nil && parsed.Host == c.Request.Host && (parsed.Scheme == "https" || parsed.Scheme == "http") && parsed.User == nil && parsed.RawQuery == "" && parsed.Fragment == ""
}

func randomConsoleToken() (string, error) {
	bytes := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, bytes); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(bytes), nil
}

func consoleCookieSecure(c *gin.Context) bool {
	// Local development over HTTP only; everything else gets a Secure cookie.
	return !(c.Request.TLS == nil && consoleLoopbackAddress(c.Request.Host) && consoleLoopbackAddress(c.Request.RemoteAddr))
}

func setConsoleCookie(c *gin.Context, value string, maxAge int) {
	secure := consoleCookieSecure(c)
	http.SetCookie(c.Writer, &http.Cookie{
		Name: consoleCookieName, Value: value, Path: "/", MaxAge: maxAge,
		Secure: secure, HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
}

func consoleLoopbackAddress(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	return strings.EqualFold(host, "localhost") || (net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback())
}

func createConsoleSession(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !beginAuthentication(c) {
		return
	}
	defer finishAuthentication(c)
	if !sameOriginRequest(c) {
		c.JSON(http.StatusForbidden, gin.H{"error": "invalid request origin"})
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if c.ContentType() != "application/json" || c.ShouldBindJSON(&body) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "JSON token is required"})
		return
	}
	cfg := config.Get()
	token := strings.TrimSpace(body.Token)
	if token == "" && cfg.API.Console.TokenCookieName != "" {
		cookie, err := c.Cookie(cfg.API.Console.TokenCookieName)
		if err == nil {
			token = strings.TrimSpace(cookie)
		}
	}
	if token == "" || len(token) > 2500 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid token length"})
		return
	}
	authMode := strings.ToLower(strings.TrimSpace(cfg.API.Auth.Mode))
	if authMode != "jwt" && authMode != "introspection" && authMode != "hybrid" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "console requires Bearer authentication"})
		return
	}
	identity, requireKnownTenant, err := verifyBearerCredential(c.Request.Context(), cfg, authMode, token)
	if err != nil || (requireKnownTenant && !knownConsoleTenant(cfg, identity.TenantID)) {
		reason := "bearer_verification_failed"
		if err == nil {
			reason = "unknown_tenant"
		}
		logConsoleSessionRejected(c, "create", reason, authMode, identity.TenantID, err)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid credential"})
		return
	}
	sessionID, err := randomConsoleToken()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "session creation failed"})
		return
	}
	csrfToken, err := randomConsoleToken()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "session creation failed"})
		return
	}
	session := consoleSession{
		SessionID: sessionID,
		Token:     token,
		TenantID:  identity.TenantID,
		CSRFToken: csrfToken,
		ExpiresAt: revokedConsoleSessions.currentTime().Add(consoleSessionLifetime),
	}
	cookie, err := encryptConsoleSession(session)
	if err != nil {
		logConsoleSessionRejected(c, "create", "session_key_unavailable", authMode, identity.TenantID, err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "console session is not configured"})
		return
	}
	if len(cookie) > 3900 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "credential is too large for a browser session"})
		return
	}
	setConsoleCookie(c, cookie, int(consoleSessionLifetime.Seconds()))
	log.Info("console session created", "tenant_id", identity.TenantID, "host", c.Request.Host,
		"tls", c.Request.TLS != nil, "cookie_secure", consoleCookieSecure(c))
	c.JSON(http.StatusOK, gin.H{"tenant_id": identity.TenantID, "csrf_token": csrfToken, "expires_at": session.ExpiresAt})
}

func knownConsoleTenant(cfg *config.Config, tenantID string) bool {
	_, ok := cfg.API.Tenants[tenantID]
	return ok
}

func getConsoleSession(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	cfg := config.Get()
	mode := strings.ToLower(strings.TrimSpace(cfg.API.Auth.Mode))
	session, err := readConsoleSession(c)
	if err != nil {
		logConsoleSessionRejected(c, "get", consoleSessionReadReason(err), mode, "", nil)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "console session is unavailable"})
		return
	}
	identity, requireKnownTenant, err := verifyBearerCredential(c.Request.Context(), cfg, mode, session.Token)
	if err != nil || identity.TenantID != session.TenantID || (requireKnownTenant && !knownConsoleTenant(cfg, identity.TenantID)) {
		reason := "bearer_verification_failed"
		switch {
		case err != nil:
		case identity.TenantID != session.TenantID:
			reason = "tenant_changed"
		default:
			reason = "unknown_tenant"
		}
		logConsoleSessionRejected(c, "get", reason, mode, session.TenantID, err)
		setConsoleCookie(c, "", -1)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "console session has expired"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"tenant_id": identity.TenantID, "csrf_token": session.CSRFToken, "expires_at": session.ExpiresAt})
}

func deleteConsoleSession(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !sameOriginRequest(c) {
		c.JSON(http.StatusForbidden, gin.H{"error": "invalid request origin"})
		return
	}
	session, err := readConsoleSession(c)
	if err == nil {
		if !validConsoleCSRF(c.GetHeader("X-Console-CSRF"), session.CSRFToken) {
			c.JSON(http.StatusForbidden, gin.H{"error": "invalid CSRF token"})
			return
		}
		revokedConsoleSessions.revoke(session.SessionID, session.ExpiresAt)
	}
	setConsoleCookie(c, "", -1)
	c.Status(http.StatusNoContent)
}

// ConsoleSessionMiddleware lets the existing API authentication validate the
// bearer on every request. Cookie auth also requires a CSRF token for writes.
func ConsoleSessionMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.GetHeader("Authorization") != "" || c.GetHeader("X-API-Key") != "" {
			c.Next()
			return
		}
		session, err := readConsoleSession(c)
		if err != nil {
			c.Next()
			return
		}
		if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead && c.Request.Method != http.MethodOptions {
			if !sameOriginRequest(c) || !validConsoleCSRF(c.GetHeader("X-Console-CSRF"), session.CSRFToken) {
				c.JSON(http.StatusForbidden, gin.H{"error": "invalid console CSRF token"})
				c.Abort()
				return
			}
		}
		c.Request.Header.Set("Authorization", "Bearer "+session.Token)
		c.Header("Cache-Control", "no-store")
		c.Next()
	}
}

func validConsoleCSRF(actual, expected string) bool {
	return actual != "" && expected != "" && subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) == 1
}

// consoleSessionReadReason maps readConsoleSession errors to stable log codes.
func consoleSessionReadReason(err error) string {
	switch err.Error() {
	case "console session is missing":
		return "cookie_missing"
	case "console session key is unavailable", "previous console session key is invalid":
		return "session_key_unavailable"
	case "console session has been revoked":
		return "revoked"
	default:
		return "cookie_invalid_or_expired"
	}
}

// logConsoleSessionRejected explains a console 401/503 without logging the
// bearer token or cookie value.
func logConsoleSessionRejected(c *gin.Context, op, reason, authMode, tenantID string, err error) {
	_, cookieErr := c.Cookie(consoleCookieName)
	attrs := []any{
		"op", op,
		"reason", reason,
		"auth_mode", authMode,
		"tenant_id", tenantID,
		"host", c.Request.Host,
		"origin", c.GetHeader("Origin"),
		"tls", c.Request.TLS != nil,
		"forwarded_proto", c.GetHeader("X-Forwarded-Proto"),
		"has_cookie", cookieErr == nil,
		"cookie_secure", consoleCookieSecure(c),
	}
	if err != nil {
		attrs = append(attrs, "error", err)
	}
	if reason == "cookie_missing" {
		// Normal before login (the page probes the session), so keep it at Info.
		log.Info("console session rejected", attrs...)
		return
	}
	log.Warn("console session rejected", attrs...)
}
