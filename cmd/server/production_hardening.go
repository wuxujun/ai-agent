package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/logger"
)

func isProductionEnvironment(env string) bool {
	trimmed := strings.TrimSpace(env)
	return strings.EqualFold(trimmed, "production") || strings.EqualFold(trimmed, "prod")
}

func requireKnownTenantSetting(cfg *config.Config) (string, bool) {
	authMode := strings.ToLower(strings.TrimSpace(cfg.API.Auth.Mode))
	validationMode := strings.ToLower(strings.TrimSpace(cfg.API.Auth.Bearer.ValidationMode))
	switch authMode {
	case "jwt":
		return "api.auth.jwt.require_known_tenant", cfg.API.Auth.JWT.RequireKnownTenant
	case "introspection":
		return "api.auth.introspection.require_known_tenant", cfg.API.Auth.Introspection.RequireKnownTenant
	case "hybrid":
		if validationMode == "introspection" {
			return "api.auth.introspection.require_known_tenant", cfg.API.Auth.Introspection.RequireKnownTenant
		}
		return "api.auth.jwt.require_known_tenant", cfg.API.Auth.JWT.RequireKnownTenant
	default:
		return "api.auth.jwt.require_known_tenant / api.auth.introspection.require_known_tenant",
			cfg.API.Auth.JWT.RequireKnownTenant && cfg.API.Auth.Introspection.RequireKnownTenant
	}
}

// warnIncompleteProductionHardening logs non-fatal startup warnings when
// telemetry.environment indicates production and any hardening flag is off.
func warnIncompleteProductionHardening(ctx context.Context, cfg *config.Config) {
	if cfg == nil || !isProductionEnvironment(cfg.Telemetry.Environment) {
		return
	}
	knownTenantSetting, knownTenantEnabled := requireKnownTenantSetting(cfg)
	checks := []struct {
		setting string
		enabled bool
		risk    string
	}{
		{
			setting: knownTenantSetting,
			enabled: knownTenantEnabled,
			risk:    "未登记租户会共享全局配置 (unregistered tenants fall back to shared global configuration)",
		},
		{
			setting: "api.auth.require_tenant_workspace_root",
			enabled: cfg.API.Auth.RequireTenantWorkspaceRoot,
			risk:    "未配置工作区根目录的租户会共享全局工作区 (tenants without workspace_root share the global workspace)",
		},
		{
			setting: "api.auth.require_tenant_wiki_space",
			enabled: cfg.API.Auth.RequireTenantWikiSpace,
			risk:    "已登记租户之间会共享全局 Wiki 空间 (registered tenants share the global Wiki space)",
		},
		{
			setting: "tool.sandbox.require_isolation",
			enabled: cfg.Tool.Sandbox.RequireIsolation,
			risk:    "沙箱未强制启用，命令可能在宿主机执行 (sandbox isolation is not enforced)",
		},
	}

	serverLog := logger.Component("server")
	for _, check := range checks {
		if check.enabled {
			continue
		}
		serverLog.WarnContext(
			ctx,
			fmt.Sprintf("production hardening incomplete: %s is disabled (%s)", check.setting, check.risk),
			"environment", cfg.Telemetry.Environment,
			"setting", check.setting,
			"risk", check.risk,
		)
	}
}
