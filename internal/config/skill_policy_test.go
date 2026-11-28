package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestSkillAllowedToolsDefaultAndReload(t *testing.T) {
	t.Setenv("TEST_NO_CONFIG", "")
	t.Setenv("AI_AGENT_SKILL_ENFORCE_ALLOWED_TOOLS", "")
	path := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv("AI_AGENT_CONFIG_FILE", path)
	resetConfig()
	defer resetConfig()
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("log:\n  file_enabled: false\n  access_enabled: false\n"+text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("")
	if !LoadConfig().Skill.EnforceAllowedTools {
		t.Fatal("default must enforce")
	}
	write("skill:\n  enforce_allowed_tools: false\n")
	before, changes, err := Reload()
	if err != nil || Get().Skill.EnforceAllowedTools || !slices.Contains(changes, "skill.enforce_allowed_tools: changed") {
		t.Fatalf("reload: %v %v", changes, err)
	}
	write("skill:\n  enforce_allowed_tools: not-a-bool\n")
	if _, _, err := Reload(); err == nil {
		t.Fatal("invalid config accepted")
	}
	if Get() != before {
		t.Fatal("rejected reload replaced snapshot")
	}
	write("skill:\n  enforce_allowed_tools: true\n")
	if _, _, err := Reload(); err != nil || !Get().Skill.EnforceAllowedTools {
		t.Fatalf("reenable: %v", err)
	}
}
