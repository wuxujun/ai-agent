package main

import (
	"context"
	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/logger"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExecutionSandboxStartup(t *testing.T) {
	if validateExecutionSandbox(context.Background(), nil) == nil {
		t.Fatal("missing configuration accepted")
	}
	cfg := &config.Config{}
	if err := validateExecutionSandbox(context.Background(), cfg); err != nil {
		t.Fatalf("local mode required Docker: %v", err)
	}
	cfg.Tool.Sandbox.Mode = "unknown"
	if validateExecutionSandbox(context.Background(), cfg) == nil {
		t.Fatal("unknown backend accepted")
	}
	cfg.Tool.Sandbox.Mode = "docker"
	if validateExecutionSandbox(context.Background(), cfg) == nil {
		t.Fatal("invalid Docker configuration accepted")
	}
}

func TestExecutionSandboxLocalIsolationAndWarning(t *testing.T) {
	logs := t.TempDir()
	if err := logger.Configure(logger.Options{Level: "info", FileEnabled: true, Directory: logs}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := logger.Configure(logger.Options{Level: "info", Console: true}); err != nil {
			t.Error(err)
		}
	})
	for _, mode := range []string{"", "local"} {
		cfg := &config.Config{}
		cfg.Tool.Sandbox.Mode = mode
		cfg.Tool.Sandbox.RequireIsolation = true
		if err := validateExecutionSandbox(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "require_isolation") {
			t.Fatalf("required isolation accepted host mode %q: %v", mode, err)
		}
		cfg.Tool.Sandbox.RequireIsolation = false
		if err := validateExecutionSandbox(t.Context(), cfg); err != nil {
			t.Fatalf("compatible host mode %q rejected: %v", mode, err)
		}
	}
	files, err := filepath.Glob(filepath.Join(logs, "warn-*.log"))
	if err != nil || len(files) != 1 {
		t.Fatalf("warning log missing: files=%v err=%v", files, err)
	}
	body, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(body), `"level":"WARN"`) != 2 || strings.Count(string(body), "commands will execute on the host") != 2 {
		t.Fatalf("expected one host warning per accepted startup: %s", body)
	}
}
