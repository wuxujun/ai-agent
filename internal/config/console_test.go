package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestConsoleTokenCookieReloadIsTransactional(t *testing.T) {
	t.Setenv("TEST_NO_CONFIG", "")
	file := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv("AI_AGENT_CONFIG_FILE", file)
	resetConfig()
	defer resetConfig()
	write := func(name string) {
		t.Helper()
		if err := os.WriteFile(file, []byte("log:\n  file_enabled: false\n  access_enabled: false\napi:\n  console:\n    token_cookie_name: "+name+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(`""`)
	if LoadConfig().API.Console.TokenCookieName != "" {
		t.Fatal("cookie enabled by default")
	}
	write("UA_TOKEN")
	before, _, err := Reload()
	if err != nil || before.API.Console.TokenCookieName != "UA_TOKEN" {
		t.Fatalf("valid reload: %v", err)
	}
	write(`"bad;name"`)
	if _, _, err := Reload(); err == nil {
		t.Fatal("invalid cookie name accepted")
	}
	if Get() != before {
		t.Fatal("invalid reload replaced snapshot")
	}
	write(`""`)
	if _, _, err := Reload(); err != nil || Get().API.Console.TokenCookieName != "" {
		t.Fatalf("disable reload: %v", err)
	}
}
