package api

import (
	"context"
	"errors"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/multiagent"
	"github.com/wuxujun/ai-agent/internal/promptmanager"
	"github.com/wuxujun/ai-agent/internal/store"
	"golang.org/x/sync/errgroup"
)

var errPromptStateUnavailable = errors.New("prompt initialization state is unavailable")

type tenantPromptCatalog struct {
	tenantID    string
	config      config.LangfuseConfig
	scope       string
	definitions []multiagent.TeamPromptDefinition
}

func (catalog tenantPromptCatalog) definition(name string) (multiagent.TeamPromptDefinition, bool) {
	index, found := slices.BinarySearchFunc(catalog.definitions, name, func(definition multiagent.TeamPromptDefinition, name string) int {
		return strings.Compare(definition.Seed.Name, name)
	})
	if !found {
		return multiagent.TeamPromptDefinition{}, false
	}
	return catalog.definitions[index], true
}

type tenantPromptStatus struct {
	Enabled bool   `json:"enabled"`
	State   string `json:"state"`
	*store.PromptInitialization
	Processed int `json:"processed,omitempty"`
}

func tenantPromptTeams(teams *multiagent.TeamsConfig, tenant config.APITenantConfig) *multiagent.TeamsConfig {
	allowed := &multiagent.TeamsConfig{Teams: make(map[string]multiagent.TeamConfig)}
	for name, team := range teams.Teams {
		if tenantAllowsMultiAgentTeam(tenant, name) {
			allowed.Teams[name] = team
		}
	}
	return allowed
}

func (h *Handler) resolveTenantPromptCatalog(ctx context.Context, tenantID string) (tenantPromptCatalog, tenantPromptStatus, error) {
	runtime := config.Get()
	catalog := tenantPromptCatalog{tenantID: tenantID, config: runtime.Langfuse}
	cfg := catalog.config
	if !cfg.Enabled || strings.TrimSpace(cfg.PublicKey) == "" || strings.TrimSpace(cfg.SecretKey) == "" {
		return catalog, tenantPromptStatus{State: "langfuse_unavailable"}, nil
	}
	scope, err := promptmanager.ManagementScope(tenantID, cfg)
	if err != nil {
		return catalog, tenantPromptStatus{State: "langfuse_unavailable"}, nil
	}
	catalog.scope = scope
	teams, err := multiagent.LoadTeamsConfigStrict()
	if err != nil {
		return catalog, tenantPromptStatus{State: "team_configuration_unavailable"}, err
	}
	catalog.definitions, err = multiagent.TeamPromptDefinitions(tenantPromptTeams(teams, runtime.API.Tenants[tenantID]))
	if err != nil {
		return catalog, tenantPromptStatus{State: "team_configuration_unavailable"}, err
	}
	if len(catalog.definitions) == 0 {
		return catalog, tenantPromptStatus{State: "no_team_prompts"}, nil
	}
	st, ok := h.store.(store.PromptInitializationStore)
	if !ok {
		return catalog, tenantPromptStatus{State: "state_unavailable"}, errPromptStateUnavailable
	}
	record, err := st.GetPromptInitialization(ctx, scope)
	if err != nil {
		return catalog, tenantPromptStatus{State: "state_unavailable"}, err
	}
	processed := record.Existing + record.Created
	if record.InitializedAt.IsZero() || processed <= 0 {
		return catalog, tenantPromptStatus{State: "not_initialized"}, nil
	}
	return catalog, tenantPromptStatus{Enabled: true, State: "enabled", PromptInitialization: &record, Processed: processed}, nil
}

func (h *Handler) getTenantPromptStatus(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	tenantID := principalFromGin(c).TenantID
	if strings.TrimSpace(tenantID) == "" {
		c.JSON(http.StatusForbidden, gin.H{"error": "tenant identity is required"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
	defer cancel()
	_, status, err := h.resolveTenantPromptCatalog(ctx, tenantID)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"enabled": false, "state": status.State, "error": "prompt management status is unavailable"})
		return
	}
	c.JSON(http.StatusOK, status)
}

func (h *Handler) requireTenantPromptCatalog(c *gin.Context, ctx context.Context) (tenantPromptCatalog, bool) {
	tenantID := principalFromGin(c).TenantID
	if strings.TrimSpace(tenantID) == "" {
		c.JSON(http.StatusForbidden, gin.H{"error": "tenant identity is required"})
		return tenantPromptCatalog{}, false
	}
	catalog, status, err := h.resolveTenantPromptCatalog(ctx, tenantID)
	switch {
	case err != nil || status.State == "langfuse_unavailable":
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "prompt management is unavailable", "code": status.State})
	case !status.Enabled:
		c.JSON(http.StatusForbidden, gin.H{"error": "initialize tenant Team prompts in Settings", "code": "prompt_management_not_initialized"})
	default:
		return catalog, true
	}
	return tenantPromptCatalog{}, false
}

type tenantPromptListItem struct {
	Name          string                         `json:"name"`
	Bindings      []multiagent.TeamPromptBinding `json:"bindings"`
	Missing       bool                           `json:"missing"`
	LatestVersion int                            `json:"latest_version,omitempty"`
	Labels        []string                       `json:"labels,omitempty"`
}

func (h *Handler) listTenantPrompts(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	catalog, ok := h.requireTenantPromptCatalog(c, ctx)
	if !ok {
		return
	}
	page, pageErr := strconv.Atoi(c.DefaultQuery("page", "1"))
	limit, limitErr := strconv.Atoi(c.DefaultQuery("limit", "10"))
	query := strings.ToLower(strings.TrimSpace(c.Query("q")))
	team := c.Query("team")
	if pageErr != nil || page < 1 || limitErr != nil || limit < 1 || limit > 25 || len(query) > 256 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid prompt list filters"})
		return
	}
	allTeams := make(map[string]bool)
	filtered := make([]multiagent.TeamPromptDefinition, 0, len(catalog.definitions))
	for _, definition := range catalog.definitions {
		matchesTeam := team == ""
		for _, binding := range definition.Bindings {
			allTeams[binding.Team] = true
			matchesTeam = matchesTeam || binding.Team == team
		}
		if matchesTeam && strings.Contains(strings.ToLower(definition.Seed.Name), query) {
			filtered = append(filtered, definition)
		}
	}
	teams := make([]string, 0, len(allTeams))
	for name := range allTeams {
		teams = append(teams, name)
	}
	slices.Sort(teams)
	total := len(filtered)
	pages := max(1, (total+limit-1)/limit)
	page = min(page, pages)
	start := (page - 1) * limit
	filtered = filtered[start:min(start+limit, total)]

	ctx = promptmanager.WithManagementConfig(ctx, catalog.config)
	group, readCtx := errgroup.WithContext(ctx)
	group.SetLimit(5)
	items := make([]tenantPromptListItem, len(filtered))
	manager := promptmanager.GetManager()
	for i, definition := range filtered {
		group.Go(func() error {
			name, err := promptmanager.TenantPromptName(catalog.tenantID, definition.Seed.Name)
			if err != nil {
				return err
			}
			meta, found, err := manager.ReadPromptMetadata(readCtx, name)
			if err != nil {
				return err
			}
			item := tenantPromptListItem{Name: definition.Seed.Name, Bindings: definition.Bindings, Missing: !found}
			if found {
				item.LatestVersion = meta.Versions[0]
				item.Labels = meta.Labels
			}
			items[i] = item
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		writeTenantPromptReadError(c, ctx, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "teams": teams, "page": page, "pages": pages, "total": total})
}

func (h *Handler) getTenantPromptDetail(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	catalog, ok := h.requireTenantPromptCatalog(c, ctx)
	if !ok {
		return
	}
	name := c.Query("name")
	definition, found := catalog.definition(name)
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "prompt was not found"})
		return
	}
	var version int
	if values, exists := c.Request.URL.Query()["version"]; exists {
		var err error
		version, err = strconv.Atoi(values[0])
		if len(values) != 1 || err != nil || version <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "prompt version must be a positive integer"})
			return
		}
	}
	tenantName, err := promptmanager.TenantPromptName(catalog.tenantID, name)
	if err != nil {
		c.JSON(http.StatusForbidden, gin.H{"error": "invalid tenant prompt scope"})
		return
	}
	ctx = promptmanager.WithManagementConfig(ctx, catalog.config)
	manager := promptmanager.GetManager()
	prompt, err := manager.ReadPromptVersion(ctx, tenantName, version)
	if err != nil {
		writeTenantPromptReadError(c, ctx, err)
		return
	}
	meta, exists, err := manager.ReadPromptMetadata(ctx, tenantName)
	if err != nil {
		writeTenantPromptReadError(c, ctx, err)
		return
	}
	if !exists {
		c.JSON(http.StatusNotFound, gin.H{"error": "prompt was not found"})
		return
	}
	if !slices.Contains(meta.Versions, prompt.Version) {
		meta.Versions = append(meta.Versions, prompt.Version)
		slices.Sort(meta.Versions)
		slices.Reverse(meta.Versions)
	}
	prompt.Name = name
	c.JSON(http.StatusOK, gin.H{"prompt": prompt, "versions": meta.Versions, "bindings": definition.Bindings})
}

func promptRequestTimedOut(ctx context.Context, err error) bool {
	var netErr net.Error
	return errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &netErr) && netErr.Timeout())
}

func writeTenantPromptReadError(c *gin.Context, ctx context.Context, err error) {
	switch {
	case promptRequestTimedOut(ctx, err):
		c.JSON(http.StatusGatewayTimeout, gin.H{"error": "Langfuse prompt request timed out"})
	case promptmanager.IsHTTPStatus(err, http.StatusNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "prompt or version was not found"})
	default:
		c.JSON(http.StatusBadGateway, gin.H{"error": "could not read prompts from Langfuse"})
	}
}
