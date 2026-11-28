package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestWriteDenylistConfigReload(t *testing.T) {
	t.Setenv("TEST_NO_CONFIG", "")
	t.Setenv("AI_AGENT_TOOL_WRITE_DENYLIST", "")
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv("AI_AGENT_CONFIG_FILE", configPath)
	resetConfig()
	defer resetConfig()
	writeConfig := func(patterns string) {
		t.Helper()
		if err := os.WriteFile(configPath, []byte(fmt.Sprintf("log:\n  file_enabled: false\n  access_enabled: false\ntool:\n  write_denylist: %s\n", patterns)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig("[]")
	if got := LoadConfig().Tool.WriteDenylist; len(got) != 0 {
		t.Fatalf("default=%v", got)
	}
	writeConfig("['private/*']")
	before, changes, err := Reload()
	if err != nil || !slices.Equal(Get().Tool.WriteDenylist, []string{"private/*"}) || !slices.Contains(changes, "tool.write_denylist: changed") {
		t.Fatalf("valid reload: %v %v", changes, err)
	}
	writeConfig("['[']")
	if _, _, err := Reload(); err == nil {
		t.Fatal("accepted invalid glob")
	}
	if Get() != before {
		t.Fatal("rejected reload replaced snapshot")
	}
}

func TestWriteDenylistEnvironmentBinding(t *testing.T) {
	t.Setenv("TEST_NO_CONFIG", "true")
	t.Setenv("AI_AGENT_TOOL_WRITE_DENYLIST", "*.key,private/*")
	resetConfig()
	defer resetConfig()
	if got := LoadConfig().Tool.WriteDenylist; !slices.Equal(got, []string{"*.key", "private/*"}) {
		t.Fatalf("denylist=%v", got)
	}
}
