package config

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wuxujun/ai-agent/internal/logger"
)

func captureConfigLogs(t *testing.T, fn func()) string {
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

func TestValidateIntrospectionAuth_WarnsWhenIssuerAndAudienceEmpty(t *testing.T) {
	t.Setenv("TEST_NO_CONFIG", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	body := `
api:
  auth:
    mode: introspection
    introspection:
      url: "https://identity.example.invalid/auth/check"
      tenant_claim: "data.tenant_id"
      active_claim: "data.active"
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AI_AGENT_CONFIG_FILE", path)
	resetConfig()
	t.Cleanup(resetConfig)

	var cfg *Config
	logs := captureConfigLogs(t, func() {
		cfg = LoadConfig()
	})

	if cfg == nil || cfg.API.Auth.Mode != "introspection" {
		t.Fatalf("expected introspection config to load, got %+v", cfg)
	}
	if !strings.Contains(logs, `"level":"WARN"`) || !strings.Contains(logs, "issuer and audience are both empty") {
		t.Fatalf("expected WARN log for empty introspection issuer and audience, got:\n%s", logs)
	}

	// Hybrid + validation_mode: introspection should also warn, without error.
	hybridCfg := cloneConfig(cfg)
	hybridCfg.API.Auth.Mode = "hybrid"
	hybridCfg.API.Auth.Bearer.ValidationMode = "introspection"
	hybridLogs := captureConfigLogs(t, func() {
		if err := hybridCfg.Validate(); err != nil {
			t.Fatalf("expected hybrid introspection validation to succeed, got: %v", err)
		}
	})
	if !strings.Contains(hybridLogs, `"level":"WARN"`) || !strings.Contains(hybridLogs, "issuer and audience are both empty") {
		t.Fatalf("expected WARN log for hybrid introspection mode, got:\n%s", hybridLogs)
	}

	// Setting either issuer or audience suppresses the warning.
	hybridCfg.API.Auth.Introspection.Issuer = "https://identity.example.invalid"
	withIssuerLogs := captureConfigLogs(t, func() {
		if err := hybridCfg.Validate(); err != nil {
			t.Fatalf("expected validation with issuer to succeed, got: %v", err)
		}
	})
	if strings.Contains(withIssuerLogs, "issuer and audience are both empty") {
		t.Fatalf("unexpected warning when issuer is set:\n%s", withIssuerLogs)
	}
}
