package policy_test

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/wuxujun/ai-agent/internal/policy"
)

func protectedFixture(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", cwd)
	return t.TempDir()
}

func TestProtectedWorkspaceAndTargets(t *testing.T) {
	root := protectedFixture(t)
	service := filepath.Join(root, "service")
	if err := policy.SetProtectedPaths([]string{service}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := policy.SetProtectedPaths(nil); err != nil {
			t.Error(err)
		}
	})
	cwd, _ := os.Getwd()
	for _, workspace := range []string{cwd, root, service, filepath.Join(service, "child")} {
		if err := policy.ValidateWorkspace(workspace); err == nil {
			t.Errorf("accepted workspace %s", workspace)
		}
	}
	ordinary := filepath.Join(root, "tenant")
	if err := policy.ValidateWorkspace(ordinary); err != nil {
		t.Fatal(err)
	}
	if err := policy.ValidateWorkspace(service + "-sibling"); err != nil {
		t.Fatal(err)
	}
	for _, check := range []func(string, string) error{policy.ValidateReadPath, policy.ValidateWritePath} {
		for _, target := range []string{service, filepath.Join(service, "file")} {
			if err := check(root, target); err == nil {
				t.Errorf("accepted protected target %s", target)
			}
		}
		if err := check(ordinary, filepath.Join(ordinary, "data", "agent.db")); err != nil {
			t.Fatal(err)
		}
	}
	if err := policy.ValidateWorkspaceWithinRoot(root, ordinary); err == nil {
		t.Fatal("accepted tenant root containing service data")
	}
}

func TestProtectedPathsResolveAliasesAndPreserveFailedSet(t *testing.T) {
	root := protectedFixture(t)
	real := filepath.Join(root, "real")
	if err := os.Mkdir(real, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := policy.SetProtectedPaths([]string{filepath.Join(alias, "future")}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = policy.SetProtectedPaths(nil) })
	if err := policy.ValidateReadPath(root, filepath.Join(real, "future", "secret")); err == nil {
		t.Fatal("alias bypassed protection")
	}
	if err := policy.SetProtectedPaths([]string{""}); err == nil {
		t.Fatal("empty path accepted")
	}
	if err := policy.ValidateReadPath(root, filepath.Join(alias, "future", "secret")); err == nil {
		t.Fatal("failed setter lost previous protection")
	}
	candidate, err := policy.NewProtectedPaths([]string{filepath.Join(root, "next")})
	if err != nil {
		t.Fatal(err)
	}
	if err := candidate.ValidateWorkspace(filepath.Join(root, "next")); err == nil {
		t.Fatal("candidate allowed protected root")
	}
	if err := policy.ValidateReadPath(root, filepath.Join(real, "future", "secret")); err == nil {
		t.Fatal("preparing candidate changed live state")
	}
}

func TestProtectedPathsConcurrentPublication(t *testing.T) {
	root := protectedFixture(t)
	t.Cleanup(func() { _ = policy.SetProtectedPaths(nil) })
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 100 {
				if err := policy.SetProtectedPaths([]string{filepath.Join(root, "data")}); err != nil {
					t.Error(err)
				}
				_ = policy.ValidateWorkspace(filepath.Join(root, "tenant"))
				_ = policy.ValidateReadPath(root, filepath.Join(root, "data", "secret"))
			}
		})
	}
	wg.Wait()
}
