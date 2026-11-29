package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/policy"
)

func TestServiceProtectionStartupAndCandidate(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", cwd)
	root := t.TempDir()
	tenant := filepath.Join(root, "tenant")
	cfg := &config.Config{}
	cfg.Store.Type = "sqlite"
	cfg.Store.DSN = filepath.Join(root, "data", "agent.db")
	cfg.Brain.Root = filepath.Join(root, "brain")
	cfg.Log.Directory = filepath.Join(root, "logs")
	cfg.API.Tenants = map[string]config.APITenantConfig{"a": {WorkspaceRoot: tenant}}
	unregister, err := configureServiceProtection(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unregister)
	t.Cleanup(func() { _ = policy.SetProtectedPaths(nil) })
	for _, dir := range []string{filepath.Join(root, "data"), cfg.Brain.Root, cfg.Log.Directory} {
		if err := policy.ValidateReadPath(root, filepath.Join(dir, "secret")); err == nil {
			t.Errorf("unprotected disabled/active directory %s", dir)
		}
	}
	if err := policy.ValidateWorkspace(tenant); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{root, filepath.Join(root, "data"), filepath.Join(root, "brain", "child"), cwd} {
		cfg.API.Tenants["a"] = config.APITenantConfig{WorkspaceRoot: dir}
		if _, err := prepareServiceProtection(cfg); err == nil {
			t.Errorf("accepted tenant root %s", dir)
		}
	}
	cfg.API.Tenants["a"] = config.APITenantConfig{WorkspaceRoot: tenant}
	cfg.Log.Directory = filepath.Join(tenant, "service-logs")
	if _, err := prepareServiceProtection(cfg); err == nil {
		t.Fatal("accepted service data inside workspace")
	}
	if err := policy.ValidateReadPath(root, filepath.Join(root, "logs", "secret")); err == nil {
		t.Fatal("rejected candidate lost old protection")
	}
	cfg.Log.Directory = filepath.Join(root, "new-logs")
	commit, err := prepareServiceProtection(cfg)
	if err != nil {
		t.Fatal(err)
	}
	commit()
	if err := policy.ValidateReadPath(root, filepath.Join(cfg.Log.Directory, "secret")); err == nil {
		t.Fatal("new candidate not installed")
	}
}

// Run with a fresh config singleton and Viper instance, so this exercises the
// real server registration and Reload without leaking config into other tests.
func TestServiceProtectionReloadTransaction(t *testing.T) {
	const fixtureEnv = "AI_AGENT_PROTECTION_RELOAD_FIXTURE"
	root := os.Getenv(fixtureEnv)
	if root == "" {
		cwd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMPDIR", cwd)
		root = t.TempDir()
		command := exec.Command(os.Args[0], "-test.run=^TestServiceProtectionReloadTransaction$", "-test.v")
		command.Env = append(os.Environ(), fixtureEnv+"="+root, "AI_AGENT_CONFIG_FILE="+filepath.Join(root, "config.yaml"), "TEST_NO_CONFIG=", "AI_AGENT_STORE_TYPE=memory")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("reload regression failed: %v\n%s", err, output)
		}
		return
	}
	configPath := filepath.Join(root, "config.yaml")
	oldLog := filepath.Join(root, "logs")
	nextLog := filepath.Join(root, "next-logs")
	tenant := filepath.Join(root, "tenant")
	brainRoot := filepath.Join(root, "brain")
	blocked := filepath.Join(root, "not-a-directory")
	if err := os.WriteFile(blocked, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	write := func(directory, brain string, fileEnabled bool, retention int) {
		t.Helper()
		body := fmt.Sprintf("api:\n  tenants:\n    fixture:\n      api_key: fixture\n      workspace_root: %q\nstore:\n  type: memory\nbrain:\n  root: %q\nlog:\n  directory: %q\n  console: true\n  file_enabled: %t\n  access_enabled: false\n  retention_days: %d\n", tenant, brain, directory, fileEnabled, retention)
		if err := os.WriteFile(configPath, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(oldLog, brainRoot, false, 30)
	cfg := config.Get()
	unregister, err := configureServiceProtection(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()
	defer policy.SetProtectedPaths(nil)
	revision := config.Revision()
	for _, tc := range []struct {
		name, directory, brain string
		file                   bool
		retention              int
	}{
		{"invalid config", nextLog, brainRoot, false, -1},
		{"restart required", nextLog, filepath.Join(root, "next-brain"), false, 30},
		{"overlapping tenant", filepath.Join(tenant, "service"), brainRoot, false, 30},
		{"logging failure", blocked, brainRoot, true, 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(tc.directory, tc.brain, tc.file, tc.retention)
			if _, _, err := config.Reload(); err == nil {
				t.Fatal("expected rejected reload")
			}
			if config.Get() != cfg || config.Revision() != revision {
				t.Fatal("failed reload replaced config snapshot")
			}
			if err := policy.ValidateReadPath(root, filepath.Join(oldLog, "secret")); err == nil {
				t.Fatal("failed reload lost old protection")
			}
			if err := policy.ValidateReadPath(root, filepath.Join(nextLog, "ordinary")); err != nil {
				t.Fatalf("failed candidate altered protection: %v", err)
			}
		})
	}
	write(nextLog, brainRoot, false, 30)
	if _, _, err := config.Reload(); err != nil {
		t.Fatal(err)
	}
	if err := policy.ValidateReadPath(root, filepath.Join(nextLog, "secret")); err == nil {
		t.Fatal("valid reload failed to install protection")
	}
	if err := policy.ValidateWorkspace(tenant); err != nil {
		t.Fatalf("normal tenant rejected after reload: %v", err)
	}
}
