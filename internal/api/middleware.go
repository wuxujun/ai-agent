package api

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/store"
	"github.com/wuxujun/ai-agent/internal/types"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type Principal struct {
	TenantID string
	Admin    bool
	ActorID  string
	// ViaAPIKey is true when the request authenticated with X-API-Key.
	ViaAPIKey bool
}

// testPrincipal is assigned only by test code; Gin mode never grants identity.
var testPrincipal atomic.Pointer[Principal]

const principalKey = "authenticated_principal"

type principalContextKey struct{}

func principalFromGin(c *gin.Context) Principal {
	principal, _ := c.MustGet(principalKey).(Principal)
	return principal
}

func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	principal, ok := ctx.Value(principalContextKey{}).(Principal)
	return principal, ok
}

func ErrorMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()
		if len(c.Errors) > 0 {
			err := c.Errors.Last()
			log.Error("request error",
				"method", c.Request.Method,
				"route", c.FullPath(),
				"error_type", fmt.Sprintf("%T", err.Err),
				"request_id", c.Writer.Header().Get("X-Request-ID"),
				"trace_id", trace.SpanContextFromContext(c.Request.Context()).TraceID().String(),
			)
			if c.Writer.Written() {
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{
				"error":      "internal server error",
				"code":       "internal_server_error",
				"request_id": c.Writer.Header().Get("X-Request-ID"),
			})
		}
	}
}

func SpanAttributesMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		span := trace.SpanFromContext(c.Request.Context())
		if id := c.Param("id"); id != "" {
			if strings.HasPrefix(c.FullPath(), "/api/sessions/") {
				span.SetAttributes(attribute.String("agent.session.id", id))
			} else {
				span.SetAttributes(attribute.String("agent.task.id", id))
			}
		}
		c.Next()
	}
}

// AccessLogMiddleware writes one structured record after every request. It
// deliberately excludes headers, query strings, and bodies so credentials and
// payloads cannot leak into the access file.
func AccessLogMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		startedAt := time.Now()
		requestID := strings.TrimSpace(c.GetHeader("X-Request-ID"))
		if !validRequestID(requestID) {
			requestID = uuid.NewString()
		}
		c.Header("X-Request-ID", requestID)

		c.Next()

		responseBytes := c.Writer.Size()
		if responseBytes < 0 {
			responseBytes = 0
		}
		attrs := []any{
			slog.String("request_id", requestID),
			slog.String("method", c.Request.Method),
			slog.String("path", c.Request.URL.Path),
			slog.Int("status", c.Writer.Status()),
			slog.Float64("latency_ms", float64(time.Since(startedAt))/float64(time.Millisecond)),
			slog.String("client_ip", c.ClientIP()),
			slog.Int("response_bytes", responseBytes),
			slog.String("user_agent", c.Request.UserAgent()),
		}
		if route := c.FullPath(); route != "" {
			attrs = append(attrs, slog.String("route", route))
			if strings.Contains(route, "/tasks/:id") {
				if taskID := strings.TrimSpace(c.Param("id")); taskID != "" {
					attrs = append(attrs, slog.String("task_id", taskID))
				}
			}
		}
		if value, exists := c.Get(taskIDKey); exists {
			if taskID, ok := value.(string); ok && strings.TrimSpace(taskID) != "" {
				attrs = append(attrs, slog.String("task_id", strings.TrimSpace(taskID)))
			}
		}
		if value, exists := c.Get(principalKey); exists {
			if principal, ok := value.(Principal); ok && principal.TenantID != "" {
				attrs = append(attrs, slog.String("tenant_id", principal.TenantID))
			}
		}
		spanContext := trace.SpanFromContext(c.Request.Context()).SpanContext()
		if spanContext.IsValid() {
			attrs = append(attrs, slog.String("trace_id", spanContext.TraceID().String()))
		}
		accessLog.InfoContext(c.Request.Context(), "http request", attrs...)
	}
}

// RecoveryMiddleware converts panics into a structured error without dumping
// request headers or bodies. It must run inside AccessLogMiddleware so the
// recovered request is still recorded with its final 500 status.
func RecoveryMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if recovered := recover(); recovered != nil {
				// Panic values and net errors can contain raw requests or secrets. Record
				// only the type, safe correlation IDs and stack, bypassing Gin's raw dump.
				attrs := []any{"method", c.Request.Method, "path", c.Request.URL.Path, "panic_type", fmt.Sprintf("%T", recovered), "request_id", c.Writer.Header().Get("X-Request-ID"), "stack", string(debug.Stack())}
				if span := trace.SpanContextFromContext(c.Request.Context()); span.IsValid() {
					attrs = append(attrs, "trace_id", span.TraceID().String())
				}
				log.Error("panic recovered", attrs...)
				c.Abort()
				if c.Writer.Written() {
					return
				}
				if err, ok := recovered.(error); ok && (errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET)) {
					c.Status(http.StatusInternalServerError)
					return
				}
				c.JSON(http.StatusInternalServerError, gin.H{"error": "internal server error"})
			}
		}()
		c.Next()
	}
}

func validRequestID(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || strings.ContainsRune("-_.:", char) {
			continue
		}
		return false
	}
	return true
}

func AuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !beginAuthentication(c) {
			return
		}
		defer finishAuthentication(c)
		cfg := config.Get()
		authMode := strings.ToLower(strings.TrimSpace(cfg.API.Auth.Mode))
		if authMode == "" {
			authMode = "api_key"
		}
		apiKeyEnabled := authMode == "api_key" || authMode == "hybrid"
		bearerEnabled := authMode == "jwt" || authMode == "introspection" || authMode == "hybrid"
		xAPIKey := strings.TrimSpace(c.GetHeader("X-API-Key"))
		bearerToken := bearerCredential(c.GetHeader("Authorization"))
		if principal := testPrincipal.Load(); principal != nil && xAPIKey == "" && bearerToken == "" && !hasConfiguredAPIKey(cfg) {
			setPrincipal(c, *principal)
			c.Next()
			return
		}
		if apiKeyEnabled && !bearerEnabled && !hasConfiguredAPIKey(cfg) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "API key is unset; authentication disabled. Failing closed."})
			c.Abort()
			return
		}

		// X-API-Key is always a local credential. Never forward it to JWT or
		// introspection providers, even when external Bearer auth is enabled.
		if xAPIKey != "" {
			if principal, matched := matchStaticAPIKey(cfg, xAPIKey); matched {
				principal.ViaAPIKey = true
				setPrincipal(c, principal)
				c.Next()
				return
			}
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized: invalid or missing credential"})
			c.Abort()
			return
		}
		if apiKeyEnabled && bearerToken != "" {
			if principal, matched := matchStaticAPIKey(cfg, bearerToken); matched {
				setPrincipal(c, principal)
				c.Next()
				return
			}
		}
		if bearerEnabled && bearerToken != "" {
			identity, requireKnownTenant, err := verifyBearerCredential(c.Request.Context(), cfg, authMode, bearerToken)
			if err == nil {
				tenant, known := cfg.API.Tenants[identity.TenantID]
				if known || !requireKnownTenant {
					setPrincipal(c, Principal{TenantID: identity.TenantID, Admin: known && tenant.Admin, ActorID: identity.ActorID})
					c.Next()
					return
				}
			}
			if errors.Is(err, errAuthenticationUnavailable) {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "authentication service unavailable"})
				c.Abort()
				return
			}
		}

		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized: invalid or missing credential"})
		c.Abort()
	}
}

func verifyBearerCredential(ctx context.Context, cfg *config.Config, authMode, bearerToken string) (bearerIdentity, bool, error) {
	validationMode := authMode
	if authMode == "hybrid" {
		validationMode = strings.ToLower(strings.TrimSpace(cfg.API.Auth.Bearer.ValidationMode))
		if validationMode == "" {
			validationMode = "jwks"
		}
	}
	switch validationMode {
	case "jwt", "jwks":
		tenantID, err := verifierFor(cfg.API.Auth.JWT).verify(ctx, bearerToken)
		if err != nil {
			return bearerIdentity{}, cfg.API.Auth.JWT.RequireKnownTenant, err
		}
		identity := bearerIdentity{TenantID: tenantID, ActorID: bearerActorID(cfg, authMode, bearerToken, tenantID)}
		if cfg.API.Auth.Bearer.RequireSubject && !identity.personal() {
			return bearerIdentity{}, true, errInvalidCredential
		}
		return identity, cfg.API.Auth.JWT.RequireKnownTenant, nil
	case "introspection":
		identity, err := introspectorFor(cfg.API.Auth.Introspection).verify(ctx, bearerToken)
		if err == nil && cfg.API.Auth.Bearer.RequireSubject && !identity.personal() {
			return bearerIdentity{}, true, errInvalidCredential
		}
		return identity, cfg.API.Auth.Introspection.RequireKnownTenant, err
	default:
		return bearerIdentity{}, true, errInvalidCredential
	}
}

func hasConfiguredAPIKey(cfg *config.Config) bool {
	if strings.TrimSpace(cfg.API.APIKey) != "" {
		return true
	}
	for _, tenant := range cfg.API.Tenants {
		if strings.TrimSpace(tenant.APIKey) != "" {
			return true
		}
	}
	return false
}

func bearerCredential(header string) string {
	const prefix = "Bearer "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(header[len(prefix):])
}

func matchStaticAPIKey(cfg *config.Config, candidate string) (Principal, bool) {
	if constantTimeKeyMatch(candidate, cfg.API.APIKey) {
		return Principal{TenantID: "default", Admin: true, ActorID: "api-key:default"}, true
	}
	for tenantID, tenant := range cfg.API.Tenants {
		if constantTimeKeyMatch(candidate, tenant.APIKey) {
			return Principal{TenantID: tenantID, Admin: tenant.Admin, ActorID: "api-key:" + tenantID}, true
		}
	}
	return Principal{}, false
}

func bearerActorID(cfg *config.Config, authMode, token, tenantID string) string {
	validationMode := authMode
	if authMode == "hybrid" {
		validationMode = strings.ToLower(strings.TrimSpace(cfg.API.Auth.Bearer.ValidationMode))
	}
	if validationMode == "jwt" || validationMode == "jwks" || (validationMode == "" && authMode == "hybrid") {
		claims := jwt.MapClaims{}
		if _, _, err := jwt.NewParser().ParseUnverified(token, claims); err == nil {
			if subject, ok := claims["sub"].(string); ok {
				// The token was already verified above. Hash the signed subject so
				// audit records can correlate decisions without exposing an email.
				if actor := personalActorID("jwt", tenantID, subject); actor != "" {
					return actor
				}
			}
		}
	}
	// Credentials without a usable personal subject retain the legacy tenant
	// audit identity unless RequireSubject rejects them at the auth boundary.
	return "tenant:" + tenantID
}

func setPrincipal(c *gin.Context, principal Principal) {
	c.Set(principalKey, principal)
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), principalContextKey{}, principal))
}

func constantTimeKeyMatch(actual, expected string) bool {
	if expected == "" {
		return false
	}
	actualBytes, expectedBytes := []byte(actual), []byte(expected)
	return subtle.ConstantTimeEq(int32(len(actualBytes)), int32(len(expectedBytes))) == 1 && subtle.ConstantTimeCompare(actualBytes, expectedBytes) == 1
}

func AdminMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !principalFromGin(c).Admin {
			c.JSON(http.StatusForbidden, gin.H{"error": "administrator access required"})
			c.Abort()
			return
		}
		c.Next()
	}
}

func TaskTenantMiddleware(st store.Store) gin.HandlerFunc {
	return func(c *gin.Context) {
		taskID := c.Param("id")
		principal := principalFromGin(c)
		if taskID == "" || principal.Admin {
			c.Next()
			return
		}
		var task *types.Task
		var err error
		if reader, ok := st.(store.TaskSummaryStore); ok {
			task, err = reader.GetTaskWithoutTrace(c.Request.Context(), taskID)
		} else {
			task, err = st.GetTask(c.Request.Context(), taskID)
		}
		if err != nil {
			if err == sql.ErrNoRows {
				c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
				c.Abort()
				return
			}
			c.Error(err)
			c.Abort()
			return
		}
		if task.TenantID != principal.TenantID {
			if approvalDecisionRoute(c) && crossTenantApprovalAllowed(principal, config.Get()) {
				c.Set(crossTenantApprovalKey, true)
				c.Next()
				return
			}
			c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
			c.Abort()
			return
		}
		c.Next()
	}
}
