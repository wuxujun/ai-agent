package multiagent

import (
	"os"
	"testing"
	"time"
)

func writeTeamsFileForTest(t *testing.T, content string, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile("teams.yaml", []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes("teams.yaml", mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func TestTeamsFileCache_KeepsLastValidConfigOnParseError(t *testing.T) {
	t.Chdir(t.TempDir())
	resetTeamsFileCacheForTest()
	t.Cleanup(resetTeamsFileCacheForTest)
	base := time.Now().Add(-time.Hour)

	writeTeamsFileForTest(t, "active_team: alpha\nteams:\n  alpha:\n    workflow: research\n", base)
	if data, ok := loadTeamsFileCached(); !ok || len(data) == 0 {
		t.Fatal("expected valid teams.yaml to load")
	}

	writeTeamsFileForTest(t, "active_team: [broken\n", base.Add(time.Minute))
	data, ok := loadTeamsFileCached()
	if !ok || string(data) == "active_team: [broken\n" {
		t.Fatalf("expected last valid content to be kept, got ok=%t data=%q", ok, data)
	}
	if TeamsConfigLoadError() == nil {
		t.Fatal("expected parse error to be reported")
	}

	writeTeamsFileForTest(t, "active_team: beta\nteams:\n  beta:\n    workflow: research\n", base.Add(2*time.Minute))
	data, ok = loadTeamsFileCached()
	if !ok || string(data) != "active_team: beta\nteams:\n  beta:\n    workflow: research\n" {
		t.Fatalf("expected fixed file to be picked up, got %q", data)
	}
	if err := TeamsConfigLoadError(); err != nil {
		t.Fatalf("expected load error to clear, got %v", err)
	}
}

func TestTeamsFileCache_ReusesContentWhenFileUnchanged(t *testing.T) {
	t.Chdir(t.TempDir())
	resetTeamsFileCacheForTest()
	t.Cleanup(resetTeamsFileCacheForTest)
	mtime := time.Now().Add(-time.Hour)
	writeTeamsFileForTest(t, "active_team: alpha\n", mtime)
	first, _ := loadTeamsFileCached()

	// Replace content with same size and mtime: the cache must not re-read.
	writeTeamsFileForTest(t, "active_team: omega\n", mtime)
	second, _ := loadTeamsFileCached()
	if string(first) != string(second) {
		t.Fatalf("expected cached content reuse, got %q then %q", first, second)
	}
}

func TestTeamsFileCache_MissingFileUsesDefaults(t *testing.T) {
	t.Chdir(t.TempDir())
	resetTeamsFileCacheForTest()
	t.Cleanup(resetTeamsFileCacheForTest)
	if _, ok := loadTeamsFileCached(); ok {
		t.Fatal("expected no content when teams.yaml is absent")
	}
	if err := TeamsConfigLoadError(); err != nil {
		t.Fatalf("absent file is not an error, got %v", err)
	}
}
