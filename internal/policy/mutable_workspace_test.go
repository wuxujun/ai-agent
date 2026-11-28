package policy

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/wuxujun/ai-agent/internal/config"
)

func TestValidateMutableWorkspacePath(t *testing.T) {
	workspace := t.TempDir()
	for _, tc := range []struct {
		path string
		deny bool
	}{
		{".git/config", true}, {".GIT/hooks/pre-commit", true}, {"sub/.git/config", true},
		{".gitmodules", true}, {"sub/.GitAttributes", true}, {".hg/hgrc", true}, {".svn/entries", true}, {".jj/config", true},
		{".git/../safe", true}, {"../outside", true}, {"", true}, {"/absolute", true},
		{"a..b.txt", false}, {"docs/git.md", false}, {".github/workflows/ci.yml", false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			if err := ValidateMutableWorkspacePath(workspace, tc.path); (err != nil) != tc.deny {
				t.Fatalf("err=%v deny=%v", err, tc.deny)
			}
		})
	}
}

func TestValidateMutableWorkspacePathDenylist(t *testing.T) {
	workspace := t.TempDir()
	restore := config.OverrideForTesting(func(c *config.Config) { c.Tool.WriteDenylist = []string{"private/*", "café.txt", "*.key"} })
	for _, path := range []string{"PRIVATE/token", "cafe\u0301.txt", "secret.key"} {
		if err := ValidateMutableWorkspacePath(workspace, path); err == nil {
			t.Errorf("accepted %q", path)
		}
	}
	restore()
	if err := ValidateMutableWorkspacePath(workspace, "private/token"); err != nil {
		t.Fatal(err)
	}
	defer config.OverrideForTesting(func(c *config.Config) { c.Tool.WriteDenylist = []string{"safe", "["} })()
	if err := ValidateMutableWorkspacePath(workspace, "ordinary.txt"); err == nil {
		t.Fatal("invalid glob must fail closed")
	}
}

func TestValidateMutableWorkspacePathRejectsSymlinkAlias(t *testing.T) {
	workspace := t.TempDir()
	if err := os.Mkdir(filepath.Join(workspace, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".git", filepath.Join(workspace, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := ValidateMutableWorkspacePath(workspace, "alias/config"); err == nil {
		t.Fatal("accepted metadata alias")
	}
}

func TestValidateMutableWorkspacePathRelativeWorkspace(t *testing.T) {
	if err := ValidateMutableWorkspacePath(".", "ordinary.txt"); err != nil {
		t.Fatal(err)
	}
}
