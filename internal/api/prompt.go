package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/multiagent"
	"github.com/wuxujun/ai-agent/internal/promptmanager"
	"github.com/wuxujun/ai-agent/internal/store"
)

// initPrompts handles POST /api/prompt/init.
//
// Each request reloads teams.yaml so newly configured prompt_name entries can
// be synchronized without restarting the service. Existing Langfuse prompts
// are fetched and cached but never overwritten; only names confirmed missing
// are created from their local system_prompt fallback.
func (h *Handler) initPrompts(c *gin.Context) {
	h.bootstrapPrompts(c, false)
}

// initTenantPrompts never accepts a target tenant from request data. Even
// administrators may only initialize the authenticated tenant's namespace.
func (h *Handler) initTenantPrompts(c *gin.Context) {
	h.bootstrapPrompts(c, true)
}

func (h *Handler) bootstrapPrompts(c *gin.Context, tenantScoped bool) {
	runtime := config.Get()
	tenantID := ""
	var tenant config.APITenantConfig
	if tenantScoped {
		c.Header("Cache-Control", "no-store")
		tenantID = principalFromGin(c).TenantID
		if strings.TrimSpace(tenantID) == "" {
			c.JSON(http.StatusForbidden, gin.H{"error": "tenant prompt initialization requires an authenticated tenant"})
			return
		}
		// AuthMiddleware already enforces require_known_tenant. Dynamic tenants
		// use the same default Team access policy as the other tenant APIs.
		tenant = runtime.API.Tenants[tenantID]
	}
	langfuse := runtime.Langfuse
	if !langfuse.Enabled {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"status": "error",
			"error":  "Langfuse prompt management is disabled",
		})
		return
	}
	if strings.TrimSpace(langfuse.PublicKey) == "" || strings.TrimSpace(langfuse.SecretKey) == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"status": "error",
			"error":  "Langfuse credentials are not configured",
		})
		return
	}

	timeoutSeconds := langfuse.BootstrapTimeoutSeconds
	if timeoutSeconds <= 0 {
		timeoutSeconds = 15
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Duration(timeoutSeconds)*time.Second)
	defer cancel()
	ctx = promptmanager.WithManagementConfig(ctx, langfuse)

	teamsCfg, err := multiagent.LoadTeamsConfigStrict()
	if err != nil {
		log.Error("dynamic Langfuse prompt initialization failed to load teams config", "error", err)
		message := err.Error()
		if tenantScoped {
			message = "tenant prompt configuration is unavailable"
		}
		c.JSON(http.StatusInternalServerError, gin.H{
			"status": "error",
			"error":  message,
		})
		return
	}

	var summary multiagent.PromptBootstrapSummary
	if tenantScoped {
		summary, err = h.initializeTenantPromptCatalog(ctx, tenantID, langfuse, tenantPromptTeams(teamsCfg, tenant))
	} else {
		summary, err = multiagent.BootstrapTeamPrompts(ctx, teamsCfg)
	}
	if err != nil {
		status := http.StatusInternalServerError
		var upstreamErr *promptmanager.HTTPStatusError
		switch {
		case errors.Is(err, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
			status = http.StatusGatewayTimeout
		case errors.As(err, &upstreamErr):
			status = http.StatusBadGateway
		case errors.Is(err, errPromptStateUnavailable):
			status = http.StatusServiceUnavailable
		}
		log.Error("dynamic Langfuse prompt initialization failed",
			"tenant_id", tenantID,
			"existing", summary.Existing,
			"created", summary.Created,
			"http_status", status,
		)
		message := err.Error()
		if tenantScoped {
			message = "tenant prompt initialization failed"
			if errors.Is(err, errPromptStateUnavailable) {
				message = errPromptStateUnavailable.Error()
			}
		}
		c.JSON(status, gin.H{
			"status":    "error",
			"existing":  summary.Existing,
			"created":   summary.Created,
			"processed": summary.Existing + summary.Created,
			"error":     message,
		})
		return
	}

	log.Info("Langfuse prompts dynamically initialized",
		"tenant_id", tenantID,
		"existing", summary.Existing,
		"created", summary.Created,
	)
	response := gin.H{
		"status":    "ok",
		"existing":  summary.Existing,
		"created":   summary.Created,
		"processed": summary.Existing + summary.Created,
	}
	if tenantScoped {
		response["tenant_id"] = tenantID
	}
	c.JSON(http.StatusOK, response)
}

func (h *Handler) initializeTenantPromptCatalog(ctx context.Context, tenantID string, cfg config.LangfuseConfig, teams *multiagent.TeamsConfig) (multiagent.PromptBootstrapSummary, error) {
	var summary multiagent.PromptBootstrapSummary
	definitions, err := multiagent.TeamPromptDefinitions(teams)
	if err != nil || len(definitions) == 0 {
		return summary, err
	}
	state, ok := h.store.(store.PromptInitializationStore)
	scope, err := promptmanager.ManagementScope(tenantID, cfg)
	if err != nil || !ok {
		return summary, errPromptStateUnavailable
	}
	owner, release, err := acquirePromptManagementLease(ctx, state, scope)
	if err != nil {
		return summary, err
	}
	defer release()
	summary, err = multiagent.BootstrapTenantTeamPrompts(ctx, tenantID, teams)
	if err != nil {
		return summary, err
	}
	if err := state.SavePromptInitialization(ctx, scope, owner, store.PromptInitialization{
		InitializedAt: time.Now().UTC(), Existing: summary.Existing, Created: summary.Created,
	}); err != nil {
		return summary, errPromptStateUnavailable
	}
	return summary, nil
}

// Bootstrap and edits share a lease to serialize writes across instances
// using the same store for the tenant and Langfuse project.
func acquirePromptManagementLease(ctx context.Context, state store.PromptInitializationStore, scope string) (string, func(), error) {
	owner := uuid.NewString()
	deadline, _ := ctx.Deadline()
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		// Keep ownership beyond the request deadline so a timed-out request
		// can finish cleanup before another server attempts initialization.
		acquired, err := state.AcquirePromptInitLease(ctx, scope, owner, time.Until(deadline)+5*time.Second)
		if err != nil {
			return "", nil, errPromptStateUnavailable
		}
		if acquired {
			break
		}
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-poll.C:
		}
	}
	release := func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if err := state.ReleasePromptInitLease(releaseCtx, scope, owner); err != nil {
			log.Warn("could not release prompt management lease")
		}
	}
	return owner, release, nil
}
