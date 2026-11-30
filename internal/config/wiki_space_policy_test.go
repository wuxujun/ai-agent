package config

import (
	"os"
	"strings"
	"testing"
)

func TestRequireTenantWikiSpaceDefaultAndEnvironment(t *testing.T) {
	resetConfig()
	t.Cleanup(resetConfig)
	setupViper()
	cfg, err := unmarshalConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.API.Auth.RequireTenantWikiSpace {
		t.Fatal("strict Wiki policy enabled by default")
	}
	t.Setenv("AI_AGENT_API_REQUIRE_TENANT_WIKI_SPACE", "true")
	cfg, err = unmarshalConfig()
	if err != nil || !cfg.API.Auth.RequireTenantWikiSpace {
		t.Fatalf("environment override failed: %v", err)
	}
	t.Setenv("AI_AGENT_API_REQUIRE_TENANT_WIKI_SPACE", "false")
	cfg, err = unmarshalConfig()
	if err != nil || cfg.API.Auth.RequireTenantWikiSpace {
		t.Fatalf("environment disable failed: %v", err)
	}
}

func TestRequireTenantWikiSpaceReload(t *testing.T) {
	path, _ := loadBrainReloadFixture(t)
	write := func(value string) {
		t.Helper()
		body := append(brainReloadConfig("./data/brain"), []byte("\napi:\n  auth:\n    require_tenant_wiki_space: "+value+"\n")...)
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, enabled := range []bool{true, false} {
		value := "false"
		if enabled {
			value = "true"
		}
		write(value)
		_, changes, err := Reload()
		if err != nil || Get().API.Auth.RequireTenantWikiSpace != enabled || !strings.Contains(strings.Join(changes, ","), "api.auth") {
			t.Fatalf("reload failed: changes=%v err=%v", changes, err)
		}
		before, revision := Get(), Revision()
		write("not-a-boolean")
		if _, _, err := Reload(); err == nil {
			t.Fatal("invalid boolean accepted")
		}
		if Get() != before || Revision() != revision {
			t.Fatal("rejected policy replaced snapshot or revision")
		}
	}
}
