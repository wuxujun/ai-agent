package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wuxujun/ai-agent/internal/config"
)

func TestMutableToolsWorkspacePaths(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", cwd)
	workspace := t.TempDir()
	for _, tc := range []struct {
		path string
		deny bool
	}{
		{".git/config", true}, {".GIT/hooks/pre-commit", true}, {"sub/.git/config", true},
		{".gitmodules", true}, {"sub/.GITATTRIBUTES", true}, {".hg/hgrc", true},
		{".svn/entries", true}, {".jj/config", true}, {"a..b.txt", false},
		{"docs/git.md", false}, {".github/workflows/ci.yml", false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			target := filepath.Join(workspace, tc.path)
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				t.Fatal(err)
			}
			for _, kind := range []string{"write", "search", "unified"} {
				if err := os.WriteFile(target, []byte("old\n"), 0644); err != nil {
					t.Fatal(err)
				}
				var err error
				switch kind {
				case "write":
					_, err = (&WriteFileTool{}).Execute(t.Context(), workspace, map[string]any{"path": tc.path, "content": "new\n"})
				case "search":
					_, err = (&ApplyPatchTool{}).Execute(t.Context(), workspace, map[string]any{"path": tc.path, "patch": "<<<<<<< SEARCH\nold\n=======\nnew\n>>>>>>> REPLACE"})
				case "unified":
					_, err = (&ApplyPatchTool{}).Execute(t.Context(), workspace, map[string]any{"path": tc.path, "patch": "--- a/" + tc.path + "\n+++ b/" + tc.path + "\n@@ -1 +1 @@\n-old\n+new\n"})
				}
				if (err != nil) != tc.deny {
					t.Errorf("%s error=%v, deny=%v", kind, err, tc.deny)
				}
				data, readErr := os.ReadFile(target)
				if readErr != nil {
					t.Fatal(readErr)
				}
				want := "new\n"
				if tc.deny {
					want = "old\n"
				}
				if string(data) != want {
					t.Errorf("%s content=%q want=%q", kind, data, want)
				}
			}
			if err := os.Remove(target); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMutableToolsValidateParentSegments(t *testing.T) {
	for _, path := range []string{"../file", "a/../file", "a/../../file"} {
		if err := (&WriteFileTool{}).Validate(map[string]any{"path": path, "content": "x"}); err == nil {
			t.Errorf("write accepted %s", path)
		}
		if err := (&ApplyPatchTool{}).Validate(map[string]any{"path": path, "patch": "x"}); err == nil {
			t.Errorf("patch accepted %s", path)
		}
	}
}

func TestMutableToolsDenylistBeforeReadOrWrite(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", cwd)
	workspace := t.TempDir()
	defer config.OverrideForTesting(func(c *config.Config) { c.Tool.WriteDenylist = []string{"private/*"} })()
	_, err = (&WriteFileTool{}).Execute(t.Context(), workspace, map[string]any{"path": "private/token", "content": "secret"})
	if err == nil || !strings.Contains(err.Error(), "write_denylist") {
		t.Fatalf("write error=%v", err)
	}
	_, err = (&ApplyPatchTool{}).Execute(t.Context(), workspace, map[string]any{"path": "private/token", "patch": "<<<<<<< SEARCH\nold\n=======\nnew\n>>>>>>> REPLACE"})
	if err == nil || !strings.Contains(err.Error(), "write_denylist") {
		t.Fatalf("patch read attempted before denial: %v", err)
	}
	if err := WriteFile(workspace, "private/token", "secret"); err == nil {
		t.Fatal("WriteFile helper bypassed denylist")
	}
	if _, err := os.Stat(filepath.Join(workspace, "private")); !os.IsNotExist(err) {
		t.Fatalf("denied write created parent: %v", err)
	}
}
