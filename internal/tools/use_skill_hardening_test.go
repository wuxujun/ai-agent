package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wuxujun/ai-agent/internal/skills"
)

func TestUseSkillRealInstructionsSurviveMiddleware(t *testing.T) {
	r := skills.NewRegistry("../../skills")
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	tool := &toolMiddleware{Tool: &UseSkillTool{Skills: r}}
	for _, name := range []string{"code-review", "local-rag-file-search"} {
		body, _, err := r.Body(name)
		if err != nil {
			t.Fatal(err)
		}
		result, err := tool.Execute(t.Context(), t.TempDir(), map[string]any{"name": name})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(result.Observation, body) {
			t.Fatal("skill body truncated")
		}
	}
}
func TestUseSkillResourcesAreRelativeAndReadable(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "demo")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"SKILL.md": "---\nname: demo\n---\nbody", "data.txt": "RESOURCE CONTENT"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	r := skills.NewRegistry(root)
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	tool := &toolMiddleware{Tool: &UseSkillTool{Skills: r}}
	result, err := tool.Execute(t.Context(), t.TempDir(), map[string]any{"name": "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(result.Observation, root) || !strings.Contains(result.Observation, "data.txt") {
		t.Fatal("resources expose server path")
	}
	result, err = tool.Execute(t.Context(), t.TempDir(), map[string]any{"name": "demo", "resource": "data.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Observation, "RESOURCE CONTENT") {
		t.Fatal("resource not read")
	}
}

func TestUseSkillResourceRejectsUnsafePathsAndSizes(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "demo")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"SKILL.md": "---\nname: demo\n---\nbody", "ok": "ok", "max": strings.Repeat("x", 64*1024), "large": strings.Repeat("x", 64*1024+1), ".hidden": "secret"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("ok", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(dir, "linked-dir")); err != nil {
		t.Fatal(err)
	}
	r := skills.NewRegistry(root)
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	tool := &UseSkillTool{Skills: r}
	for _, name := range []string{"../outside", "/etc/passwd", "link", "linked-dir/ok", "large", ".hidden", ".", "missing", "subdir"} {
		if _, err := tool.Execute(t.Context(), t.TempDir(), map[string]any{"name": "demo", "resource": name}); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
	if _, err := tool.Execute(t.Context(), t.TempDir(), map[string]any{"name": "demo", "resource": 17}); err == nil {
		t.Fatal("accepted invalid resource type")
	}
	result, err := (&toolMiddleware{Tool: tool}).Execute(t.Context(), t.TempDir(), map[string]any{"name": "demo", "resource": "max"})
	if err != nil || len(result.Observation) != 64*1024 {
		t.Fatalf("64KB resource not preserved: %v", err)
	}
}
