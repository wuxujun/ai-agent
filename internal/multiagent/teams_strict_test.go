package multiagent

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTeamsUnknownFieldsError(t *testing.T) {
	if err := teamsUnknownFieldsError([]byte("active_team: a\nteams:\n  a:\n    workflow: research\n")); err != nil {
		t.Fatalf("valid config flagged: %v", err)
	}
	if err := teamsUnknownFieldsError([]byte("activ_team: a\n")); err == nil {
		t.Fatal("misspelled top-level key not reported")
	}
	if err := teamsUnknownFieldsError(nil); err != nil {
		t.Fatalf("empty document flagged: %v", err)
	}
}

func TestTeamsFileEnvOverridesWorkingDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	resetTeamsFileCacheForTest()
	t.Cleanup(resetTeamsFileCacheForTest)
	writeTeamsFileForTest(t, "active_team: cwd\n", time.Now().Add(-time.Hour))

	pinned := filepath.Join(t.TempDir(), "pinned.yaml")
	if err := os.WriteFile(pinned, []byte("active_team: pinned\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AI_AGENT_TEAMS_FILE", pinned)
	data, ok := loadTeamsFileCached()
	if !ok || string(data) != "active_team: pinned\n" {
		t.Fatalf("AI_AGENT_TEAMS_FILE ignored: ok=%v data=%q", ok, data)
	}
}
