package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wuxujun/ai-agent/internal/policy"
)

func TestSQLQueryProtectedPathsAndTenantDefaultDatabase(t *testing.T) {
	workspace := patchWorkspace(t)
	if err := os.Mkdir(filepath.Join(workspace, "data"), 0700); err != nil {
		t.Fatal(err)
	}
	sqlSecurityFixture(t, filepath.Join(workspace, "data", "agent.db"), 7)
	service := patchWorkspace(t)
	if err := policy.SetProtectedPaths([]string{service}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = policy.SetProtectedPaths(nil) })
	for _, path := range []string{"", "data/agent.db"} {
		params := map[string]any{"query": "SELECT n FROM items", "path": path}
		result, err := (&SQLQueryTool{}).Execute(t.Context(), workspace, params)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(result.Evidence[0].Lines, "\n"); got != "n\n7" {
			t.Fatalf("result=%q", got)
		}
	}
	if err := policy.SetProtectedPaths([]string{filepath.Join(workspace, "data")}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", "data/agent.db"} {
		if _, err := (&SQLQueryTool{}).Execute(t.Context(), workspace, map[string]any{"query": "SELECT n FROM items", "path": path}); err == nil {
			t.Fatalf("protected database accepted: path=%q", path)
		}
	}
	// Direct helpers and already persisted task workspaces cannot bypass the
	// target boundary even when the caller does not validate a new task root.
	if _, err := ReadFile(workspace, "data/agent.db"); err == nil {
		t.Fatal("direct ReadFile exposed service data")
	}
	if _, err := (&ReadFileTool{}).Execute(t.Context(), workspace, map[string]any{"path": "data/agent.db"}); err == nil {
		t.Fatal("old workspace exposed service data")
	}
	cwd, _ := os.Getwd()
	if _, err := (&SQLQueryTool{}).Execute(t.Context(), cwd, map[string]any{"query": "SELECT 1"}); err == nil {
		t.Fatal("absolute cwd accepted")
	}
}
