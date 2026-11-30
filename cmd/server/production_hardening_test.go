package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/logger"
)

func captureServerLogs(t *testing.T, fn func()) string {
	t.Helper()
	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("create pipe: %v", err)
	}
	os.Stdout = w
	logger.Reinit("info")
	defer func() {
		os.Stdout = oldStdout
		logger.Reinit("info")
	}()

	fn()

	if err := w.Close(); err != nil {
		t.Fatalf("close write pipe: %v", err)
	}
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatalf("read captured logs: %v", err)
	}
	_ = r.Close()
	return buf.String()
}

func TestWarnIncompleteProductionHardening_AllDisabledInProduction(t *testing.T) {
	cfg := &config.Config{}
	cfg.Telemetry.Environment = "production"
	cfg.API.Auth.Mode = "introspection"

	logs := captureServerLogs(t, func() {
		warnIncompleteProductionHardening(context.Background(), cfg)
	})

	for _, expected := range []string{
		`"level":"WARN"`,
		"api.auth.introspection.require_known_tenant",
		"api.auth.require_tenant_workspace_root",
		"api.auth.require_tenant_wiki_space",
		"tool.sandbox.require_isolation",
	} {
		if !strings.Contains(logs, expected) {
			t.Fatalf("expected %q in production warning logs, got:\n%s", expected, logs)
		}
	}
}

func TestWarnIncompleteProductionHardening_AllEnabledInProduction(t *testing.T) {
	cfg := &config.Config{}
	cfg.Telemetry.Environment = "production"
	cfg.API.Auth.Mode = "introspection"
	cfg.API.Auth.Introspection.RequireKnownTenant = true
	cfg.API.Auth.RequireTenantWorkspaceRoot = true
	cfg.API.Auth.RequireTenantWikiSpace = true
	cfg.Tool.Sandbox.RequireIsolation = true

	logs := captureServerLogs(t, func() {
		warnIncompleteProductionHardening(context.Background(), cfg)
	})

	if strings.Contains(logs, `"level":"WARN"`) {
		t.Fatalf("expected no WARN logs when all hardening switches are enabled, got:\n%s", logs)
	}
}

func TestWarnIncompleteProductionHardening_NonProductionNoWarnings(t *testing.T) {
	cfg := &config.Config{}
	cfg.Telemetry.Environment = "dev"
	cfg.API.Auth.Mode = "introspection"

	logs := captureServerLogs(t, func() {
		warnIncompleteProductionHardening(context.Background(), cfg)
	})

	if strings.Contains(logs, `"level":"WARN"`) {
		t.Fatalf("expected no WARN logs in non-production environment, got:\n%s", logs)
	}
}
